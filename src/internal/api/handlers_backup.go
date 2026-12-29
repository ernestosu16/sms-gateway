package api

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"time"

	smsgateway "github.com/mattboston/sms-gateway"
	"github.com/mattboston/sms-gateway/internal/apperr"
	"github.com/mattboston/sms-gateway/internal/auth"
	"github.com/mattboston/sms-gateway/internal/backup"
	"github.com/mattboston/sms-gateway/internal/buildinfo"
	"github.com/mattboston/sms-gateway/internal/config"
	"github.com/mattboston/sms-gateway/internal/database"
	"github.com/mattboston/sms-gateway/internal/models"
)

const (
	restorePath = "/api/v1/backup/restore"

	// maxBackupUploadBytes caps an uploaded backup, which is compressed.
	maxBackupUploadBytes = 1 << 30

	// backupTransferTimeout replaces the server's short timeouts for requests
	// that carry a whole backup, possibly over a slow link.
	backupTransferTimeout = 30 * time.Minute

	maxPasswordBytes = 1 << 10
)

// BackupHandler lets admins download a backup and restore one.
//
// Both ask for the admin's password again: a backup holds the JWT secret and
// every password hash, and a restore replaces every account, so neither may be
// within reach of a stolen session alone.
type BackupHandler struct {
	repo     *database.Repository
	cfg      *config.Config
	restores chan<- *backup.Staged
	throttle *loginThrottle
}

// NewBackupHandler creates a BackupHandler. Checked backups are sent to
// restores, whose receiver swaps the database and restarts the server.
func NewBackupHandler(repo *database.Repository, cfg *config.Config, restores chan<- *backup.Staged) *BackupHandler {
	return &BackupHandler{repo: repo, cfg: cfg, restores: restores, throttle: newLoginThrottle(time.Now)}
}

