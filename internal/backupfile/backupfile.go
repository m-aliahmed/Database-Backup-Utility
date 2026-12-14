// Package backupfile handles backup files: writing them so that they appear
// under their final name only once complete, compression, checksums and listing.
package backupfile

import (
	"context"
	"errors"
	"fmt"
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
