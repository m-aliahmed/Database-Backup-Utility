package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path"
	"path/filepath"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/s3store"
)

// prune deletes the backups that the retention rules no longer keep, first on
// disk and then in the bucket. With dryRun set it only prints their names.
// The backup whose file name is protect is never deleted.
func prune(ctx context.Context, log *slog.Logger, cfg config.Config, store *s3store.Store, protect string, dryRun bool, stdout io.Writer) (deleted int, err error) {
	rules := cfg.Retention
	name, extensions := backupNames(cfg.Database)
	now := time.Now()

	var uploaded []backupfile.Backup
	if store != nil {
		if uploaded, err = store.List(ctx, name, extensions); err != nil {
			return 0, err
		}
	}

	remove := func(file string, delete func() error) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if dryRun {
			fmt.Fprintln(stdout, "would delete", file)
			return nil
		}
		if err := delete(); err != nil {
			return fmt.Errorf("deleting %s: %w", file, err)
		}
		deleted++
		log.Info("deleted old backup", "file", file)
		return nil
	}

	if keep := rules.Local; keep != nil {
		local, _, err := backupfile.List(cfg.Storage.Path, name, extensions)
		if err != nil {
			return deleted, err
		}
		// With a bucket configured, a file that is not there, such as one
		// whose upload failed, is the only copy.
		inBucket := map[string]int64{}
		for _, b := range uploaded {
			inBucket[path.Base(b.Path)] = b.Size
		}
		for _, b := range backupfile.Expired(local, keep.Last, keep.Days, protect, now) {
			if size, ok := inBucket[filepath.Base(b.Path)]; store != nil && (!ok || size != b.Size) {
				log.Warn("old backup kept on disk because the bucket has no copy of it", "file", b.Path)
				continue
			}
			if err := remove(b.Path, func() error { return backupfile.Remove(b.Path) }); err != nil {
				return deleted, err
			}
		}
	}
	if keep := rules.S3; keep != nil && store != nil {
		for _, b := range backupfile.Expired(uploaded, keep.Last, keep.Days, protect, now) {
			if err := remove(b.Path, func() error { return store.Delete(ctx, b.Path) }); err != nil {
				return deleted, err
			}
		}
	}
	return deleted, nil
}
