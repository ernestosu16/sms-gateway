// Package update finds newer releases on GitHub and installs them over the
// running binary.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// latestURL describes the newest release. It is fixed at build time on purpose:
// whoever controls it decides what code the gateway runs.
var latestURL = "https://api.github.com/repos/ernestosu16/sms-gateway/releases/latest"

const (
	checksumsName = "checksums.txt"
	tempPattern   = ".sms-gateway-update-*"

	// GitHub allows 60 anonymous requests per hour and address.
	checkTTL = time.Hour
	// failedCheckTTL keeps a server without internet access from making every
	// page load wait for a timeout.
	failedCheckTTL = 5 * time.Minute

	checkTimeout   = 10 * time.Second
	installTimeout = 30 * time.Minute
	runTimeout     = 30 * time.Second

	maxReleaseBytes   = 4 << 20
	maxChecksumsBytes = 1 << 20
	maxBinaryBytes    = 512 << 20
)

// Blocker is why this installation cannot replace its own binary.
type Blocker string

// Blockers, in the order they are checked.
const (
	BlockerNone     Blocker = ""
	BlockerDocker   Blocker = "docker"    // the image is what has to be updated
	BlockerPlatform Blocker = "platform"  // only Linux can replace and relaunch itself
	BlockerDevBuild Blocker = "dev_build" // not a release, so it must not be overwritten
	BlockerReadOnly Blocker = "read_only" // the service user cannot write next to the binary
)

// Errors returned by Install.
var (
	ErrInProgress = errors.New("an update is already in progress")
	ErrBlocked    = errors.New("this installation cannot update itself")
	ErrUpToDate   = errors.New("there is no newer release")
	ErrCheck      = errors.New("could not check for updates")
)

// Status is what is known about updates.
type Status struct {
	CurrentVersion string `json:"current_version"`
	// LatestVersion is empty when no release could be read.
	LatestVersion string     `json:"latest_version,omitempty"`
	ReleaseURL    string     `json:"release_url,omitempty"`
	PublishedAt   *time.Time `json:"published_at,omitempty"`
	Available     bool       `json:"available"`
	CheckFailed   bool       `json:"check_failed"`
	// Blocker is empty when the update can be installed from here.
	Blocker    Blocker `json:"blocker,omitempty" enums:"docker,platform,dev_build,read_only"`
	Installing bool    `json:"installing"`
	// InstallFailed reports that the last installation failed; the log says why.
	InstallFailed bool `json:"install_failed"`
}

type asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

