package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // register sqlite database/sql driver
)

// maxSmallEntry caps the manifest and config entries, which are read into memory.
const maxSmallEntry = 1 << 20

// ErrTargetExists is returned when a file would be replaced without Force.
var ErrTargetExists = errors.New("target already exists")

// RestoreOptions configures Restore.
type RestoreOptions struct {
	// DBPath is where the SQLite database is written. Empty skips the database.
	DBPath string
	// ConfigFile is where the config file is written. Empty skips it.
	ConfigFile string
	// SkipConfig leaves the existing config file untouched.
	SkipConfig bool
	// Force replaces existing files. The previous ones are kept next to them
	// with a .pre-restore-<timestamp> suffix.
	Force bool
	Now   time.Time
}

// Result reports what Restore did.
type Result struct {
	Manifest         *Manifest
	DatabaseRestored bool
	ConfigRestored   bool
	ConfigUnchanged  bool
	// Kept lists the existing files that were moved aside.
	Kept []string
}

// Restore reads an archive written by Create and puts its files in place.
// Nothing is replaced until the whole archive has been read and checked.
func Restore(r io.Reader, opts RestoreOptions) (*Result, error) {
	staged, err := Stage(r, opts.DBPath)
	if err != nil {
		return nil, err
	}
	defer staged.Discard()
	return staged.Apply(opts)
}

// Staged is an archive that has been read and checked but not put in place.
type Staged struct {
	Manifest *Manifest
	// DBFile is the checked database, in a temp file next to its destination.
	// Empty when the archive has none or it was not asked for.
	DBFile string

	config    []byte
	hasConfig bool
}

