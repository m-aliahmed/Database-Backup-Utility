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
	Log      *slog.Logger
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
	return "MySQL " + version, nil
}

// Backup writes a SQL dump into dir and returns its path.
func (db DB) Backup(ctx context.Context, dir string) (string, error) {
	if err := db.checkBackupPrivileges(ctx); err != nil {
		return "", err
	}
	dst, err := backupfile.Name(dir, db.Name, ".sql")
	if err != nil {
		return "", err
	}
	err = backupfile.Create(ctx, dst, func(partial string) error {
		err := db.run(ctx, "mysqldump", nil,
			"--single-transaction", "--routines", "--events", "--triggers",
			"--hex-blob", "--no-tablespaces", "--set-gtid-purged=OFF",
			"--default-character-set=utf8mb4", "--result-file="+partial, db.Name)
		if err != nil {
			return err
		}
		return checkComplete(partial)
	})
	if err != nil {
		return "", err
	}
	return dst, nil
}

// Restore loads the dump into the database called target. MySQL cannot roll
// back table changes, so a failure part way leaves the database half restored.
func (db DB) Restore(ctx context.Context, file, target string, force bool) error {
	if err := checkComplete(file); err != nil {
		return fmt.Errorf("backup file: %w", err)
	}

	count, err := db.query(ctx, target, countObjects)
	if err != nil {
		return err
	}
	if count != "0" && !force {
		return fmt.Errorf("database %s is not empty; use --force to replace the objects that are in the backup", target)
	}

	if err := db.checkRestorePrivileges(ctx, file, target); err != nil {
		return err
	}

	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	// --binary-mode also stops the file from running client commands such as
	// "\!", which starts a shell.
	err = db.run(ctx, "mysql", f, "--binary-mode", "--default-character-set=utf8mb4", "--database="+target)
	if err != nil {
		return fmt.Errorf("%w (the database %s may be partly restored)", err, target)
	}
	return nil
}

func checkComplete(file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	tail := make([]byte, min(info.Size(), 200))
	if _, err := f.ReadAt(tail, info.Size()-int64(len(tail))); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if !bytes.Contains(tail, []byte(trailer)) {
		return fmt.Errorf("%s is not a complete mysqldump file", file)
	}
	return nil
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
