package database

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/mattboston/sms-gateway/internal/models"
)

var (
	// ErrNewerSchema is returned for a database written by a newer version.
	ErrNewerSchema = errors.New("database was written by a newer version of sms-gateway")
	// ErrNoAdmin is returned for a database nobody could administer.
	ErrNoAdmin = errors.New("database has no administrator")
)

// SQLitePath returns the file path of a SQLite DSN, dropping a file: prefix
// and any query parameters.
func SQLitePath(dsn string) string {
	path := strings.TrimPrefix(dsn, "file:")
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	return path
}

// PrepareRestored brings the SQLite database at path, taken from a backup, to
// the current schema and checks that the gateway can run on it. Doing this
// before the database replaces the live one means a bad backup is refused
// rather than found out by a server that no longer starts.
func PrepareRestored(path string, migrationsFS embed.FS) error {
	db, err := New("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := checkSchemaNotNewer(db, migrationsFS); err != nil {
		return err
	}
	if err := RunMigrations(db, "sqlite", migrationsFS); err != nil {
		return err
	}

	var admins int
	if err := db.QueryRow("SELECT COUNT(*) FROM users WHERE is_admin").Scan(&admins); err != nil {
		return fmt.Errorf("counting administrators: %w", err)
	}
	if admins == 0 {
		return ErrNoAdmin
	}
	return nil
}

func checkSchemaNotNewer(db *sql.DB, migrationsFS embed.FS) error {
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect(gooseDriverName("sqlite")); err != nil {
		return fmt.Errorf("setting goose dialect: %w", err)
	}
	migrations, err := goose.CollectMigrations("migrations", 0, math.MaxInt64)
	if err != nil {
		return fmt.Errorf("listing migrations: %w", err)
	}
	latest, err := migrations.Last()
	if err != nil {
		return fmt.Errorf("listing migrations: %w", err)
	}
	version, err := goose.GetDBVersion(db)
	if err != nil {
		return fmt.Errorf("reading schema version: %w", err)
	}
	if version > latest.Version {
		return ErrNewerSchema
	}
	return nil
}

// CarryOver copies into the restored database at path what must not go back
// in time when it replaces current:
//
//   - Token versions move past every version ever issued, so sessions that
//     were logged out or revoked since the backup do not become valid again.
//   - A message still queued in the backup that has since been sent, or has
//     failed, keeps that outcome, so it is not sent a second time.
func CarryOver(current *sql.DB, path string) error {
	ctx := context.Background()
	restored, err := New("sqlite", path)
	if err != nil {
		return err
	}
	defer restored.Close()

	var maxCurrent, maxRestored int64
	const maxVersion = "SELECT COALESCE(MAX(token_version), 0) FROM users"
	if err := current.QueryRow(maxVersion).Scan(&maxCurrent); err != nil {
		return fmt.Errorf("reading token versions: %w", err)
	}
	if err := restored.QueryRow(maxVersion).Scan(&maxRestored); err != nil {
		return fmt.Errorf("reading token versions: %w", err)
	}

	queued, err := queuedIDs(restored)
	if err != nil {
		return err
	}

	tx, err := restored.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("updating restored database: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("UPDATE users SET token_version = ?", max(maxCurrent, maxRestored)+1); err != nil {
		return fmt.Errorf("revoking sessions: %w", err)
	}
	for _, id := range queued {
		var status string
		var reason sql.NullString
		err := current.QueryRow("SELECT status, error_message FROM messages WHERE id = ?", id).Scan(&status, &reason)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && status == string(models.StatusQueued)) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading message %s: %w", id, err)
		}
		if _, err := tx.Exec(
			"UPDATE messages SET status = ?, error_message = ?, updated_at = ? WHERE id = ?",
			status, reason, time.Now().UTC().Format(time.RFC3339), id,
		); err != nil {
			return fmt.Errorf("updating message %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("updating restored database: %w", err)
	}
	return nil
}

func queuedIDs(db *sql.DB) ([]string, error) {
	rows, err := db.Query("SELECT id FROM messages WHERE status = ?", string(models.StatusQueued))
	if err != nil {
		return nil, fmt.Errorf("reading queued messages: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("reading queued messages: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
