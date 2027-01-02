// @title SMS Gateway API
// @version 1.0
// @description REST API for sending and receiving SMS messages via a USB GSM modem.
// @license.name GPL-3.0

// @host localhost:5174
// @BasePath /api/v1

// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description JWT token with Bearer prefix (e.g. "Bearer eyJhbG...")

// @securityDefinitions.apikey ApiKeyAuth
// @in header
// @name X-API-Key
// @description API key for programmatic access
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	"unicode/utf8"

	smsgateway "github.com/mattboston/sms-gateway"
	"github.com/mattboston/sms-gateway/internal/api"
	"github.com/mattboston/sms-gateway/internal/auth"
	"github.com/mattboston/sms-gateway/internal/backup"
	"github.com/mattboston/sms-gateway/internal/buildinfo"
	"github.com/mattboston/sms-gateway/internal/config"
	"github.com/mattboston/sms-gateway/internal/database"
	"github.com/mattboston/sms-gateway/internal/models"
	"github.com/mattboston/sms-gateway/internal/modem"
	"github.com/mattboston/sms-gateway/internal/outbox"
	"github.com/mattboston/sms-gateway/internal/update"
	"github.com/mattboston/sms-gateway/internal/webhook"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func main() {
	rootCmd := &cobra.Command{
		Use:     "sms-gateway",
		Short:   "SMS Gateway - Send and receive SMS via a USB GSM modem",
		Version: buildinfo.String(),
	}

	// Persistent flags bound to viper.
	rootCmd.PersistentFlags().String("db-driver", "sqlite", "Database driver: sqlite or postgres")
	rootCmd.PersistentFlags().String("db-dsn", "/opt/sms-gateway/sms-gateway.db", "Database connection string")
	rootCmd.PersistentFlags().String("device-path", "", "Serial device path (e.g., /dev/ttyUSB0)")
	rootCmd.PersistentFlags().Int("baud-rate", 9600, "Serial baud rate")
	rootCmd.PersistentFlags().String("host", "127.0.0.1", "HTTP server listen address (0.0.0.0 for all interfaces)")
	rootCmd.PersistentFlags().Int("port", 5174, "HTTP server port")
	rootCmd.PersistentFlags().Bool("dev-mode", false, "Enable development mode (mock modem, CORS)")
	rootCmd.PersistentFlags().String("jwt-secret", "", "JWT signing secret")
	rootCmd.PersistentFlags().Duration("queue-max-age", outbox.DefaultMaxAge, "How long an SMS waits for an unavailable modem before it fails (0 waits forever)")
	rootCmd.PersistentFlags().String("config-file", "/opt/sms-gateway/sms-gateway.conf", "Path to config file")

	mustBindPFlag := func(key, flag string) {
		if err := viper.BindPFlag(key, rootCmd.PersistentFlags().Lookup(flag)); err != nil {
			log.Fatalf("binding flag %q: %v", flag, err)
		}
	}

	mustBindPFlag("db_driver", "db-driver")
	mustBindPFlag("db_dsn", "db-dsn")
	mustBindPFlag("device_path", "device-path")
	mustBindPFlag("baud_rate", "baud-rate")
	mustBindPFlag("host", "host")
	mustBindPFlag("port", "port")
	mustBindPFlag("dev_mode", "dev-mode")
	mustBindPFlag("jwt_secret", "jwt-secret")
	mustBindPFlag("queue_max_age", "queue-max-age")
	mustBindPFlag("config_file", "config-file")

	rootCmd.AddCommand(serveCmd())
	rootCmd.AddCommand(migrateCmd())
	rootCmd.AddCommand(userCmd())
	rootCmd.AddCommand(apikeyCmd())
	rootCmd.AddCommand(backupCmd())
	rootCmd.AddCommand(restoreCmd())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func serveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Start the HTTP server",
		RunE: func(_ *cobra.Command, _ []string) error {
			// Subscribed once for every run, so a signal that arrives while a
			// restore restarts the server stops the next run instead of being lost.
			stop := make(chan os.Signal, 1)
			signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(stop)

			// Resolved now: after an update Linux reports the replaced file.
			exe, err := update.Executable()
			if err != nil {
				return fmt.Errorf("locating the binary: %w", err)
			}

			for {
				next, err := serve(stop)
				if err != nil || next == exit {
					return err
				}
				if next == relaunch {
					select {
					case <-stop:
						return nil
					default:
						return relaunchSelf(exe)
					}
				}
				log.Println("Restarting...")
			}
		},
	}
}

