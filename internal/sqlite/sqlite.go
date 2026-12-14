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
	"strings"

	driver "modernc.org/sqlite"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
)

const (
	busyTimeout = "busy_timeout(10000)"
	header      = "SQLite format 3\x00"
)

var sidecars = []string{"-wal", "-shm", "-journal"}

// Test checks that the database can be opened and returns the SQLite version.
func Test(ctx context.Context, path string) (string, error) {
	if err := checkDatabaseFile(path); err != nil {
		return "", err
	}
	db, err := open(path, "rw")
	if err != nil {
		return "", err
	}
	defer db.Close()

	var version string
	var tables int
	err = db.QueryRowContext(ctx, "SELECT sqlite_version(), (SELECT count(*) FROM sqlite_schema)").Scan(&version, &tables)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return "SQLite " + version, nil
}

// Name is what backups of the database at path are called.
func Name(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// Backup writes a compressed snapshot of the database at src into dir and
// returns the path of the new file. The snapshot is checked for integrity and
// needs temporary space in dir for an uncompressed copy.
func Backup(ctx context.Context, src, dir string) (string, error) {
	if err := checkDatabaseFile(src); err != nil {
		return "", fmt.Errorf("source database: %w", err)
	}
	dst, err := backupfile.Name(dir, Name(src), ".db"+backupfile.CompressedSuffix)
	if err != nil {
		return "", err
	}
	err = backupfile.CreateBackup(ctx, dst, func(partial string) error {
		plain, cleanup, err := backupfile.Temp(dir, filepath.Base(dst))
		if err != nil {
			return err
		}
		defer cleanup()
		if err := snapshot(ctx, src, plain); err != nil {
			return err
		}
		if err := backupfile.CompressFile(ctx, plain, partial); err != nil {
			return err
		}
		return checkCompressed(ctx, partial, plain)
	})
	if err != nil {
		return "", err
	}
	return dst, nil
}

// Verify checks that the backup holds an intact database. A compressed backup
// is unpacked next to itself for the check.
func Verify(ctx context.Context, backup string) error {
	plain, cleanup, err := unpack(ctx, backup, filepath.Dir(backup))
	if err != nil {
		return err
	}
	defer cleanup()
	return checkDatabase(ctx, plain)
}

// Restore loads the backup file into target. An existing target is replaced
// only when force is set.
func Restore(ctx context.Context, backup, target string, force bool) error {
	backupInfo, err := os.Stat(backup)
	if err != nil {
		return fmt.Errorf("backup file: %w", err)
	}

	targetInfo, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return restoreNew(ctx, backup, target)
	}
	if err != nil {
		return fmt.Errorf("target: %w", err)
	}
	if os.SameFile(targetInfo, backupInfo) {
		return errors.New("target and backup file are the same file")
	}
	if !force {
		return fmt.Errorf("%s already exists; use --force to overwrite it", target)
	}

	plain, cleanup, err := unpack(ctx, backup, filepath.Dir(target))
	if err != nil {
		return err
	}
	defer cleanup()
	if err := checkDatabase(ctx, plain); err != nil {
		return err
	}
	return overwrite(ctx, plain, target)
}

func restoreNew(ctx context.Context, backup, target string) error {
	// SQLite would replay a leftover journal or WAL into the new file.
	for _, suffix := range sidecars {
		if _, err := os.Lstat(target + suffix); err == nil {
			return fmt.Errorf("%s exists without its database; move it away before restoring", target+suffix)
		}
	}
	compressed, err := backupfile.Compressed(backup)
	if err != nil {
		return fmt.Errorf("backup file: %w", err)
	}
	return backupfile.Create(ctx, target, func(partial string) error {
		if compressed {
			if err := backupfile.Unpack(ctx, backup, partial); err != nil {
				return fmt.Errorf("backup file %s: %w", backup, err)
			}
			return checkDatabase(ctx, partial)
		}
		// An uncompressed file may have a WAL beside it, which a plain copy
		// would lose.
		if err := checkDatabase(ctx, backup); err != nil {
			return err
		}
		return snapshot(ctx, backup, partial)
	})
}

// unpack returns the path of an uncompressed copy of the backup, which is the
// backup itself if it is not compressed.
func unpack(ctx context.Context, backup, dir string) (string, func(), error) {
	compressed, err := backupfile.Compressed(backup)
	if err != nil {
		return "", nil, fmt.Errorf("backup file: %w", err)
	}
	if !compressed {
		return backup, func() {}, nil
	}
	plain, cleanup, err := backupfile.Temp(dir, filepath.Base(backup))
	if err != nil {
		return "", nil, err
	}
	if err := backupfile.Unpack(ctx, backup, plain); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("backup file %s: %w", backup, err)
	}
	return plain, cleanup, nil
}

func checkDatabase(ctx context.Context, path string) error {
	if err := checkDatabaseFile(path); err != nil {
		return fmt.Errorf("backup file: %w", err)
	}
	if err := integrityCheck(ctx, path); err != nil {
		return fmt.Errorf("backup file %s: %w", path, err)
	}
	return nil
}

// checkCompressed reads the compressed file back and compares its length with
// the snapshot it was made from.
func checkCompressed(ctx context.Context, compressed, plain string) error {
	info, err := os.Stat(plain)
	if err != nil {
		return err
	}
	r, err := backupfile.Open(compressed)
	if err != nil {
		return err
	}
	defer r.Close()
	n, err := io.Copy(io.Discard, backupfile.WithContext(ctx, r))
	if err != nil {
		return fmt.Errorf("reading back the compressed backup: %w", err)
	}
	if n != info.Size() {
		return fmt.Errorf("compressed backup holds %d bytes, not %d", n, info.Size())
	}
	return nil
}

// snapshot writes a copy of the database at src into the empty file dst with
// VACUUM INTO, which reads one consistent state even while other processes are
// writing.
func snapshot(ctx context.Context, src, dst string) error {
	db, err := open(src, "rw")
	if err != nil {
		return err
	}
	defer db.Close()

	// VACUUM INTO accepts an existing file as long as it is empty.
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return fmt.Errorf("snapshot of %s: %w", src, err)
	}
	if err := integrityCheck(ctx, dst); err != nil {
		return fmt.Errorf("new copy of %s: %w", src, err)
	}
	return nil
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
