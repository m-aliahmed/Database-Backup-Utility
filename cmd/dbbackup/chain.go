package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/crypt"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/mysql"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/postgres"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/s3store"
)

// chainer is what chainBackup needs of an engine. P is what an archive says
// about itself.
type chainer[P any] struct {
	// readParent reads it from the start of an archive.
	readParent func(io.Reader) (*P, error)
	// backup writes an archive; without parent, a full one.
	backup func(ctx context.Context, dir, extension string, parent *P) (string, error)
	// broken is what backup returns when only a full backup is possible.
	broken error
}

func postgresChainer(db postgres.DB, keys *crypt.Keys) chainer[postgres.Parent] {
	return chainer[postgres.Parent]{readerFor(keys, postgres.ReadParent), db.BaseBackup, postgres.ErrChainBroken}
}

func mysqlChainer(db mysql.DB, keys *crypt.Keys) chainer[mysql.Meta] {
	return chainer[mysql.Meta]{readerFor(keys, mysql.ReadParent), db.BackupChain, mysql.ErrChainBroken}
}

// chainBackup makes a backup of the kind for a database with incremental backups
// turned on. If the changes since an earlier backup cannot be had, it makes a
// full one and says why in note.
func chainBackup[P any](ctx context.Context, log *slog.Logger, cfg config.Config, c chainer[P], store *s3store.Store, kind string) (file, note string, err error) {
	dir := cfg.Storage.Path
	full := func(reason string) (string, string, error) {
		note = fmt.Sprintf("made a full backup instead of %s: %s", article(kind), reason)
		log.Warn(note)
		file, err := c.backup(ctx, dir, backupfile.ChainExtension(backupfile.Full, time.Time{}), nil)
		return file, note, err
	}
	if kind == backupfile.Full {
		file, err = c.backup(ctx, dir, backupfile.ChainExtension(backupfile.Full, time.Time{}), nil)
		return file, "", err
	}

	// With S3, a parent has to be in the bucket, or the chain there is broken.
	name, extensions := backupNames(cfg.Database)
	var backups []backupfile.Backup
	if store != nil {
		backups, err = store.List(ctx, name, extensions)
	} else {
		backups, _, err = backupfile.List(dir, name, extensions)
	}
	if err != nil {
		return "", "", err
	}
	i := slices.IndexFunc(backups, func(b backupfile.Backup) bool {
		return backupfile.InChain(path.Base(filepath.ToSlash(b.Path))) && (kind == backupfile.Incremental || b.Type == backupfile.Full)
	})
	if i < 0 {
		return full("there is no earlier full backup")
	}
	parent := backups[i]
	parentName := path.Base(filepath.ToSlash(parent.Path))
	if _, err := backupfile.Chain(backups, parentName); err != nil {
		return full(err.Error())
	}
	earlier, err := readParent(ctx, store, dir, parent, c.readParent)
	if err != nil {
		return "", "", fmt.Errorf("reading the earlier backup %s: %w", parentName, err)
	}

	// Names have one second resolution, and a child must be newer.
	for !time.Now().UTC().Truncate(time.Second).After(parent.Taken) {
		time.Sleep(100 * time.Millisecond)
	}
	log.Info("copying changes", "since", parentName)
	file, err = c.backup(ctx, dir, backupfile.ChainExtension(kind, parent.Taken), earlier)
	if errors.Is(err, c.broken) {
		return full(err.Error())
	}
	return file, "", err
}

func article(kind string) string {
	if kind == backupfile.Incremental {
		return "an incremental one"
	}
	return "a differential one"
}

// readParent reads the start of the copy of the backup on disk if there is one,
// and of the one in the bucket otherwise.
func readParent[P any](ctx context.Context, store *s3store.Store, dir string, b backupfile.Backup, read func(io.Reader) (*P, error)) (*P, error) {
	var source io.ReadCloser
	local := filepath.Join(dir, path.Base(filepath.ToSlash(b.Path)))
	info, err := os.Stat(local)
	switch {
	case err == nil && info.Size() == b.Size:
		source, err = os.Open(local)
	case store != nil:
		source, err = store.Open(ctx, b.Path)
	}
	if err != nil {
		return nil, err
	}
	defer source.Close()
	return read(backupfile.WithContext(ctx, source))
}

// fetchChain returns local paths, the full backup first, for the chain that
// ends in file, after checking every checksum.
func fetchChain(ctx context.Context, log *slog.Logger, cfg config.Config, store *s3store.Store, file string) (files []string, cleanup func(), err error) {
	var cleanups []func()
	cleanup = func() {
		for _, c := range cleanups {
			c()
		}
	}
	defer func() {
		if err != nil {
			cleanup()
		}
	}()

	inBucket := strings.HasPrefix(file, s3store.Scheme)
	wanted := path.Base(filepath.ToSlash(file))
	names := []string{file}
	// A full backup needs nothing else.
	if !strings.HasSuffix(wanted, backupfile.ChainExtension(backupfile.Full, time.Time{})) {
		name, extensions := backupNames(cfg.Database)
		var backups []backupfile.Backup
		if inBucket {
			backups, err = store.List(ctx, name, extensions)
		} else {
			backups, _, err = backupfile.List(filepath.Dir(file), name, extensions)
		}
		if err != nil {
			return nil, cleanup, err
		}
		chain, err := backupfile.Chain(backups, wanted)
		if err != nil {
			return nil, cleanup, err
		}
		names = names[:0]
		for _, b := range chain {
			names = append(names, b.Path)
		}
	}
	for _, n := range names {
		local, done, err := fetch(ctx, store, n, cfg.Storage.Path)
		if err != nil {
			return nil, cleanup, err
		}
		cleanups = append(cleanups, done)
		if _, err := checkSum(ctx, log, local); err != nil {
			return nil, cleanup, err
		}
		files = append(files, local)
	}
	return files, cleanup, nil
}
