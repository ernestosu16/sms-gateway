package api

import (
	"net/http"
	"testing"
)

func TestUpdatesAreAdminOnly(t *testing.T) {
	f := newBackupFixture(t, "sqlite")
	regular := loginToken(t, f.h, "regular", backupTestPassword)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/updates"},
		{http.MethodPost, "/api/v1/updates/install"},
	} {
		if w := doJSON(t, f.h, tc.method, tc.path, "", nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session = %d, want 401", tc.method, tc.path, w.Code)
		}
		if w := doJSON(t, f.h, tc.method, tc.path, regular, nil); w.Code != http.StatusForbidden {
			t.Errorf("%s %s as a regular user = %d, want 403", tc.method, tc.path, w.Code)
		}
	}
}
