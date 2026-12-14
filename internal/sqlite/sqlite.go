// Package sqlite backs up and restores SQLite database files.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	driver "modernc.org/sqlite"
)

const (
	busyTimeout = "busy_timeout(10000)"
	header      = "SQLite format 3\x00"
)

var sidecars = []string{"-wal", "-shm", "-journal"}

// Backup writes a snapshot of the database at src into dir and returns the
// path of the new file. The file appears under its final name only after it
// has passed an integrity check.
func Backup(ctx context.Context, src, dir string) (string, error) {
	if err := checkDatabaseFile(src); err != nil {
		return "", fmt.Errorf("source database: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("backup directory: %w", err)
	}

	base := strings.TrimSuffix(filepath.Base(src), filepath.Ext(src))
	name := fmt.Sprintf("%s_%s.db", base, time.Now().UTC().Format("20060102T150405Z"))
	dst := filepath.Join(dir, name)

	if err := snapshot(ctx, src, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// Restore loads the backup file into target. An existing target is replaced
// only when force is set.
func Restore(ctx context.Context, backup, target string, force bool) error {
	if err := checkDatabaseFile(backup); err != nil {
		return fmt.Errorf("backup file: %w", err)
	}
	if err := integrityCheck(ctx, backup); err != nil {
		return fmt.Errorf("backup file %s: %w", backup, err)
	}

	targetInfo, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		// SQLite would replay a leftover journal or WAL into the new file.
		for _, suffix := range sidecars {
			if _, err := os.Lstat(target + suffix); err == nil {
				return fmt.Errorf("%s exists without its database; move it away before restoring", target+suffix)
			}
		}
		return snapshot(ctx, backup, target)
	}
	if err != nil {
		return fmt.Errorf("target: %w", err)
	}
	backupInfo, err := os.Stat(backup)
	if err != nil {
		return fmt.Errorf("backup file: %w", err)
	}
	if os.SameFile(targetInfo, backupInfo) {
		return errors.New("target and backup file are the same file")
	}
	if !force {
		return fmt.Errorf("%s already exists; use --force to overwrite it", target)
	}
	return overwrite(ctx, backup, target)
}

// snapshot copies the database at src to a new file at dst with VACUUM INTO,
// which reads one consistent state even while other processes are writing.
func snapshot(ctx context.Context, src, dst string) (err error) {
	// CreateTemp gives a unique name with mode 0600, and VACUUM INTO accepts
	// an existing empty file.
	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".*.partial")
	if err != nil {
		return err
	}
	partial := tmp.Name()
	defer func() {
		// A failed VACUUM INTO can leave a journal next to the partial file.
		os.Remove(partial)
		for _, suffix := range sidecars {
			os.Remove(partial + suffix)
		}
	}()
	if err := tmp.Close(); err != nil {
		return err
	}

	db, err := open(src, "rw")
	if err != nil {
		return err
	}
	defer db.Close()

	abs, err := filepath.Abs(partial)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", abs); err != nil {
		return fmt.Errorf("snapshot of %s: %w", src, err)
	}
	if err := integrityCheck(ctx, partial); err != nil {
		return fmt.Errorf("new copy of %s: %w", src, err)
	}
	if err := syncPath(partial); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publish(partial, dst)
}

// publish gives partial its final name without replacing an existing file.
func publish(partial, dst string) error {
	err := os.Link(partial, dst)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already exists", dst)
	}
	if err != nil {
		// Some filesystems have no hard links.
		if _, statErr := os.Lstat(dst); statErr == nil {
			return fmt.Errorf("%s already exists", dst)
		}
		if err := os.Rename(partial, dst); err != nil {
			return err
		}
	}
	// Windows cannot fsync a directory.
	if runtime.GOOS == "windows" {
		return nil
	}
	return syncPath(filepath.Dir(dst))
}

// overwrite replaces the contents of an existing database through SQLite's
// backup API, which takes the database's own locks. Copying the file over it
// would leave the old -wal file to be replayed on top of the new data.
func overwrite(ctx context.Context, backup, target string) error {
	db, err := open(target, "rw")
	if err != nil {
		return err
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("target %s: %w", target, err)
	}
	defer conn.Close()

	var mode string
	var targetPage int
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("target %s cannot be read (restore to a new path with --target instead): %w", target, err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA page_size").Scan(&targetPage); err != nil {
		return fmt.Errorf("target %s: %w", target, err)
	}
	backupPage, err := pageSize(ctx, backup)
	if err != nil {
		return fmt.Errorf("backup file %s: %w", backup, err)
	}
	// SQLite reports this case only as "attempt to write a readonly database".
	if mode == "wal" && targetPage != backupPage {
		return fmt.Errorf("target is in WAL mode with page size %d but the backup has %d; restore to a new path with --target instead", targetPage, backupPage)
	}

	source, err := uri(backup, "ro")
	if err != nil {
		return err
	}
	err = conn.Raw(func(c any) error {
		restorer, ok := c.(interface {
			NewRestore(string) (*driver.Backup, error)
		})
		if !ok {
			return errors.New("SQLite driver has no restore API")
		}
		r, err := restorer.NewRestore(source)
		if err != nil {
			return err
		}
		more := true
		for more && err == nil {
			if err = ctx.Err(); err == nil {
				more, err = r.Step(1000)
			}
		}
		// Finishing before the last step rolls the target back.
		return errors.Join(err, r.Finish())
	})
	if err != nil {
		return fmt.Errorf("restore into %s: %w", target, err)
	}

	// The data is replaced at this point, so a late signal must not turn the
	// result into a reported failure.
	return check(context.WithoutCancel(ctx), conn.QueryContext)
}

func open(path, mode string) (*sql.DB, error) {
	dsn, err := uri(path, mode)
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite", dsn)
}

// uri builds a file: URI. The mode stops SQLite from creating a database that
// is missing, and escaping keeps "?" or "#" in a path from being read as options.
func uri(path, mode string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.ToSlash(abs)
	if !strings.HasPrefix(abs, "/") {
		abs = "/" + abs
	}
	u := url.URL{
		Scheme:   "file",
		Path:     abs,
		RawQuery: url.Values{"mode": {mode}, "_pragma": {busyTimeout}}.Encode(),
	}
	return u.String(), nil
}

// checkDatabaseFile rejects files SQLite would silently treat as an empty
// database, such as a zero-length file.
func checkDatabaseFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	got := make([]byte, len(header))
	if _, err := io.ReadFull(f, got); err != nil || string(got) != header {
		return fmt.Errorf("%s is not a SQLite database", path)
	}
	return nil
}

func integrityCheck(ctx context.Context, path string) error {
	db, err := open(path, "ro")
	if err != nil {
		return err
	}
	defer db.Close()
	return check(ctx, db.QueryContext)
}

type queryFunc func(context.Context, string, ...any) (*sql.Rows, error)

func check(ctx context.Context, query queryFunc) error {
	rows, err := query(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	defer rows.Close()

	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("integrity check: %w", err)
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("integrity check failed: %s", strings.Join(problems, "; "))
	}
	return nil
}

func pageSize(ctx context.Context, path string) (int, error) {
	db, err := open(path, "ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()

	var n int
	err = db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&n)
	return n, err
}

func syncPath(path string) error {
	mode := os.O_RDWR
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		mode = os.O_RDONLY
	}
	f, err := os.OpenFile(path, mode, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
