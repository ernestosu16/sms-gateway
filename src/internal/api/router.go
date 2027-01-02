package api

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	smsgateway "github.com/mattboston/sms-gateway"
	"github.com/mattboston/sms-gateway/internal/apperr"
	"github.com/mattboston/sms-gateway/internal/backup"
	"github.com/mattboston/sms-gateway/internal/config"
	"github.com/mattboston/sms-gateway/internal/database"
	"github.com/mattboston/sms-gateway/internal/models"
	"github.com/mattboston/sms-gateway/internal/modem"
	"github.com/mattboston/sms-gateway/internal/outbox"
	"github.com/mattboston/sms-gateway/internal/update"
	httpSwagger "github.com/swaggo/http-swagger"

	_ "github.com/mattboston/sms-gateway/docs" // register swagger docs
)

// NewRouter creates and configures the chi router with all middleware and routes.
// Backups uploaded to be restored are sent to restores once checked.
func NewRouter(repo *database.Repository, m modem.Modem, ob *outbox.Outbox, cfg *config.Config, restores chan<- *backup.Staged, updater *update.Updater) chi.Router {
	r := chi.NewRouter()

	// Standard middleware.
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(securityHeaders)
	r.Use(limitRequestBody)

	// CORS for dev mode.
	if cfg.DevMode {
		r.Use(cors.Handler(cors.Options{
			AllowedOrigins: []string{"*"},
			AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
			AllowedHeaders: []string{"Accept", "Authorization", "Content-Type", "X-API-Key"},
			// Without this the browser hides X-Total-Count from JS on cross-origin
			// dev requests, so paginated listings cannot read their total.
			ExposedHeaders:   []string{"X-Total-Count"},
			AllowCredentials: true,
			MaxAge:           300,
		}))
	}

	// Handlers.
	authHandler := NewAuthHandler(repo, cfg.JWTSecret)
	smsHandler := NewSMSHandler(repo, ob)
	apiKeyHandler := NewKeyHandler(repo)
	modemHandler := NewModemHandler(m)
	modemProfileHandler := NewModemProfileHandler(repo)
	userHandler := NewUserHandler(repo)
	webhookHandler := NewWebhookHandler(repo)
	contactHandler := NewContactHandler(repo)
	sendPolicyHandler := NewSendPolicyHandler(repo)
	backupHandler := NewBackupHandler(repo, cfg, restores)
	updateHandler := NewUpdateHandler(updater)
	healthHandler := NewHealthHandler(repo, m)

	// Auth middleware shortcuts.
	jwtAuth := AuthMiddleware(cfg.JWTSecret, repo)
	passwordChangeAuth := PasswordChangeAuthMiddleware(cfg.JWTSecret, repo)
	combinedAuth := CombinedAuthMiddleware(cfg.JWTSecret, repo)

	// Public routes.
	r.Get("/api/v1/health", healthHandler.HandleHealth)
	r.Post("/api/v1/auth/login", authHandler.HandleLogin)

	// Routes requiring any authentication (JWT or API key).
	r.Group(func(r chi.Router) {
		r.Use(combinedAuth)

		r.Get("/api/v1/sms/inbox", smsHandler.HandleGetInbox)
		r.Get("/api/v1/sms/outbox", smsHandler.HandleGetOutbox)
		r.Get("/api/v1/sms/stats", smsHandler.HandleMessageStats)
		// chi matches these static segments ahead of /sms/{id}.
		r.Get("/api/v1/sms/conversations", smsHandler.HandleListConversations)
		r.Delete("/api/v1/sms/conversations", smsHandler.HandleDeleteConversation)
		r.Get("/api/v1/sms/conversations/messages", smsHandler.HandleGetConversationMessages)
		r.Put("/api/v1/sms/conversations/read", smsHandler.HandleMarkConversationRead)

		r.Get("/api/v1/contacts", contactHandler.HandleListContacts)
		r.Put("/api/v1/contacts", contactHandler.HandleSaveContact)
		r.Delete("/api/v1/contacts", contactHandler.HandleDeleteContact)
		r.Get("/api/v1/sms/{id}", smsHandler.HandleGetMessage)
		r.Put("/api/v1/sms/{id}/read", smsHandler.HandleMarkRead)
		r.Put("/api/v1/sms/{id}/unread", smsHandler.HandleMarkUnread)
		r.Delete("/api/v1/sms/{id}", smsHandler.HandleDeleteMessage)
		r.Post("/api/v1/sms/send", smsHandler.HandleSendSMS)
		r.Get("/api/v1/sms/send-policy", sendPolicyHandler.HandleGetSendPolicy)

		r.Get("/api/v1/modem/status", modemHandler.HandleModemStatus)
		r.Get("/api/v1/modem/signal", modemHandler.HandleModemSignal)
	})

	// Routes a user who must change their password can still reach.
	r.Group(func(r chi.Router) {
		r.Use(passwordChangeAuth)

		r.Post("/api/v1/auth/logout", authHandler.HandleLogout)
		r.Post("/api/v1/auth/change-password", authHandler.HandleChangePassword)
	})

	// Routes requiring JWT authentication.
	r.Group(func(r chi.Router) {
		r.Use(jwtAuth)

		r.Get("/api/v1/apikeys", apiKeyHandler.HandleListAPIKeys)
		r.Post("/api/v1/apikeys", apiKeyHandler.HandleCreateAPIKey)
		r.Delete("/api/v1/apikeys/{id}", apiKeyHandler.HandleDeactivateAPIKey)
		r.Delete("/api/v1/apikeys/{id}/delete", apiKeyHandler.HandleDeleteAPIKey)
	})

	// Admin-only routes.
	r.Group(func(r chi.Router) {
		r.Use(jwtAuth)
		r.Use(AdminMiddleware)

		r.Post("/api/v1/modem/at", modemHandler.HandleSendATCommand)
		r.Get("/api/v1/modem/at/commands", modemHandler.HandleATCatalog)
		r.Get("/api/v1/modem/info", modemHandler.HandleModemInfo)
		r.Put("/api/v1/sms/send-policy", sendPolicyHandler.HandleUpdateSendPolicy)
		r.Get("/api/v1/modem/profiles", modemProfileHandler.HandleListModemProfiles)
		r.Post("/api/v1/modem/profiles", modemProfileHandler.HandleCreateModemProfile)
		r.Get("/api/v1/modem/profiles/{id}", modemProfileHandler.HandleGetModemProfile)
		r.Put("/api/v1/modem/profiles/{id}", modemProfileHandler.HandleUpdateModemProfile)
		r.Delete("/api/v1/modem/profiles/{id}", modemProfileHandler.HandleDeleteModemProfile)
		r.Get("/api/v1/users", userHandler.HandleListUsers)
		r.Post("/api/v1/users", userHandler.HandleCreateUser)
		r.Delete("/api/v1/users/{id}", userHandler.HandleDeleteUser)
		r.Post("/api/v1/backup", backupHandler.HandleCreateBackup)
		r.Post(restorePath, backupHandler.HandleRestoreBackup)
		r.Get("/api/v1/updates", updateHandler.HandleGetUpdates)
		r.Post("/api/v1/updates/install", updateHandler.HandleInstallUpdate)
		r.Get("/api/v1/webhooks", webhookHandler.HandleListWebhooks)
		r.Post("/api/v1/webhooks", webhookHandler.HandleCreateWebhook)
		r.Put("/api/v1/webhooks/{id}", webhookHandler.HandleUpdateWebhook)
		r.Delete("/api/v1/webhooks/{id}", webhookHandler.HandleDeleteWebhook)
	})

	// Swagger UI.
	r.Get("/swagger/*", httpSwagger.WrapHandler)

	// Serve embedded web UI for non-API routes (SPA fallback).
	webFS, err := fs.Sub(smsgateway.WebFS, "web/dist")
	if err == nil {
		fileServer := http.FileServer(http.FS(webFS))
		r.Get("/*", func(w http.ResponseWriter, r *http.Request) {
			// If the request is for an API route, return 404.
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, http.StatusNotFound, "not_found", "not found")
				return
			}

			// Try to serve the static file. If it doesn't exist, serve index.html (SPA fallback).
			path := strings.TrimPrefix(r.URL.Path, "/")
			if path == "" {
				path = "index.html"
			}

			if _, err := fs.Stat(webFS, path); err != nil {
				// File not found, serve index.html for SPA routing.
				r.URL.Path = "/"
			}

			fileServer.ServeHTTP(w, r)
		})
	}

	return r
}

// writeJSON writes a JSON response with the given status code.
func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("failed to encode JSON response: %v", err)
	}
}

// writeError answers status with a fixed error code and English message.
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, models.ErrorResponse{Error: message, Code: code})
}

// writeAppError answers status with err, keeping the code and params of an
// *apperr.Error so clients can translate it. Any other error is sent as is.
func writeAppError(w http.ResponseWriter, status int, err error) {
	var appErr *apperr.Error
	if errors.As(err, &appErr) {
		writeJSON(w, status, models.ErrorResponse{Error: appErr.Message, Code: appErr.Code, Params: appErr.Params})
		return
	}
	writeJSON(w, status, models.ErrorResponse{Error: err.Error()})
}

// writeInternalError answers 500 with message, which only helps diagnose the
// failure; clients show their own text for the action that failed.
func writeInternalError(w http.ResponseWriter, message string) {
	writeError(w, http.StatusInternalServerError, "internal_error", message)
}

// errNameRequired and nameTooLong validate the name of any named resource.
var errNameRequired = apperr.New("name_required", "name is required", nil)

func nameTooLong(maxLen int) *apperr.Error {
	return apperr.New("name_too_long", "name must be at most {max} characters", apperr.Params{"max": maxLen})
}
