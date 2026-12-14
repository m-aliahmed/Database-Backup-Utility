// Package postgres backs up and restores PostgreSQL databases with pg_dump and
// pg_restore.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/tool"
)

// DB is one PostgreSQL database. Empty fields are left to the client's
// defaults, including ~/.pgpass for the password.
type DB struct {
	Host     string
	Port     int
	User     string
	Name     string
	Password string
	// Incremental turns on the checks for incremental backups.
	Incremental bool
	Log         *slog.Logger
}

// Objects in a schema that PostgreSQL or an extension created do not count.
const countObjects = `
WITH schemas AS (
  SELECT oid, nspname FROM pg_namespace
  WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'
), objects AS (
  SELECT c.oid FROM pg_class c JOIN schemas s ON s.oid = c.relnamespace
  UNION ALL SELECT p.oid FROM pg_proc p JOIN schemas s ON s.oid = p.pronamespace
  UNION ALL SELECT t.oid FROM pg_type t JOIN schemas s ON s.oid = t.typnamespace WHERE t.typtype IN ('d', 'e', 'r')
  UNION ALL SELECT oid FROM schemas WHERE nspname <> 'public'
)
SELECT count(*) FROM objects o
WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = o.oid AND d.deptype = 'e')`

// Test connects to the database, checks that the installed tools can be used
// with the server, and returns the server version.
func (db DB) Test(ctx context.Context) (string, error) {
	version, err := db.checkVersions(ctx, db.Name)
	if err != nil {
		return "", err
	}
	if db.Incremental {
		if err := db.checkChains(ctx); err != nil {
			return "", err
		}
	}
	return "PostgreSQL " + version, nil
}

var toolVersion = regexp.MustCompile(`\(PostgreSQL\) (\d+)`)

// checkVersions refuses a server older than 17 with tools from 17 or later:
// pg_restore then sends a setting the server rejects, so a backup could not be
// restored into the server it came from.
func (db DB) checkVersions(ctx context.Context, name string) (string, error) {
	out, err := db.query(ctx, name, "SELECT current_setting('server_version_num'), current_setting('server_version')")
	if err != nil {
		return "", err
	}
	number, version, _ := strings.Cut(out, "|")
	server, err := strconv.Atoi(number)
	if err != nil {
		return "", fmt.Errorf("unexpected server version %q", out)
	}

	client, err := db.clientVersion(ctx, "pg_restore")
	if err != nil {
		return "", err
	}
	if server < 170000 && client >= 17 {
		return "", fmt.Errorf("pg_restore %d cannot restore into PostgreSQL %s: put the client tools of the server's version first in PATH", client, version)
	}
	return version, nil
}

// clientVersion returns the major version of an installed client program.
func (db DB) clientVersion(ctx context.Context, program string) (int, error) {
	out, err := tool.Command{Name: program, Args: []string{"--version"}}.Output(ctx, db.Log)
	if err != nil {
		return 0, err
	}
	m := toolVersion.FindStringSubmatch(out)
	if m == nil {
		return 0, fmt.Errorf("unexpected %s version %q", program, out)
	}
	return strconv.Atoi(m[1])
}

// Backup writes a custom-format dump into dir and returns its path.
func (db DB) Backup(ctx context.Context, dir string) (string, error) {
	dst, err := backupfile.Name(dir, db.Name, ".dump")
	if err != nil {
		return "", err
	}
	err = backupfile.CreateBackup(ctx, dst, func(partial string) error {
		_, err := db.command("pg_dump", db.Name, "--no-password", "--format=custom", "--file="+partial).Output(ctx, db.Log)
		if err != nil {
			return err
		}
		return db.Verify(ctx, partial)
	})
	if err != nil {
		return "", err
	}
	return dst, nil
}

// RestoreOptions controls Restore.
type RestoreOptions struct {
	// Force allows restoring into a database that is not empty.
	Force bool
	// NoOwner gives all objects to the connecting user and skips grants.
	NoOwner bool
	// Tables, if set, restores only these.
	Tables []string
}

// Restore loads the dump into the database called target in one transaction,
// so a failure leaves the database as it was.
func (db DB) Restore(ctx context.Context, file, target string, opts RestoreOptions) error {
	if err := db.Verify(ctx, file); err != nil {
		return fmt.Errorf("backup file: %w", err)
	}

	if _, err := db.checkVersions(ctx, target); err != nil {
		return err
	}
	if len(opts.Tables) > 0 {
		return db.restoreTables(ctx, file, target, opts)
	}
	count, err := db.query(ctx, target, countObjects)
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(count)
	if err != nil {
		return fmt.Errorf("counting objects in %s: %w", target, err)
	}
	if n > 0 && !opts.Force {
		return fmt.Errorf("database %s is not empty; use --force to replace the objects that are in the backup", target)
	}

	args := []string{"--no-password", "--single-transaction", "--exit-on-error", "--dbname=" + target}
	if n > 0 {
		args = append(args, "--clean", "--if-exists")
	}
	if opts.NoOwner {
		args = append(args, "--no-owner", "--no-privileges")
	}
	_, err = db.command("pg_restore", target, append(args, file)...).Output(ctx, db.Log)
	return err
}

// Verify reads the whole dump, which fails if it is truncated or damaged.
func (db DB) Verify(ctx context.Context, file string) error {
	if _, err := os.Stat(file); err != nil {
		return err
	}
	_, err := tool.Command{Name: "pg_restore", Args: []string{"--file=" + os.DevNull, file}}.Output(ctx, db.Log)
	return err
}

func (db DB) query(ctx context.Context, name, sql string) (string, error) {
	out, err := db.command("psql", name,
		"--no-password", "--no-psqlrc", "--tuples-only", "--no-align",
		"--set=ON_ERROR_STOP=1", "--command="+sql,
	).Output(ctx, db.Log)
	if err == nil && out == "" {
		err = errors.New("psql returned no result")
	}
	return out, err
}

// command passes the connection settings in the environment, so the password
// does not appear in the process list.
func (db DB) command(program, name string, args ...string) tool.Command {
	env := []string{"PGDATABASE=" + name, "PGCONNECT_TIMEOUT=10"}
	if db.Host != "" {
		env = append(env, "PGHOST="+db.Host)
	}
	if db.Port != 0 {
		env = append(env, "PGPORT="+strconv.Itoa(db.Port))
	}
	if db.User != "" {
		env = append(env, "PGUSER="+db.User)
	}
	if db.Password != "" {
		env = append(env, "PGPASSWORD="+db.Password)
	}
	return tool.Command{Name: program, Args: args, Env: env}
}