type release struct {
	TagName     string    `json:"tag_name"`
	HTMLURL     string    `json:"html_url"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []asset   `json:"assets"`
}

func (r *release) version() string { return strings.TrimPrefix(r.TagName, "v") }

func (r *release) assetURL(name string) (string, error) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a.URL, nil
		}
	}
	return "", fmt.Errorf("release %s has no %s", r.TagName, name)
}

// Updater checks for releases and installs them.
type Updater struct {
	ctx       context.Context
	current   string
	exe       string
	assetName string
	blocker   Blocker
	url       string
	backup    func() error
	ready     chan struct{}

	// checkMu is held while asking GitHub, so simultaneous checks share one request.
	checkMu sync.Mutex

	mu            sync.Mutex
	latest        *release
	checkErr      error
	checkedAt     time.Time
	installing    bool
	installFailed bool
}

// New returns an Updater for the running binary, whose version is current.
// backup runs before the binary is replaced, and its failure cancels the
// update. An installation in progress is abandoned when ctx ends.
func New(ctx context.Context, current string, backup func() error) *Updater {
	u := &Updater{
		ctx:       ctx,
		current:   current,
		assetName: assetName(runtime.GOOS, runtime.GOARCH, goarm()),
		url:       latestURL,
		backup:    backup,
		ready:     make(chan struct{}, 1),
	}
	exe, err := Executable()
	u.exe = exe
	if err == nil {
		// Downloads cut short by a crash or power loss.
		leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), tempPattern))
		for _, path := range leftovers {
			os.Remove(path)
		}
	}
	u.blocker = findBlocker(current, exe, err)
	return u
}

// Ready receives a value once a new binary is in place and the process should
// relaunch itself.
func (u *Updater) Ready() <-chan struct{} { return u.ready }

// Executable is the path of the running binary, which updates replace.
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

func findBlocker(current, exe string, exeErr error) Blocker {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return BlockerDocker
		}
	}
	if runtime.GOOS != "linux" {
		return BlockerPlatform
	}
	if _, ok := parseVersion(current); !ok || strings.Contains(current, "-") {
		return BlockerDevBuild
	}
	if exeErr != nil {
		return BlockerReadOnly
	}
	f, err := os.CreateTemp(filepath.Dir(exe), tempPattern)
	if err != nil {
		return BlockerReadOnly
	}
	f.Close()
	os.Remove(f.Name())
	return BlockerNone
}

// assetName names the release binary for a platform, as the release workflow does.
func assetName(goos, goarch, arm string) string {
	if goarch == "arm" {
		goarch += arm
	}
	name := "sms-gateway-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// goarm is the ARM version this binary was built for. 6 runs on every
// supported ARM machine, so it is the fallback.
func goarm() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "GOARM" && strings.HasPrefix(s.Value, "7") {
				return "7"
			}
		}
	}
	return "6"
}

// parseVersion reads the X.Y.Z at the start of a release tag or of git
// describe output such as 0.1.5-79-g19bb7a3.
func parseVersion(s string) ([]int, bool) {
	s, _, _ = strings.Cut(strings.TrimPrefix(s, "v"), "-")
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nil, false
	}
	v := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, false
		}
		v[i] = n
	}
	return v, true
}

func newer(latest, current string) bool {
	l, ok := parseVersion(latest)
	if !ok {
		return false
	}
	c, ok := parseVersion(current)
	return ok && slices.Compare(l, c) > 0
}

// Status reports the newest release, asking GitHub when the last answer is old
// or refresh is set.
func (u *Updater) Status(ctx context.Context, refresh bool) Status {
	u.check(ctx, refresh)

	u.mu.Lock()
	defer u.mu.Unlock()
	s := Status{
		CurrentVersion: u.current,
		CheckFailed:    u.checkErr != nil,
		Blocker:        u.blocker,
		Installing:     u.installing,
		InstallFailed:  u.installFailed,
	}
	if u.latest != nil {
		s.LatestVersion = u.latest.version()
		s.ReleaseURL = u.latest.HTMLURL
		s.PublishedAt = &u.latest.PublishedAt
		s.Available = newer(s.LatestVersion, u.current)
	}
	return s
}

func (u *Updater) fresh() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	ttl := checkTTL
	if u.checkErr != nil {
		ttl = failedCheckTTL
	}
	return u.installing || (!u.checkedAt.IsZero() && time.Since(u.checkedAt) < ttl)
}

func (u *Updater) check(ctx context.Context, refresh bool) {
	if !refresh && u.fresh() {
		return
	}
	u.checkMu.Lock()
	defer u.checkMu.Unlock()
	if !refresh && u.fresh() {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	rel, err := u.fetchLatest(ctx)
	if errors.Is(err, context.Canceled) {
		return // the client left; that says nothing about GitHub
	}
	if err != nil {
		log.Printf("update: checking for a new release: %v", err)
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	u.checkErr = err
	u.checkedAt = time.Now()
	if err == nil {
		u.latest = rel
	}
}

func (u *Updater) fetchLatest(ctx context.Context) (*release, error) {
	data, err := fetch(ctx, u.url, maxReleaseBytes)
	if err != nil {
		return nil, err
	}
	var rel release
	if err := json.Unmarshal(data, &rel); err != nil {
		return nil, fmt.Errorf("reading release: %w", err)
	}
	if _, ok := parseVersion(rel.TagName); !ok {
		return nil, fmt.Errorf("unexpected release tag %q", rel.TagName)
	}
	return &rel, nil
}

// Install starts installing the newest release in the background and returns
// its version. Status reports a failure; on success Ready fires.
func (u *Updater) Install(ctx context.Context) (string, error) {
	if u.blocker != BlockerNone {
		return "", ErrBlocked
	}
	u.check(ctx, true)

	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case u.installing:
		return "", ErrInProgress
	case u.checkErr != nil || u.latest == nil:
		return "", ErrCheck
	case !newer(u.latest.version(), u.current):
		return "", ErrUpToDate
	}
	u.installing = true
	u.installFailed = false
	rel := u.latest

	go func() {
		ctx, cancel := context.WithTimeout(u.ctx, installTimeout)
		defer cancel()
		if err := u.install(ctx, rel); err != nil {
			log.Printf("update: installing %s failed, still running %s: %v", rel.version(), u.current, err)
			u.mu.Lock()
			u.installing = false
			u.installFailed = true
			u.mu.Unlock()
			return
		}
		log.Printf("update: installed %s", rel.version())
		// Installing stays set until the process is replaced.
		u.ready <- struct{}{}
	}()
	return rel.version(), nil
}

func (u *Updater) install(ctx context.Context, rel *release) error {
	binaryURL, err := rel.assetURL(u.assetName)
	if err != nil {
		return err
	}
	checksumsURL, err := rel.assetURL(checksumsName)
	if err != nil {
		return err
	}
	checksums, err := fetch(ctx, checksumsURL, maxChecksumsBytes)
	if err != nil {
		return err
	}
	want, err := findChecksum(string(checksums), u.assetName)
	if err != nil {
		return err
	}

	// Next to the binary, so that the final rename stays in one filesystem.
	f, err := os.CreateTemp(filepath.Dir(u.exe), tempPattern)
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	got, err := download(ctx, binaryURL, f)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("checksum mismatch for %s: expected %s, got %s", u.assetName, want, got)
	}
	if err := os.Chmod(tmp, 0o755); err != nil { //nolint:gosec // it is a program
		return err
	}
	if err := checkRuns(ctx, tmp, rel.version()); err != nil {
		return err
	}

	if u.backup != nil {
		if err := u.backup(); err != nil {
			return fmt.Errorf("backing up: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return replace(tmp, u.exe)
}

// checkRuns makes sure the binary works on this machine and is the release it
// claims to be.
func checkRuns(ctx context.Context, path, version string) error {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").CombinedOutput() //nolint:gosec // verified download
	if err != nil {
		return fmt.Errorf("the new binary does not run on this machine: %w: %s", err, out)
	}
	if !slices.Contains(strings.Fields(string(out)), version) {
		return fmt.Errorf("the new binary is not version %s: %s", version, out)
	}
	return nil
}

// replace puts the new binary in place of exe, keeping the old one with a
// .previous suffix. The name exe always refers to a complete binary.
func replace(tmp, exe string) error {
	previous := exe + ".previous"
	if err := os.Remove(previous); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Link(exe, previous); err != nil {
		return fmt.Errorf("keeping the current binary: %w", err)
	}
	return os.Rename(tmp, exe)
}

// findChecksum reads the digest of name from sha256sum output.
func findChecksum(checksums, name string) (string, error) {
	for line := range strings.Lines(checksums) {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("no checksum published for %s", name)
}

func get(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "sms-gateway")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

func fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	body, err := get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(io.LimitReader(body, limit))
}

// download writes url to w and returns its SHA-256.
func download(ctx context.Context, url string, w io.Writer) (string, error) {
	body, err := get(ctx, url)
	if err != nil {
		return "", err
	}
	defer body.Close()
	sum := sha256.New()
	// A download cut by the limit fails the checksum.
	if _, err := io.Copy(io.MultiWriter(w, sum), io.LimitReader(body, maxBinaryBytes)); err != nil {
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
