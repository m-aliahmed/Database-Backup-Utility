// Package backupfile handles backup files: writing them so that they appear
// under their final name only once complete, compression, checksums and listing.
package backupfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Name returns the path for a new backup of the database called base,
// creating dir if needed.
func Name(dir, base, ext string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("backup directory: %w", err)
	}
	name := fmt.Sprintf("%s_%s%s", base, time.Now().UTC().Format(timeLayout), ext)
	return filepath.Join(dir, name), nil
}

// Create calls write with the path of an empty temporary file next to dst and
// gives the file its final name if write succeeds. An existing dst is never
// replaced.
func Create(ctx context.Context, dst string, write func(partial string) error) error {
	return create(ctx, dst, write, false)
}

// CreateBackup is Create for a backup: it also writes the checksum file, before
// the backup gets its name, so that a finished backup always has one.
func CreateBackup(ctx context.Context, dst string, write func(partial string) error) error {
	return create(ctx, dst, write, true)
}

func create(ctx context.Context, dst string, write func(partial string) error, checksum bool) error {
	partial, cleanup, err := Temp(filepath.Dir(dst), filepath.Base(dst))
	if err != nil {
		return err
	}
	defer cleanup()

	if err := write(partial); err != nil {
		return err
	}
	if err := syncPath(partial, os.O_RDWR); err != nil {
		return err
	}
	if checksum {
		if err := writeChecksum(ctx, partial, dst); err != nil {
			return err
		}
	}
	err = ctx.Err()
	if err == nil {
		err = publish(partial, dst)
	}
	if err != nil && checksum {
		os.Remove(dst + ChecksumSuffix)
	}
	return err
}

// Temp creates an empty temporary file in dir, named after name and readable
// only by this user. The returned function removes it.
func Temp(dir, name string) (path string, cleanup func(), err error) {
	// CreateTemp gives a unique name with mode 0600.
	f, err := os.CreateTemp(dir, name+".*.partial")
	if err != nil {
		return "", nil, err
	}
	path, err = filepath.Abs(f.Name())
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	return path, func() { remove(path) }, nil
}

// remove deletes the temporary file and the journals SQLite can leave beside
// it after a failure.
func remove(partial string) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		os.Remove(partial + suffix)
	}
}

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
	return syncPath(filepath.Dir(dst), os.O_RDONLY)
}

func syncPath(path string, mode int) error {
	f, err := os.OpenFile(path, mode, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Replace rewrites the backup at path with what transform makes of its contents,
// and its checksum file with it. Both are swapped in with renames, so a failure
// leaves the backup as it was, and a crash between the two renames leaves a
// checksum that does not match, which is reported when the backup is used.
func Replace(ctx context.Context, path string, transform func(dst io.Writer, src io.Reader) error) error {
	dir := filepath.Dir(path)
	partial, cleanup, err := Temp(dir, filepath.Base(path))
	if err != nil {
		return err
	}
	defer cleanup()

	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(partial, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = transform(out, WithContext(ctx, in))
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}

	sum, err := hashFile(ctx, partial)
	if err != nil {
		return err
	}
	sumPartial, sumCleanup, err := Temp(dir, filepath.Base(path)+ChecksumSuffix)
	if err != nil {
		return err
	}
	defer sumCleanup()
	if err := os.WriteFile(sumPartial, fmt.Appendf(nil, "%s  %s\n", sum, filepath.Base(path)), 0o600); err != nil {
		return err
	}
	if err := syncPath(sumPartial, os.O_RDWR); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(partial, path); err != nil {
		return err
	}
	if err := os.Rename(sumPartial, path+ChecksumSuffix); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	return syncPath(dir, os.O_RDONLY)
}
