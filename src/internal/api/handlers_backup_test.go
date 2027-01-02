package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	smsgateway "github.com/mattboston/sms-gateway"
	"github.com/mattboston/sms-gateway/internal/backup"
	"github.com/mattboston/sms-gateway/internal/config"
	"github.com/mattboston/sms-gateway/internal/database"
	"github.com/mattboston/sms-gateway/internal/models"
	"github.com/mattboston/sms-gateway/internal/modem"
	"github.com/mattboston/sms-gateway/internal/outbox"
	"github.com/mattboston/sms-gateway/internal/webhook"
)

const backupTestPassword = "password123"

type backupFixture struct {
	h        http.Handler
	repo     *database.Repository
	restores chan *backup.Staged
	dir      string
	token    string
}

func newBackupFixture(t *testing.T, driver string) *backupFixture {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "sms-gateway.db")
	db, err := database.New("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.RunMigrations(db, "sqlite", smsgateway.MigrationsFS); err != nil {
		t.Fatal(err)
	}
	repo := database.NewRepository(db)
	m := modem.NewMockModem()
	restores := make(chan *backup.Staged, 1)
	cfg := &config.Config{JWTSecret: testJWTSecret, DBDriver: driver, DBDSN: path}
	h := NewRouter(repo, m, outbox.New(repo, m, webhook.NewDispatcher(t.Context(), repo), 0), cfg, restores, nil)
	createTestUser(t, repo, "root", backupTestPassword, true, false)
	createTestUser(t, repo, "regular", backupTestPassword, false, false)
	return &backupFixture{h: h, repo: repo, restores: restores, dir: dir, token: loginToken(t, h, "root", backupTestPassword)}
}

func (f *backupFixture) download(t *testing.T) []byte {
	t.Helper()
	w := doJSON(t, f.h, http.MethodPost, "/api/v1/backup", f.token, models.BackupRequest{Password: backupTestPassword})
	if w.Code != http.StatusOK {
		t.Fatalf("backup status = %d, body %s", w.Code, w.Body)
	}
	return w.Body.Bytes()
}

func (f *backupFixture) upload(t *testing.T, token, password string, archive []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("password", password)
	part, err := mw.CreateFormFile("file", "backup.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(archive)
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, restorePath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

// wantNothingStaged checks that a refused upload leaves nothing behind.
func (f *backupFixture) wantNothingStaged(t *testing.T) {
	t.Helper()
	if len(f.restores) != 0 {
		t.Error("a refused backup was handed over to be restored")
	}
	if left, _ := filepath.Glob(filepath.Join(f.dir, ".restore-*")); len(left) != 0 {
		t.Errorf("left behind %v", left)
	}
}

func wantError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body models.ErrorResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != status || body.Code != code {
		t.Errorf("got %d %q, want %d %q", w.Code, body.Code, status, code)
	}
}

func TestBackupDownloadAndRestore(t *testing.T) {
	f := newBackupFixture(t, "sqlite")
	archive := f.download(t)

	w := f.upload(t, f.token, backupTestPassword, archive)
	if w.Code != http.StatusAccepted {
		t.Fatalf("restore status = %d, body %s", w.Code, w.Body)
	}
	staged := <-f.restores
	defer staged.Discard()
	if _, err := os.Stat(staged.DBFile); err != nil {
		t.Errorf("staged database: %v", err)
	}
}

func TestRestoreAcceptsUploadsOverTheUsualBodyLimit(t *testing.T) {
	f := newBackupFixture(t, "sqlite")
	// Not an archive, but it must be refused for that and not for its size.
	w := f.upload(t, f.token, backupTestPassword, bytes.Repeat([]byte("x"), 2*maxRequestBodyBytes))
	wantError(t, w, http.StatusBadRequest, "backup_invalid")
}

func TestBackupAccess(t *testing.T) {
	f := newBackupFixture(t, "sqlite")
	archive := f.download(t)
	regular := loginToken(t, f.h, "regular", backupTestPassword)
	req := models.BackupRequest{Password: backupTestPassword}

	wantError(t, doJSON(t, f.h, http.MethodPost, "/api/v1/backup", regular, req), http.StatusForbidden, "admin_access_required")
	wantError(t, f.upload(t, regular, backupTestPassword, archive), http.StatusForbidden, "admin_access_required")

	wantError(t, f.upload(t, f.token, "wrong", archive), http.StatusUnauthorized, "current_password_incorrect")
	for i := 1; i < maxFailedLogins; i++ {
		w := doJSON(t, f.h, http.MethodPost, "/api/v1/backup", f.token, models.BackupRequest{Password: "wrong"})
		wantError(t, w, http.StatusUnauthorized, "current_password_incorrect")
	}
	wantError(t, doJSON(t, f.h, http.MethodPost, "/api/v1/backup", f.token, req), http.StatusTooManyRequests, "too_many_login_attempts")
	f.wantNothingStaged(t)
}

func TestRestoreRefusesUnusableBackups(t *testing.T) {
	for name, tc := range map[string]struct {
		sql  string
		code string
	}{
		"newer version":      {"INSERT INTO goose_db_version (version_id, is_applied) VALUES (99999, 1)", "backup_too_new"},
		"no administrator":   {"UPDATE users SET is_admin = 0", "backup_without_admin"},
		"not our database":   {"DROP TABLE users", "backup_invalid"},
		"truncated database": {"", "backup_invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBackupFixture(t, "sqlite")
			src := newBackupFixture(t, "sqlite")
			var archive []byte
			if tc.sql == "" {
				archive = src.download(t)
				archive = archive[:len(archive)/2]
			} else {
				if _, err := src.repo.DB().Exec("PRAGMA foreign_keys=OFF; " + tc.sql); err != nil {
					t.Fatal(err)
				}
				var buf bytes.Buffer
				if _, err := backup.Create(&buf, backup.CreateOptions{DB: src.repo.DB(), DBDriver: "sqlite"}); err != nil {
					t.Fatal(err)
				}
				archive = buf.Bytes()
			}
			wantError(t, f.upload(t, f.token, backupTestPassword, archive), http.StatusBadRequest, tc.code)
			f.wantNothingStaged(t)
		})
	}
}

func TestRestoreOneAtATime(t *testing.T) {
	f := newBackupFixture(t, "sqlite")
	archive := f.download(t)
	if w := f.upload(t, f.token, backupTestPassword, archive); w.Code != http.StatusAccepted {
		t.Fatalf("restore status = %d", w.Code)
	}
	wantError(t, f.upload(t, f.token, backupTestPassword, archive), http.StatusConflict, "restore_in_progress")
	(<-f.restores).Discard()
	f.wantNothingStaged(t)
}

func TestBackupNeedsSQLite(t *testing.T) {
	f := newBackupFixture(t, "postgres")
	req := models.BackupRequest{Password: backupTestPassword}
	wantError(t, doJSON(t, f.h, http.MethodPost, "/api/v1/backup", f.token, req), http.StatusConflict, "backup_requires_sqlite")
	wantError(t, f.upload(t, f.token, backupTestPassword, nil), http.StatusConflict, "backup_requires_sqlite")
}
