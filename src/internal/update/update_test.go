package update

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	for _, tc := range []struct {
		latest, current string
		want            bool
	}{
		{"0.3.0", "0.2.0", true},
		{"0.10.0", "0.9.9", true},
		{"v1.0.0", "0.9.9", true},
		{"0.2.0", "0.2.0", false},
		{"0.1.9", "0.2.0", false},
		// Built from commits after 0.2.0.
		{"0.2.0", "0.2.0-3-gabc1234", false},
		{"0.2.1", "0.2.0-3-gabc1234", true},
		{"0.2.0", "dev", false},
		{"nightly", "0.2.0", false},
	} {
		if got := newer(tc.latest, tc.current); got != tc.want {
			t.Errorf("newer(%q, %q) = %t, want %t", tc.latest, tc.current, got, tc.want)
		}
	}
}

func TestAssetName(t *testing.T) {
	for want, in := range map[string][3]string{
		"sms-gateway-linux-amd64":       {"linux", "amd64", "6"},
		"sms-gateway-linux-arm7":        {"linux", "arm", "7"},
		"sms-gateway-windows-amd64.exe": {"windows", "amd64", ""},
	} {
		if got := assetName(in[0], in[1], in[2]); got != want {
			t.Errorf("assetName(%v) = %q, want %q", in, got, want)
		}
	}
}

// script stands in for a release binary.
func script(version string) string {
	return "#!/bin/sh\necho sms-gateway version " + version + "\n"
}

type fixture struct {
	*Updater
	requests int
	backups  int
}

// newFixture serves release 0.3.0 with the given binary and checksums to an
// updater running 0.2.0.
func newFixture(t *testing.T, binary, checksums string) *fixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in binaries are shell scripts")
	}
	f := &fixture{}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/latest", func(w http.ResponseWriter, _ *http.Request) {
		f.requests++
		fmt.Fprintf(w, `{"tag_name":"0.3.0","html_url":"https://example.test/0.3.0","assets":[
			{"name":"app","browser_download_url":"%[1]s/app"},
			{"name":"checksums.txt","browser_download_url":"%[1]s/sums"}]}`, srv.URL)
	})
	mux.HandleFunc("/app", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, binary) })
	mux.HandleFunc("/sums", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, checksums) })

	exe := filepath.Join(t.TempDir(), "sms-gateway")
	if err := os.WriteFile(exe, []byte(script("0.2.0")), 0o755); err != nil {
		t.Fatal(err)
	}
	f.Updater = &Updater{
		ctx: t.Context(), current: "0.2.0", exe: exe, assetName: "app",
		url: srv.URL + "/latest", ready: make(chan struct{}, 1),
		backup: func() error { f.backups++; return nil },
	}
	return f
}

func sums(binary string) string {
	return fmt.Sprintf("%x  other\n%x  app\n", sha256.Sum256(nil), sha256.Sum256([]byte(binary)))
}

func wantFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s holds %q, want %q", filepath.Base(path), got, want)
	}
}

func TestStatusCachesCheck(t *testing.T) {
	f := newFixture(t, "", "")
	for range 3 {
		s := f.Status(t.Context(), false)
		if !s.Available || s.LatestVersion != "0.3.0" || s.CheckFailed {
			t.Fatalf("status = %+v", s)
		}
	}
	if f.requests != 1 {
		t.Errorf("made %d requests, want 1", f.requests)
	}
	f.Status(t.Context(), true)
	if f.requests != 2 {
		t.Errorf("refresh made %d requests in total, want 2", f.requests)
	}
}

func TestStatusCheckFailed(t *testing.T) {
	f := newFixture(t, "", "")
	f.url += "/missing"
	if s := f.Status(t.Context(), false); !s.CheckFailed || s.Available {
		t.Errorf("status = %+v", s)
	}
	if _, err := f.Install(t.Context()); !errors.Is(err, ErrCheck) {
		t.Errorf("Install = %v, want ErrCheck", err)
	}
}

func TestInstall(t *testing.T) {
	binary := script("0.3.0")
	f := newFixture(t, binary, sums(binary))
	version, err := f.Install(t.Context())
	if err != nil || version != "0.3.0" {
		t.Fatalf("Install = %q, %v", version, err)
	}
	select {
	case <-f.Ready():
	case <-time.After(20 * time.Second):
		t.Fatal("the update did not finish")
	}
	wantFile(t, f.exe, binary)
	wantFile(t, f.exe+".previous", script("0.2.0"))
	if f.backups != 1 {
		t.Errorf("made %d backups, want 1", f.backups)
	}
	if info, _ := os.Stat(f.exe); info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v", info.Mode())
	}
	if _, err := f.Install(t.Context()); !errors.Is(err, ErrInProgress) {
		t.Errorf("second Install = %v, want ErrInProgress", err)
	}
}

func TestInstallRefusals(t *testing.T) {
	good := script("0.3.0")
	for name, tc := range map[string]struct {
		binary, checksums string
		backup            func() error
	}{
		"wrong checksum":   {good, sums("something else"), nil},
		"missing checksum": {good, "", nil},
		"wrong version":    {script("0.1.0"), sums(script("0.1.0")), nil},
		"does not run":     {"#!/bin/sh\nexit 1\n", sums("#!/bin/sh\nexit 1\n"), nil},
		"backup fails":     {good, sums(good), func() error { return errors.New("disk full") }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.binary, tc.checksums)
			if tc.backup != nil {
				f.backup = tc.backup
			}
			if _, err := f.Install(t.Context()); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(20 * time.Second)
			for !f.Status(context.Background(), false).InstallFailed {
				if time.Now().After(deadline) {
					t.Fatal("the update did not fail")
				}
				time.Sleep(10 * time.Millisecond)
			}
			wantFile(t, f.exe, script("0.2.0"))
			if files, _ := os.ReadDir(filepath.Dir(f.exe)); len(files) != 1 {
				t.Errorf("left behind %v", files)
			}
		})
	}
}

func TestInstallNotPossible(t *testing.T) {
	f := newFixture(t, "", "")
	f.current = "0.3.0"
	if _, err := f.Install(t.Context()); !errors.Is(err, ErrUpToDate) {
		t.Errorf("Install = %v, want ErrUpToDate", err)
	}
	f.blocker = BlockerDocker
	if _, err := f.Install(t.Context()); !errors.Is(err, ErrBlocked) {
		t.Errorf("Install = %v, want ErrBlocked", err)
	}
}