// Stage reads and checks an archive. The database is unpacked next to dbPath,
// or skipped when dbPath is empty. Call Apply to put the files in place, and
// Discard when done.
func Stage(r io.Reader, dbPath string) (_ *Staged, err error) {
	s := &Staged{}
	defer func() {
		if err != nil {
			s.Discard()
		}
	}()

	var manifestData []byte
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("reading archive: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("unexpected entry in archive: %q", hdr.Name)
		}
		switch hdr.Name {
		case manifestName:
			if manifestData, err = readSmall(tr, hdr.Name); err != nil {
				return nil, err
			}
		case configName:
			if s.config, err = readSmall(tr, hdr.Name); err != nil {
				return nil, err
			}
			s.hasConfig = true
		case databaseName:
			if dbPath == "" {
				continue
			}
			if s.DBFile != "" {
				return nil, fmt.Errorf("repeated entry in archive: %q", hdr.Name)
			}
			if s.DBFile, err = stageDatabase(tr, dbPath); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unexpected entry in archive: %q", hdr.Name)
		}
	}

	if manifestData == nil {
		return nil, errors.New("not an sms-gateway backup: manifest.json missing")
	}
	m := &Manifest{}
	if err := json.Unmarshal(manifestData, m); err != nil {
		return nil, fmt.Errorf("reading manifest: %w", err)
	}
	if m.FormatVersion != FormatVersion {
		return nil, fmt.Errorf("unsupported backup format %d (this version reads format %d)", m.FormatVersion, FormatVersion)
	}
	if m.Database && dbPath != "" && s.DBFile == "" {
		return nil, errors.New("backup is incomplete: database missing")
	}
	s.Manifest = m

	if s.DBFile != "" {
		if err := checkIntegrity(s.DBFile); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Discard removes the staged database unless Apply moved it into place.
func (s *Staged) Discard() {
	if s.DBFile == "" {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(s.DBFile + suffix)
	}
	s.DBFile = ""
}

// Apply puts the staged files in place. If it fails, the files it had already
// moved aside are put back.
func (s *Staged) Apply(opts RestoreOptions) (_ *Result, err error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	writeConfig := s.hasConfig && !opts.SkipConfig && opts.ConfigFile != ""
	res := &Result{Manifest: s.Manifest}
	if writeConfig {
		current, err := os.ReadFile(opts.ConfigFile)
		if err == nil && bytes.Equal(current, s.config) {
			writeConfig = false
			res.ConfigUnchanged = true
		}
	}

	// Check every target before touching any of them.
	if !opts.Force {
		var existing []string
		if s.DBFile != "" && exists(opts.DBPath) {
			existing = append(existing, opts.DBPath)
		}
		if writeConfig && exists(opts.ConfigFile) {
			existing = append(existing, opts.ConfigFile)
		}
		if len(existing) > 0 {
			return nil, fmt.Errorf("%w: %v (use --force to replace; the current files are kept with a .pre-restore suffix)", ErrTargetExists, existing)
		}
	}

	suffix := ".pre-restore-" + now.Format("20060102-150405")

	// A missing database would be replaced by an empty one on the next start,
	// so a failure half way must leave the previous files where they were.
	type move struct{ from, to string }
	var moved []move
	defer func() {
		if err == nil {
			return
		}
		for i := len(moved) - 1; i >= 0; i-- {
			if backErr := os.Rename(moved[i].to, moved[i].from); backErr != nil {
				err = errors.Join(err, fmt.Errorf("putting back %s: %w", moved[i].from, backErr))
			}
		}
	}()
	aside := func(path string) error {
		kept, err := moveAside(path, suffix)
		if err != nil {
			return err
		}
		if kept != "" {
			moved = append(moved, move{path, kept})
			res.Kept = append(res.Kept, kept)
		}
		return nil
	}

	if s.DBFile != "" {
		// The -wal and -shm files belong to the old database; leaving them would
		// replay old pages over the restored one.
		for _, p := range []string{opts.DBPath, opts.DBPath + "-wal", opts.DBPath + "-shm"} {
			if err := aside(p); err != nil {
				return nil, err
			}
		}
		if err := os.Rename(s.DBFile, opts.DBPath); err != nil {
			return nil, fmt.Errorf("placing database: %w", err)
		}
		moved = append(moved, move{s.DBFile, opts.DBPath})
		matchParentOwner(opts.DBPath)
		res.DatabaseRestored = true
	}

	if writeConfig {
		if err := aside(opts.ConfigFile); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(opts.ConfigFile, s.config); err != nil {
			return nil, fmt.Errorf("writing config file: %w", err)
		}
		matchParentOwner(opts.ConfigFile)
		res.ConfigRestored = true
	}

	s.DBFile = ""
	return res, nil
}

func readSmall(r io.Reader, name string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSmallEntry+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", name, err)
	}
	if len(data) > maxSmallEntry {
		return nil, fmt.Errorf("%s is too large", name)
	}
	return data, nil
}

// stageDatabase copies the database entry into a temp file next to dbPath, so
// putting it in place is a rename on the same filesystem.
func stageDatabase(r io.Reader, dbPath string) (string, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("creating database directory: %w", err)
	}
	f, err := os.CreateTemp(dir, ".restore-*.db")
	if err != nil {
		return "", fmt.Errorf("staging database: %w", err)
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", fmt.Errorf("staging database: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("staging database: %w", err)
	}
	return f.Name(), nil
}

// readOnlyDSN returns a SQLite URI for path. An absolute Windows path needs a
// leading slash (file:///C:/dir), or its drive is taken for a host name.
func readOnlyDSN(path string) string {
	if filepath.VolumeName(path) != "" {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro"}).String()
}

func checkIntegrity(path string) error {
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return fmt.Errorf("opening backed up database: %w", err)
	}
	defer db.Close()
	var result string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("checking backed up database: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("backed up database is corrupt: %s", result)
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// moveAside renames path to path+suffix when it exists and returns the new name.
func moveAside(path, suffix string) (string, error) {
	if !exists(path) {
		return "", nil
	}
	dest := path + suffix
	if err := os.Rename(path, dest); err != nil {
		return "", fmt.Errorf("keeping %s: %w", path, err)
	}
	return dest, nil
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".restore-*.conf")
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	if err := f.Chmod(fileMode); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		os.Remove(f.Name())
		return err
	}
	return nil
}
