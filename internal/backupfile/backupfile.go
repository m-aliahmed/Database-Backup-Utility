// Package backupfile writes files that appear under their final name only
// once they are complete.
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
	name := fmt.Sprintf("%s_%s%s", base, time.Now().UTC().Format("20060102T150405Z"), ext)
	return filepath.Join(dir, name), nil
}

// Create calls write with the path of an empty temporary file next to dst and
// gives the file its final name if write succeeds. An existing dst is never
// replaced.
func Create(ctx context.Context, dst string, write func(partial string) error) error {
	// CreateTemp gives a unique name with mode 0600.
	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".*.partial")
	if err != nil {
		return err
	}
	partial, err := filepath.Abs(tmp.Name())
	if err != nil {
		return errors.Join(err, tmp.Close())
	}
	defer remove(partial)
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := write(partial); err != nil {
		return err
	}
	if err := syncPath(partial, os.O_RDWR); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publish(partial, dst)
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