const (
	shutdownTimeout = 10 * time.Second
	// outboxStopTimeout bounds the wait for an SMS being handed to the modem.
	outboxStopTimeout = 2 * time.Minute
)

// afterServe is what follows once serve returns.
type afterServe int

const (
	exit     afterServe = iota
	restart             // run serve again in this process
	relaunch            // replace this process with the binary now on disk
)

// serve runs the gateway until a signal arrives on stop, a backup is restored
// or an update is installed, and returns what to do next. The process restarts
// itself, without depending on systemd or Docker: after a restore everything is
// reopened on the new database, and after an update the new binary takes over.
func serve(stop <-chan os.Signal) (next afterServe, err error) {
	cfg, err := config.Load()
	if err != nil {
		return exit, fmt.Errorf("loading config: %w", err)
	}
	if err := cfg.RequireJWTSecret(); err != nil {
		return exit, fmt.Errorf("loading config: %w", err)
	}

	// Open database.
	db, err := database.New(cfg.DBDriver, cfg.DBDSN)
	if err != nil {
		return exit, fmt.Errorf("opening database: %w", err)
	}
	defer db.Close()

	// Auto-run migrations.
	log.Println("Running database migrations...")
	if err := database.RunMigrations(db, cfg.DBDriver, smsgateway.MigrationsFS); err != nil {
		return exit, fmt.Errorf("running migrations: %w", err)
	}

	repo := database.NewRepository(db)

	hashed, err := repo.HashLegacyAPIKeys()
	if err != nil {
		return exit, fmt.Errorf("hashing stored API keys: %w", err)
	}
	if hashed > 0 {
		log.Printf("Replaced %d plaintext API keys with their hashes", hashed)
	}

	password, err := prepareAdmin(repo)
	if err != nil {
		return exit, fmt.Errorf("preparing admin user: %w", err)
	}
	if password != "" {
		log.Printf("Admin login: username admin, password %s", password)
		log.Println("This password is shown only once; you will have to change it on first login.")
	}

	// Initialize modem.
	var m modem.Modem
	if cfg.DevMode {
		log.Println("Development mode enabled, using mock modem")
		m = modem.NewMockModem()
	} else {
		if cfg.DevicePath == "" {
			return exit, fmt.Errorf("device-path is required when not in dev mode")
		}
		// Starts even when the modem is unplugged; it connects once the device appears.
		m = modem.NewReconnectingSerialModem(cfg.DevicePath, cfg.BaudRate)
	}
	defer m.Close()

	// Start SMS receiver.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	webhooks := webhook.NewDispatcher(ctx, repo)

	m.StartReceiver(ctx, receiveSMS(repo, webhooks))

	// Outbound SMS that find the modem unavailable wait here, in the
	// database, and go out once it answers again.
	ob := outbox.New(repo, m, webhooks, cfg.QueueMaxAge)
	outboxDone := make(chan struct{})
	go func() {
		defer close(outboxDone)
		ob.Run(ctx)
	}()

	// Build router.
	restores := make(chan *backup.Staged, 1)
	updater := update.New(ctx, buildinfo.Version, func() error { return backupBeforeUpdate(db, cfg) })
	router := api.NewRouter(repo, m, ob, cfg, restores, updater)

	// Start HTTP server.
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	srv := &http.Server{
		Addr:         addr,
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("SMS Gateway listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	var staged *backup.Staged
	updated := false
	select {
	case <-stop:
		log.Println("Shutting down...")
	case staged = <-restores:
		defer staged.Discard()
		log.Println("Restoring a backup; the server will restart...")
	case <-updater.Ready():
		updated = true
		log.Println("Restarting into the new version...")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		if staged == nil && !updated {
			return exit, fmt.Errorf("server shutdown: %w", err)
		}
		log.Printf("Closing requests still open: %v", err)
		srv.Close()
	}
	if staged == nil && !updated {
		log.Println("Server stopped")
		return exit, nil
	}

	// Stop using the database before replacing it or the process. The queue may
	// be in the middle of a send, whose outcome has to be recorded.
	cancel()
	select {
	case <-outboxDone:
	case <-time.After(outboxStopTimeout):
		if updated {
			log.Println("An SMS is still being sent; restarting without its outcome.")
			return relaunch, nil
		}
		log.Println("Restore abandoned: an SMS is still being sent. Restarting with the current database.")
		return restart, nil
	}
	if updated {
		return relaunch, nil
	}
	if err := applyRestore(db, staged, database.SQLitePath(cfg.DBDSN)); err != nil {
		log.Printf("Restore failed, restarting with the current database: %v", err)
	}
	return restart, nil
}

// relaunchSelf replaces the process with the binary now at exe. It keeps the
// PID, so systemd sees the same service running. It only returns on failure.
func relaunchSelf(exe string) error {
	err := syscall.Exec(exe, os.Args, os.Environ()) //nolint:gosec // our own binary and arguments
	return fmt.Errorf("starting the new version: %w", err)
}

// applyRestore replaces the live SQLite database, which it closes, with the
// staged one. On failure the live database is left in place.
func applyRestore(db *sql.DB, staged *backup.Staged, dbPath string) error {
	if err := database.CarryOver(db, staged.DBFile); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return fmt.Errorf("closing database: %w", err)
	}
	res, err := staged.Apply(backup.RestoreOptions{DBPath: dbPath, SkipConfig: true, Force: true})
	if err != nil {
		return err
	}
	log.Printf("Restored backup from %s (version %s)", res.Manifest.CreatedAt.Local().Format(time.RFC3339), res.Manifest.AppVersion)
	for _, kept := range res.Kept {
		log.Printf("Kept previous file as %s", kept)
	}
	return nil
}

// receiveSMS returns the modem receiver callback: it stores each inbound SMS and
// notifies webhooks subscribed to message.received. Returning an error keeps
// the message on the SIM so the next poll retries it.
func receiveSMS(repo *database.Repository, webhooks *webhook.Dispatcher) func(from, body string) error {
	return func(from, body string) error {
		// The body is not logged: inbound SMS often carry one-time codes, and
		// logs are kept longer and read more widely than the database.
		log.Printf("Received SMS from %s (%d characters)", from, utf8.RuneCountInString(body))
		msg, err := repo.CreateMessage(models.DirectionInbound, from, body, models.StatusReceived, nil, false)
		if err != nil {
			log.Printf("Error saving inbound SMS: %v", err)
			return err
		}
		webhooks.Dispatch(models.EventMessageReceived, msg)
		return nil
	}
}

// legacyAdminPassword is the fixed password earlier releases gave the seeded
// admin account.
const legacyAdminPassword = "admin123"

// prepareAdmin keeps the admin account from being reachable with a well-known
// password. With no users it creates "admin" with a random password; if the
// admin still has the legacy password it never changed, that password is
// replaced. It returns the new password, which must be shown to the operator,
// or "" when nothing changed. Either way the admin must change it on first
// login.
func prepareAdmin(repo *database.Repository) (string, error) {
	password, err := auth.GeneratePassword()
	if err != nil {
		return "", err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return "", err
	}

	seeded, err := repo.SeedDefaultAdmin(hash)
	if err != nil {
		return "", err
	}
	if seeded {
		return password, nil
	}

	admin, err := repo.GetUserByUsername("admin")
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !admin.MustChangePassword || !auth.CheckPassword(legacyAdminPassword, admin.PasswordHash) {
		return "", nil
	}
	if err := repo.ResetPassword(admin.ID, hash); err != nil {
		return "", err
	}
	return password, nil
}

// openDB loads config and opens a database connection.
func openDB() (*database.Repository, func(), error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("loading config: %w", err)
	}
	db, err := database.New(cfg.DBDriver, cfg.DBDSN)
	if err != nil {
		return nil, nil, fmt.Errorf("opening database: %w", err)
	}
	repo := database.NewRepository(db)
	cleanup := func() { db.Close() }
	return repo, cleanup, nil
}

func userCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "user",
		Short: "User management commands",
	}

	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new user",
		RunE: func(cmd *cobra.Command, _ []string) error {
			username, _ := cmd.Flags().GetString("username")
			password, _ := cmd.Flags().GetString("password")
			isAdmin, _ := cmd.Flags().GetBool("admin")

			if username == "" || password == "" {
				return fmt.Errorf("--username and --password are required")
			}

			repo, cleanup, err := openDB()
			if err != nil {
				return err
			}
			defer cleanup()

			hash, err := auth.HashPassword(password)
			if err != nil {
				return fmt.Errorf("hashing password: %w", err)
			}

			user, err := repo.CreateUser(username, hash, isAdmin, false)
			if err != nil {
				return fmt.Errorf("creating user: %w", err)
			}

			fmt.Printf("User created:\n")
			fmt.Printf("  ID:       %s\n", user.ID)
			fmt.Printf("  Username: %s\n", user.Username)
			fmt.Printf("  Admin:    %t\n", user.IsAdmin)
			fmt.Printf("  Created:  %s\n", user.CreatedAt.Format(time.RFC3339))
			return nil
		},
	}
	createCmd.Flags().String("username", "", "Username for the new user")
	createCmd.Flags().String("password", "", "Password for the new user")
	createCmd.Flags().Bool("admin", false, "Grant admin privileges")

	cmd.AddCommand(createCmd)
	return cmd
}

func apikeyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "apikey",
		Short: "API key management commands",
	}

	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new API key",
		RunE: func(cmd *cobra.Command, _ []string) error {
			label, _ := cmd.Flags().GetString("label")
			userID, _ := cmd.Flags().GetString("user-id")

			if label == "" || userID == "" {
				return fmt.Errorf("--label and --user-id are required")
			}

			repo, cleanup, err := openDB()
			if err != nil {
				return err
			}
			defer cleanup()

			key, err := auth.GenerateAPIKey()
			if err != nil {
				return fmt.Errorf("generating API key: %w", err)
			}

			apiKey, err := repo.CreateAPIKey(key, label, userID, false)
			if err != nil {
				return fmt.Errorf("creating API key: %w", err)
			}

			fmt.Printf("API key created:\n")
			fmt.Printf("  ID:    %s\n", apiKey.ID)
			fmt.Printf("  Label: %s\n", apiKey.Label)
			fmt.Printf("  User:  %s\n", apiKey.UserID)
			fmt.Printf("  Key:   %s\n", apiKey.Key)
			fmt.Println("\nSave this key now - it will not be shown again.")
			return nil
		},
	}
	createCmd.Flags().String("label", "", "Label for the API key")
	createCmd.Flags().String("user-id", "", "User ID to associate with the key")

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List all API keys",
		RunE: func(_ *cobra.Command, _ []string) error {
			repo, cleanup, err := openDB()
			if err != nil {
				return err
			}
			defer cleanup()

			keys, err := repo.ListAPIKeys(database.ListOptions{})
			if err != nil {
				return fmt.Errorf("listing API keys: %w", err)
			}

			if len(keys) == 0 {
				fmt.Println("No API keys found.")
				return nil
			}

			fmt.Printf("%-36s  %-20s  %-36s  %-8s  %s\n", "ID", "LABEL", "USER_ID", "ACTIVE", "CREATED")
			for _, k := range keys {
				fmt.Printf("%-36s  %-20s  %-36s  %-8t  %s\n",
					k.ID, k.Label, k.UserID, k.IsActive, k.CreatedAt.Format(time.RFC3339))
			}
			return nil
		},
	}

	revokeCmd := &cobra.Command{
		Use:   "revoke",
		Short: "Revoke (deactivate) an API key",
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, _ := cmd.Flags().GetString("id")
			if id == "" {
				return fmt.Errorf("--id is required")
			}

			repo, cleanup, err := openDB()
			if err != nil {
				return err
			}
			defer cleanup()

			if err := repo.DeactivateAPIKey(id, ""); err != nil {
				return fmt.Errorf("revoking API key: %w", err)
			}

			fmt.Printf("API key %s has been revoked.\n", id)
			return nil
		},
	}
	revokeCmd.Flags().String("id", "", "ID of the API key to revoke")

	cmd.AddCommand(createCmd, listCmd, revokeCmd)
	return cmd
}

func migrateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Database migration commands",
	}

	cmd.AddCommand(&cobra.Command{
		Use:   "up",
		Short: "Run all pending migrations",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			db, err := database.New(cfg.DBDriver, cfg.DBDSN)
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			defer db.Close()

			return database.RunMigrations(db, cfg.DBDriver, smsgateway.MigrationsFS)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "down",
		Short: "Roll back the last migration",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			db, err := database.New(cfg.DBDriver, cfg.DBDSN)
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			defer db.Close()

			return database.MigrateDown(db, cfg.DBDriver, smsgateway.MigrationsFS)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show migration status",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			db, err := database.New(cfg.DBDriver, cfg.DBDSN)
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			defer db.Close()

			return database.MigrateStatus(db, cfg.DBDriver, smsgateway.MigrationsFS)
		},
	})

	return cmd
}
