// Package mysql backs up and restores MySQL databases with mysqldump and mysql.
package mysql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/tool"
)

// DB is one MySQL database. Empty fields are left to the client's defaults,
// including ~/.my.cnf for the password.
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

const countObjects = `SELECT
  (SELECT count(*) FROM information_schema.tables WHERE table_schema = DATABASE()) +
  (SELECT count(*) FROM information_schema.routines WHERE routine_schema = DATABASE()) +
  (SELECT count(*) FROM information_schema.events WHERE event_schema = DATABASE())`

// mysqldump writes this as its last line, so a file without it is incomplete.
const trailer = "-- Dump completed"

// Test connects to the database and returns the server version.
func (db DB) Test(ctx context.Context) (string, error) {
	version, err := db.query(ctx, db.Name, "SELECT VERSION()")
	if err != nil {
		return "", err
	}
	if db.Incremental {
		if err := db.checkChains(ctx); err != nil {
			return "", err
		}
	}
	return "MySQL " + version, nil
}

// Backup writes a SQL dump into dir and returns its path.
func (db DB) Backup(ctx context.Context, dir string) (string, error) {
	if err := db.checkBackupPrivileges(ctx); err != nil {
		return "", err
	}
	dst, err := backupfile.Name(dir, db.Name, ".sql"+backupfile.CompressedSuffix)
	if err != nil {
		return "", err
	}
	err = backupfile.CreateBackup(ctx, dst, func(partial string) error {
		if err := db.dump(ctx, partial); err != nil {
			return err
		}
		return checkComplete(ctx, partial)
	})
	if err != nil {
		return "", err
	}
	return dst, nil
}

// dump compresses the output of mysqldump into the file at path as it arrives.
func (db DB) dump(ctx context.Context, path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	z, err := backupfile.Compress(f)
	if err != nil {
		return errors.Join(err, f.Close())
	}
	err = db.dumpTo(ctx, z)
	// Closing writes the end of the stream, so its error matters too.
	if closeErr := z.Close(); err == nil {
		err = closeErr
	}
	return errors.Join(err, f.Close())
}

// dumpTo runs mysqldump, with the extra arguments, and writes its output to w.
func (db DB) dumpTo(ctx context.Context, w io.Writer, extra ...string) error {
	return db.with(func(args []string) error {
		args = append(args, extra...)
		args = append(args,
			"--single-transaction", "--routines", "--events", "--triggers",
			"--hex-blob", "--no-tablespaces", "--set-gtid-purged=OFF",
			"--default-character-set=utf8mb4", db.Name)
		_, err := tool.Command{Name: "mysqldump", Args: args, Stdout: w}.Output(ctx, db.Log)
		return err
	})
}

// Verify reads the whole dump, which fails if it is truncated or damaged.
func (db DB) Verify(ctx context.Context, file string) error {
	return checkComplete(ctx, file)
}

// Restore loads the dump, or only the named tables of it, into the database
// called target. MySQL cannot roll back table changes, so a failure part way
// leaves the database half restored.
func (db DB) Restore(ctx context.Context, file, target string, tables []string, force bool) error {
	if err := checkComplete(ctx, file); err != nil {
		return fmt.Errorf("backup file: %w", err)
	}

	if len(tables) > 0 {
		return db.restoreTables(ctx, file, target, tables, force)
	}
	return db.restoreDump(ctx, func() (io.ReadCloser, error) { return backupfile.Open(file) }, target, force)
}

// restoreDump loads the dump that open returns, which has been checked
// already, into an empty target, or any target with force.
func (db DB) restoreDump(ctx context.Context, open func() (io.ReadCloser, error), target string, force bool) error {
	count, err := db.query(ctx, target, countObjects)
	if err != nil {
		return err
	}
	if count != "0" && !force {
		return fmt.Errorf("database %s is not empty; use --force to replace the objects that are in the backup", target)
	}

	f, err := open()
	if err != nil {
		return err
	}
	err = db.checkRestorePrivileges(ctx, backupfile.WithContext(ctx, f), target)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}

	f, err = open()
	if err != nil {
		return err
	}
	defer f.Close()
	return db.load(ctx, f, target)
}

// load runs the SQL from dump in the target database.
func (db DB) load(ctx context.Context, dump io.Reader, target string) error {
	// --binary-mode also stops the file from running client commands such as
	// "\!", which starts a shell.
	err := db.run(ctx, "mysql", dump, "--binary-mode", "--default-character-set=utf8mb4", "--database="+target)
	if err != nil {
		return fmt.Errorf("%w (the database %s may be partly restored)", err, target)
	}
	return nil
}

// checkComplete reads the whole dump and looks for the closing line.
func checkComplete(ctx context.Context, file string) error {
	f, err := backupfile.Open(file)
	if err != nil {
		return fmt.Errorf("%s is not a complete mysqldump file: %w", file, err)
	}
	defer f.Close()
	return checkEnd(ctx, file, f)
}

func checkEnd(ctx context.Context, name string, r io.Reader) error {
	var end tail
	if _, err := io.Copy(&end, backupfile.WithContext(ctx, r)); err != nil {
		return fmt.Errorf("%s is not a complete mysqldump file: %w", name, err)
	}
	if !bytes.Contains(end, []byte(trailer)) {
		return fmt.Errorf("%s is not a complete mysqldump file: the closing line is missing", name)
	}
	return nil
}

// tail keeps the last bytes written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	const size = 200
	*t = append(*t, p[max(0, len(p)-size):]...)
	*t = (*t)[max(0, len(*t)-size):]
	return len(p), nil
}

func (db DB) query(ctx context.Context, name, sql string) (string, error) {
	var out string
	err := db.with(func(args []string) (err error) {
		args = append(args, "--batch", "--raw", "--skip-column-names", "--connect-timeout=10", "--database="+name, "--execute="+sql)
		out, err = tool.Command{Name: "mysql", Args: args}.Output(ctx, db.Log)
		return err
	})
	return out, err
}

func (db DB) run(ctx context.Context, program string, stdin io.Reader, args ...string) error {
	return db.with(func(connection []string) error {
		_, err := tool.Command{Name: program, Args: append(connection, args...), Stdin: stdin}.Output(ctx, db.Log)
		return err
	})
}

// with calls fn with the connection arguments. A configured password goes in a
// temporary option file, readable only by this user, because arguments are
// visible to everyone in the process list.
func (db DB) with(fn func(args []string) error) error {
	var args []string
	if db.Password != "" {
		f, err := os.CreateTemp("", "dbbackup-*.cnf")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(db.Password)
		_, err = fmt.Fprintf(f, "[client]\npassword=\"%s\"\n", escaped)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		// Must be the first argument. Unlike --defaults-extra-file, it stops a
		// password in ~/.my.cnf from overriding the configured one.
		args = append(args, "--defaults-file="+f.Name())
	}
	if db.Host != "" {
		args = append(args, "--host="+db.Host)
	}
	if db.Port != 0 {
		// Without --protocol, "localhost" uses the socket and ignores the port.
		args = append(args, "--port="+strconv.Itoa(db.Port), "--protocol=TCP")
	}
	if db.User != "" {
		args = append(args, "--user="+db.User)
	}
	return fn(args)
}
