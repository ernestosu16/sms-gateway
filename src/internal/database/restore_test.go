package database

import (
	"database/sql"
	"path/filepath"
	"testing"

	smsgateway "github.com/mattboston/sms-gateway"
	"github.com/mattboston/sms-gateway/internal/models"
)

func newFileDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := New("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestCarryOver(t *testing.T) {
	dir := t.TempDir()
	current := newFileDB(t, filepath.Join(dir, "current.db"))
	if err := RunMigrations(current, "sqlite", smsgateway.MigrationsFS); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(current)
	user, err := repo.CreateUser("root", "hash", true, false)
	if err != nil {
		t.Fatal(err)
	}
	queue := func(body string) string {
		t.Helper()
		m, err := repo.CreateMessage(models.DirectionOutbound, "+15550000000", body, models.StatusPending, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.QueueMessage(m.ID, nil); err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	sent, waiting, deleted := queue("sent"), queue("waiting"), queue("deleted")

	backupPath := filepath.Join(dir, "backup.db")
	if _, err := current.Exec("VACUUM INTO ?", backupPath); err != nil {
		t.Fatal(err)
	}

	// Since the backup: one message went out, one was deleted, and the user
	// logged out twice.
	if err := repo.UpdateMessageStatus(sent, models.StatusSent, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := current.Exec("DELETE FROM messages WHERE id = ?", deleted); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := repo.RevokeTokens(user.ID); err != nil {
			t.Fatal(err)
		}
	}
	before, err := repo.GetUserByID(user.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := CarryOver(current, backupPath); err != nil {
		t.Fatalf("CarryOver() error = %v", err)
	}

	restored := NewRepository(newFileDB(t, backupPath))
	for id, want := range map[string]models.MessageStatus{
		sent: models.StatusSent, waiting: models.StatusQueued, deleted: models.StatusQueued,
	} {
		m, err := restored.GetMessage(id)
		if err != nil {
			t.Fatal(err)
		}
		if m.Status != want {
			t.Errorf("message %q status = %s, want %s", m.Body, m.Status, want)
		}
	}
	after, err := restored.GetUserByID(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.TokenVersion <= before.TokenVersion {
		t.Errorf("token version = %d, want above %d so old sessions stay closed", after.TokenVersion, before.TokenVersion)
	}
}
