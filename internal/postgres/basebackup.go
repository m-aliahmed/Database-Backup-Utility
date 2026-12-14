package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/tool"
)

// Incremental backups are physical: pg_basebackup copies the files of the whole
// server, and pg_combinebackup puts a full backup and the changes since back
// together into a data directory.

const (
	manifest = "backup_manifest"
	// serverStart is added to every backup: when the server it was taken from
	// was started.
	serverStart = "dbbackup_server_start"
)

// Parent is what an earlier backup says about itself.
type Parent struct {
	Manifest    []byte
	ServerStart string
}

// ReadParent reads from an archive made by BaseBackup what is needed to build
// on it. It reads only the start of the archive.
func ReadParent(r io.Reader) (*Parent, error) {
	files, err := backupfile.ReadFirst(r, manifest, serverStart)
	if err != nil {
		return nil, err
	}
	return &Parent{Manifest: files[0], ServerStart: string(files[1])}, nil
}

// ErrChainBroken means the server can no longer say what has changed since the
// parent backup, so a full backup is needed.
var ErrChainBroken = errors.New("the server cannot make a backup of the changes since the earlier one")

// What pg_basebackup says in that case.
var chainBroken = []string{
	"WAL summaries are required",
	"system identifier in backup manifest is",
	"found in manifest, but not in this server's history",
	"manifest requires WAL from",
}

// combine returns the path of pg_combinebackup for a server of the major
// version. Debian and Red Hat packages leave it out of PATH.
func combine(major int) (string, error) {
	const name = "pg_combinebackup"
	for _, path := range []string{
		name,
		fmt.Sprintf("/usr/lib/postgresql/%d/bin/%s", major, name),
		fmt.Sprintf("/usr/pgsql-%d/bin/%s", major, name),
	} {
		if found, err := exec.LookPath(path); err == nil {
			return found, nil
		}
	}
	return "", fmt.Errorf("%s of PostgreSQL %d was not found", name, major)
}

// checkChains reports what the server still lacks for incremental backups.
func (db DB) checkChains(ctx context.Context) error {
	out, err := db.query(ctx, db.Name, `SELECT current_setting('server_version_num')::int / 10000,
		coalesce(current_setting('summarize_wal', true), 'off'),
		(SELECT rolreplication OR rolsuper FROM pg_roles WHERE rolname = current_user),
		(SELECT count(*) FROM pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global'))`)
	if err != nil {
		return err
	}
	fields := strings.Split(out, "|")
	if len(fields) != 4 {
		return fmt.Errorf("unexpected answer %q", out)
	}
	server, err := strconv.Atoi(fields[0])
	if err != nil {
		return err
	}
	program, err := combine(server)
	if err != nil {
		return fmt.Errorf("incremental backups need it: %w", err)
	}
	client, err := db.clientVersion(ctx, program)
	if err != nil {
		return err
	}
	base, err := db.clientVersion(ctx, "pg_basebackup")
	if err != nil {
		return err
	}
	switch {
	case server < 17:
		return fmt.Errorf("incremental backups need PostgreSQL 17 or later, not %d", server)
	case client != server || base != server:
		return fmt.Errorf("incremental backups need client tools of the server's version: pg_basebackup is %d, pg_combinebackup %d, the server %d", base, client, server)
	case fields[1] != "on":
		return errors.New("incremental backups need summarize_wal = on on the server")
	case fields[2] != "t":
		return errors.New("incremental backups need a user with the REPLICATION attribute")
	case fields[3] != "0":
		return errors.New("incremental backups of a server with tablespaces are not supported")
	}
	return nil
}

// BaseBackup copies the server into an archive in dir and returns its path.
// With parent, only the changes since that backup are copied. extension ends the
// file's name.
func (db DB) BaseBackup(ctx context.Context, dir, extension string, parent *Parent) (string, error) {
	started, err := db.query(ctx, db.Name, "SELECT extract(epoch FROM pg_postmaster_start_time())")
	if err != nil {
		return "", err
	}
	// PostgreSQL accepts the manifest of a history that the server has since
	// left, as after a restore, and the result is corrupt. Such a server has
	// been started since the parent was taken.
	if parent != nil && parent.ServerStart != started {
		return "", fmt.Errorf("%w: it has been restarted or restored since then", ErrChainBroken)
	}

	dst, err := backupfile.Name(dir, db.Name, extension)
	if err != nil {
		return "", err
	}
	// pg_basebackup writes a directory, which is then packed into one file.
	work, err := os.MkdirTemp(dir, filepath.Base(dst)+".*.partial")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	data := filepath.Join(work, "data")

	args := []string{"--no-password", "--pgdata=" + data, "--format=plain", "--wal-method=stream", "--checkpoint=fast"}
	if parent != nil {
		file := filepath.Join(work, manifest)
		if err := os.WriteFile(file, parent.Manifest, 0o600); err != nil {
			return "", err
		}
		args = append(args, "--incremental="+file)
	}
	if _, err := db.command("pg_basebackup", db.Name, args...).Output(ctx, db.Log); err != nil {
		for _, message := range chainBroken {
			if parent != nil && strings.Contains(err.Error(), message) {
				return "", fmt.Errorf("%w: %w", ErrChainBroken, err)
			}
		}
		return "", err
	}

	if err := os.WriteFile(filepath.Join(data, serverStart), []byte(started), 0o600); err != nil {
		return "", err
	}
	err = backupfile.CreateBackup(ctx, dst, func(partial string) error {
		if err := backupfile.WriteArchive(ctx, partial, data, manifest, serverStart); err != nil {
			return err
		}
		return backupfile.ReadArchive(ctx, partial, "")
	})
	if err != nil {
		return "", err
	}
	return dst, nil
}

// RestoreChain builds a data directory in target from the archives of a chain,
// the full backup first. target must not exist or be an empty directory.
func (db DB) RestoreChain(ctx context.Context, files []string, target string) error {
	entries, err := os.ReadDir(target)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("target: %w", err)
	case len(entries) > 0:
		return fmt.Errorf("target %s is not empty; restore into a new directory", target)
	}
	target = filepath.Clean(target)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	// Beside the target, so that the result can be renamed into place.
	work, err := os.MkdirTemp(filepath.Dir(target), filepath.Base(target)+".*.partial")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	var parts []string
	for i, file := range files {
		part := filepath.Join(work, strconv.Itoa(i))
		if err := os.Mkdir(part, 0o700); err != nil {
			return err
		}
		if err := backupfile.ReadArchive(ctx, file, part); err != nil {
			return fmt.Errorf("unpacking %s: %w", filepath.Base(file), err)
		}
		parts = append(parts, part)
	}

	result := parts[0]
	if len(parts) > 1 {
		version, err := os.ReadFile(filepath.Join(parts[0], "PG_VERSION"))
		if err != nil {
			return err
		}
		major, err := strconv.Atoi(strings.TrimSpace(string(version)))
		if err != nil {
			return fmt.Errorf("unexpected PG_VERSION %q", version)
		}
		program, err := combine(major)
		if err != nil {
			return err
		}
		result = filepath.Join(work, "combined")
		started := time.Now()
		if _, err := (tool.Command{Name: program, Args: append(parts, "--output="+result)}).Output(ctx, db.Log); err != nil {
			return err
		}
		db.Log.Info("combined", "backups", len(parts), "duration", time.Since(started).Round(time.Millisecond))
	}
	if err := os.Remove(filepath.Join(result, serverStart)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// PostgreSQL refuses a directory that others can read.
	if err := os.Chmod(result, 0o700); err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(result, target)
}