// HandleCreateBackup sends a backup archive.
//
// @Summary      Download a backup
// @Description  Returns a .tar.gz with a consistent snapshot of the SQLite database and the config file. It holds secrets, so the admin's password is required. Not available with PostgreSQL. Admin only.
// @Tags         Backup
// @Accept       json
// @Produce      application/gzip
// @Param        request  body      models.BackupRequest  true  "Password of the calling admin"
// @Success      200      {file}    file
// @Failure      400      {object}  models.ErrorResponse
// @Failure      401      {object}  models.ErrorResponse
// @Failure      403      {object}  models.ErrorResponse
// @Failure      409      {object}  models.ErrorResponse
// @Failure      429      {object}  models.ErrorResponse
// @Failure      500      {object}  models.ErrorResponse
// @Security     BearerAuth
// @Router       /api/v1/backup [post]
func (h *BackupHandler) HandleCreateBackup(w http.ResponseWriter, r *http.Request) {
	var req models.BackupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if !h.confirmPassword(w, r, req.Password) || !h.requireSQLite(w) {
		return
	}
	extendDeadlines(w)

	// Written to a file first, so a failure is still answered as an error
	// instead of a truncated download.
	f, err := os.CreateTemp("", "sms-gateway-backup-*.tar.gz")
	if err != nil {
		log.Printf("backup: %v", err)
		writeInternalError(w, "failed to create backup")
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()

	now := time.Now()
	if _, err := backup.Create(f, backup.CreateOptions{
		DB:              h.repo.DB(),
		DBDriver:        h.cfg.DBDriver,
		ConfigFile:      h.cfg.ConfigFile,
		GeneratedConfig: h.cfg.EnvFile(),
		AppVersion:      buildinfo.String(),
		Now:             now,
	}); err != nil {
		log.Printf("backup: %v", err)
		writeInternalError(w, "failed to create backup")
		return
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		log.Printf("backup: %v", err)
		writeInternalError(w, "failed to create backup")
		return
	}

	log.Printf("Backup downloaded by user %s", GetUserFromContext(r.Context()).UserID)
	name := "sms-gateway-backup-" + now.Format("20060102-150405") + ".tar.gz"
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Cache-Control", "no-store")
	if _, err := io.Copy(w, f); err != nil {
		log.Printf("backup: sending: %v", err)
	}
}

// HandleRestoreBackup replaces the database with the one in a backup.
//
// @Summary      Restore a backup
// @Description  Checks an uploaded backup and replaces the database with the one it holds. The config file is left as it is. The server answers 202 and restarts by itself; every session is logged out, and the previous database is kept next to the new one with a .pre-restore suffix. Not available with PostgreSQL. Admin only.
// @Tags         Backup
// @Accept       multipart/form-data
// @Produce      json
// @Param        password  formData  string  true  "Password of the calling admin; must come before the file"
// @Param        file      formData  file    true  "Backup archive (.tar.gz)"
// @Success      202       {object}  models.RestoreResponse
// @Failure      400       {object}  models.ErrorResponse
// @Failure      401       {object}  models.ErrorResponse
// @Failure      403       {object}  models.ErrorResponse
// @Failure      409       {object}  models.ErrorResponse
// @Failure      413       {object}  models.ErrorResponse
// @Failure      429       {object}  models.ErrorResponse
// @Security     BearerAuth
// @Router       /api/v1/backup/restore [post]
func (h *BackupHandler) HandleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	extendDeadlines(w)
	// Browsers report a connection error instead of the answer when the server
	// stops reading half way through an upload.
	defer func() { _, _ = io.Copy(io.Discard, r.Body) }()

	// Parts are read in order rather than with ParseMultipartForm, so nothing
	// is stored before the password has been checked.
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	part, err := nextPart(mr, "password")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_body", "the password field must come first")
		return
	}
	password, err := io.ReadAll(io.LimitReader(part, maxPasswordBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if !h.confirmPassword(w, r, string(password)) || !h.requireSQLite(w) {
		return
	}

	file, err := nextPart(mr, "file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "backup_file_required", "a backup file is required")
		return
	}
	staged, err := backup.Stage(file, database.SQLitePath(h.cfg.DBDSN))
	if err != nil {
		log.Printf("restore: refused uploaded backup: %v", err)
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAppError(w, http.StatusRequestEntityTooLarge,
				apperr.New("backup_too_large", "the backup is larger than {max} MB", apperr.Params{"max": tooLarge.Limit >> 20}))
			return
		}
		writeError(w, http.StatusBadRequest, "backup_invalid", "the file is not a valid backup")
		return
	}
	accepted := false
	defer func() {
		if !accepted {
			staged.Discard()
		}
	}()

	if staged.DBFile == "" {
		writeError(w, http.StatusBadRequest, "backup_without_database", "the backup holds no database")
		return
	}
	if err := database.PrepareRestored(staged.DBFile, smsgateway.MigrationsFS); err != nil {
		log.Printf("restore: refused uploaded backup: %v", err)
		switch {
		case errors.Is(err, database.ErrNewerSchema):
			writeError(w, http.StatusBadRequest, "backup_too_new", err.Error())
		case errors.Is(err, database.ErrNoAdmin):
			writeError(w, http.StatusBadRequest, "backup_without_admin", err.Error())
		default:
			writeError(w, http.StatusBadRequest, "backup_invalid", "the file is not a valid backup")
		}
		return
	}

	createdAt := staged.Manifest.CreatedAt
	select {
	case h.restores <- staged:
		accepted = true
	default:
		writeError(w, http.StatusConflict, "restore_in_progress", "another restore is in progress")
		return
	}
	log.Printf("Restore requested by user %s", GetUserFromContext(r.Context()).UserID)
	// The server waits for this response before it shuts down.
	writeJSON(w, http.StatusAccepted, models.RestoreResponse{
		Message:         "backup accepted, restarting",
		BackupCreatedAt: createdAt,
	})
}

// confirmPassword checks the calling admin's password, answering the request
// itself when it does not match.
func (h *BackupHandler) confirmPassword(w http.ResponseWriter, r *http.Request, password string) bool {
	userID := GetUserFromContext(r.Context()).UserID
	if wait := h.throttle.retryAfter(userID); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Round(time.Second)/time.Second)))
		writeError(w, http.StatusTooManyRequests, "too_many_login_attempts", "too many failed attempts, try again later")
		return false
	}
	user, err := h.repo.GetUserByID(userID)
	if err != nil {
		writeInternalError(w, "failed to load user")
		return false
	}
	if !auth.CheckPassword(password, user.PasswordHash) {
		h.throttle.fail(userID)
		writeError(w, http.StatusUnauthorized, "current_password_incorrect", "current password is incorrect")
		return false
	}
	h.throttle.reset(userID)
	return true
}

func (h *BackupHandler) requireSQLite(w http.ResponseWriter) bool {
	if h.cfg.DBDriver == "sqlite" {
		return true
	}
	writeError(w, http.StatusConflict, "backup_requires_sqlite", "backups cover SQLite only; use pg_dump and pg_restore for PostgreSQL")
	return false
}

// nextPart returns the next part of the form, which must be the named field.
func nextPart(mr *multipart.Reader, name string) (*multipart.Part, error) {
	part, err := mr.NextPart()
	if err != nil {
		return nil, err
	}
	if part.FormName() != name {
		return nil, errors.New("unexpected form field")
	}
	return part, nil
}

// extendDeadlines gives the request time to carry a backup. Writers without
// deadlines, as in tests, need no extension.
func extendDeadlines(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(backupTransferTimeout)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
}
