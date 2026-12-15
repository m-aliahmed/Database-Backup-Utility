// Command dbbackup backs up and restores databases.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/crypt"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/notify"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/s3store"
)

const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

var version = "dev"

const usage = `Usage:
  dbbackup test-connection --config <file>
  dbbackup backup          --config <file> [--type full|incremental|differential]
  dbbackup restore         --config <file> --file <backup> [--target <db>] [--force] [--no-owner]
                           [--table <name>]...
  dbbackup verify          --config <file> --file <backup>
  dbbackup list            --config <file>
  dbbackup prune           --config <file> [--dry-run]
  dbbackup test-notification --config <file>
  dbbackup version
  dbbackup help

Run "dbbackup <command> --help" for the options of a command.
`

type signalError struct{ sig syscall.Signal }

func (e signalError) Error() string { return "stopped by signal: " + e.sig.String() }

func main() {
	// The S3 library prints some failures with the log package, as well as
	// returning them.
	log.SetOutput(io.Discard)

	ctx, cancel := context.WithCancelCause(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-signals
		// A second signal kills the process the default way.
		signal.Reset(os.Interrupt, syscall.SIGTERM)
		cancel(signalError{sig.(syscall.Signal)})
	}()

	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	command, args := args[0], args[1:]

	switch command {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return exitOK
	case "version", "--version":
		fmt.Fprintln(stdout, "dbbackup", version)
		return exitOK
	case "test-connection", "backup", "restore", "verify", "list", "prune", "test-notification":
	default:
		fmt.Fprintf(stderr, "dbbackup: unknown command %q\n\n%s", command, usage)
		return exitUsage
	}

	flags := flag.NewFlagSet("dbbackup "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "path to the YAML config file (required)")

	var file, target string
	var opts restoreOptions
	var dryRun bool
	kind := backupfile.Full
	if command == "backup" {
		flags.StringVar(&kind, "type", kind, "full, or with database.incremental also incremental or differential")
	}
	if command == "prune" {
		flags.BoolVar(&dryRun, "dry-run", false, "print what would be deleted, and delete nothing")
	}
	needsFile := command == "restore" || command == "verify"
	if needsFile {
		flags.StringVar(&file, "file", "", "backup file (required)")
	}
	if command == "restore" {
		flags.StringVar(&target, "target", "", "SQLite file or database name to restore into (default: the configured database)")
		flags.BoolVar(&opts.force, "force", false, "restore even if the target exists or is not empty")
		flags.BoolVar(&opts.noOwner, "no-owner", false, "PostgreSQL: give objects to the connecting user and skip grants")
		flags.Func("table", "restore only this table or collection (repeatable)", func(name string) error {
			if name == "" {
				return errors.New("empty name")
			}
			opts.tables = append(opts.tables, name)
			return nil
		})
	}

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	switch {
	case flags.NArg() > 0:
		fmt.Fprintf(stderr, "dbbackup %s: unexpected argument %q\n", command, flags.Arg(0))
		return exitUsage
	case *configPath == "":
		fmt.Fprintf(stderr, "dbbackup %s: --config is required\n", command)
		return exitUsage
	case needsFile && file == "":
		fmt.Fprintf(stderr, "dbbackup %s: --file is required\n", command)
		return exitUsage
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(stderr, "dbbackup:", err)
		return exitUsage
	}

	if command == "test-notification" {
		return testNotification(ctx, cfg, stderr)
	}
	// Set up early, so that a scheduled backup that cannot even start is
	// reported.
	var slack *notifier
	if command == "backup" {
		slack = newNotifier(cfg, slog.New(slog.NewTextHandler(stderr, nil)))
	}
	cannotStart := func(code int, err error) int {
		fmt.Fprintln(stderr, "dbbackup:", err)
		slack.backup(ctx, err, 0, "", nil)
		return code
	}

	switch {
	case kind != backupfile.Full && kind != backupfile.Incremental && kind != backupfile.Differential:
		return cannotStart(exitUsage, fmt.Errorf("--type %q must be full, incremental or differential", kind))
	case kind != backupfile.Full && !cfg.Database.Incremental:
		return cannotStart(exitUsage, fmt.Errorf("--type %s needs database.incremental: true, which is for PostgreSQL and MySQL only", kind))
	}

	// A chain archive is not an ordinary backup file. Restoring from PostgreSQL's
	// builds a directory and needs no server.
	chained := backupfile.InChain(file)
	physical := chained && cfg.Database.Type == "postgres"
	if chained && command == "restore" {
		switch {
		case cfg.Database.Type != "postgres" && cfg.Database.Type != "mysql":
			err = errors.New("only PostgreSQL and MySQL have this kind of backup")
		case physical && target == "":
			err = errors.New("--target is required: a new directory for the server's data")
		case physical && (opts.force || opts.noOwner || len(opts.tables) > 0):
			err = errors.New("--force, --no-owner and --table do not apply to this kind of backup")
		case len(opts.tables) > 0:
			err = errors.New("--table does not work with incremental and differential backups; restore a plain full backup")
		}
		if err != nil {
			fmt.Fprintln(stderr, "dbbackup restore:", err)
			return exitUsage
		}
	}

	var store *s3store.Store
	if s3 := cfg.Storage.S3; s3 != nil {
		if store, err = s3store.New(ctx, s3store.Config(*s3)); err != nil {
			return cannotStart(exitUsage, err)
		}
	}
	if store == nil && strings.HasPrefix(file, s3store.Scheme) {
		fmt.Fprintf(stderr, "dbbackup %s: an s3:// file needs storage.s3 in the config\n", command)
		return exitUsage
	}

	// list only reads the storage, so it logs nothing.
	if command == "list" {
		if err := list(ctx, stdout, stderr, cfg, store); err != nil {
			fmt.Fprintln(stderr, "dbbackup list:", err)
			return exitFailed
		}
		return exitOK
	}
	if command != "verify" && command != "prune" && !(physical && command == "restore") {
		if err := cfg.Database.LoadPassword(); err != nil {
			return cannotStart(exitUsage, err)
		}
	}
	var keys *crypt.Keys
	if command != "prune" {
		if keys, err = crypt.Load(cfg.Encryption); err != nil {
			return cannotStart(exitUsage, err)
		}
	}
	if command == "prune" && cfg.Retention == (config.Retention{}) {
		fmt.Fprintln(stderr, "dbbackup prune: the config has no retention rules")
		return exitUsage
	}

	logOutput := stderr
	if cfg.Log.File != "" {
		f, err := os.OpenFile(cfg.Log.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return cannotStart(exitFailed, fmt.Errorf("log file: %w", err))
		}
		defer f.Close()
		logOutput = io.MultiWriter(stderr, f)
	}
	log := slog.New(slog.NewTextHandler(logOutput, nil)).With("operation", command)
	if slack != nil {
		slack.log = log
	}

	db, defaultTarget := newEngine(cfg.Database, log)
	if opts.noOwner && cfg.Database.Type != "postgres" {
		fmt.Fprintln(stderr, "dbbackup restore: --no-owner is for PostgreSQL only")
		return exitUsage
	}
	if target == "" {
		target = defaultTarget
	} else if cfg.Database.Type != "sqlite" && !physical {
		if err := config.CheckName(cfg.Database.Type, target); err != nil {
			fmt.Fprintln(stderr, "dbbackup restore: --target", err)
			return exitUsage
		}
	}
	// What the logs call the configured database.
	source := cfg.Database.Path
	if source == "" {
		source = cfg.Database.Name
	}

	start := time.Now()
	var result []any
	var note string
	switch command {
	case "test-connection":
		log.Info("started", "database", source)
		var server string
		server, err = db.Test(ctx)
		if err == nil {
			result = []any{"server", server}
			if keys != nil {
				result = append(result, "encryption", keys.Description)
			}
			if store != nil {
				result = append(result, "storage", store.URL())
				err = store.Check(ctx)
			}
		}
	case "backup":
		log.Info("started", "database", source, "type", kind)
		result, note, err = backup(ctx, log, cfg, db, keys, store, kind, stdout)
	case "prune":
		log.Info("started", "database", source, "dry_run", dryRun)
		var deleted int
		deleted, err = prune(ctx, log, cfg, store, "", dryRun, stdout)
		result = []any{"deleted", deleted}
	case "restore":
		started := []any{"file", file, "database", target}
		if len(opts.tables) > 0 {
			started = append(started, "tables", strings.Join(opts.tables, ","))
		}
		log.Info("started", started...)
		if chained {
			var files []string
			var cleanup func()
			if files, cleanup, err = fetchChain(ctx, log, cfg, store, file); err == nil {
				defer cleanup()
				var done func()
				if files, done, err = decrypted(ctx, log, keys, files, false); err == nil {
					defer done()
					if physical {
						if err = db.(postgresEngine).RestoreChain(ctx, files, target); err == nil {
							result = []any{"backups", len(files), "next", "stop PostgreSQL and start it on this directory, then take a full backup"}
						}
					} else if err = db.(mysqlEngine).RestoreChain(ctx, files, target, opts.force); err == nil {
						result = []any{"backups", len(files)}
					}
				}
			}
			break
		}
		var local string
		var cleanup func()
		if local, cleanup, err = fetch(ctx, store, file, cfg.Storage.Path); err == nil {
			defer cleanup()
			if _, err = checkSum(ctx, log, local); err == nil {
				var plain []string
				var done func()
				if plain, done, err = decrypted(ctx, log, keys, []string{local}, false); err == nil {
					defer done()
					err = db.Restore(ctx, plain[0], target, opts)
				}
			}
		}
	case "verify":
		log.Info("started", "file", file)
		if chained {
			var files []string
			var cleanup func()
			if files, cleanup, err = fetchChain(ctx, log, cfg, store, file); err == nil {
				defer cleanup()
				result = []any{"backups", len(files), "content", "checked"}
				var plain []string
				var done func()
				if plain, done, err = decrypted(ctx, log, keys, files, true); err == nil {
					defer done()
					if plain == nil {
						result[3] = "not checked, the backup is encrypted"
					}
					for _, f := range plain {
						if err = backupfile.ReadArchive(ctx, f, ""); err != nil {
							break
						}
					}
				}
			}
			break
		}
		var local, checksum string
		var cleanup func()
		if local, cleanup, err = fetch(ctx, store, file, cfg.Storage.Path); err == nil {
			defer cleanup()
			if checksum, err = checkSum(ctx, log, local); err == nil {
				result = []any{"checksum", checksum, "content", "checked"}
				var plain []string
				var done func()
				if plain, done, err = decrypted(ctx, log, keys, []string{local}, true); err == nil {
					defer done()
					if plain == nil {
						result[3] = "not checked, the backup is encrypted"
					} else {
						err = db.Verify(ctx, plain[0])
					}
				}
			}
		}
	}
	duration := time.Since(start).Round(time.Millisecond)

	if err != nil {
		code := exitFailed
		var interrupted signalError
		if errors.As(context.Cause(ctx), &interrupted) {
			code = 128 + int(interrupted.sig)
			// Keeps warnings such as "may be partly restored".
			err = fmt.Errorf("%w: %w", interrupted, err)
		}
		log.Error("finished", "status", "failed", "duration", duration, "error", err)
		slack.backup(ctx, err, duration, "", nil)
		return code
	}
	log.Info("finished", append([]any{"status", "success", "duration", duration}, result...)...)
	// A backup that worked stays a success if Slack cannot be reached.
	slack.backup(ctx, nil, duration, note, result)
	return exitOK
}

func testNotification(ctx context.Context, cfg config.Config, stderr io.Writer) int {
	if cfg.Notifications.Slack == nil {
		fmt.Fprintln(stderr, "dbbackup test-notification: the config has no notifications.slack")
		return exitUsage
	}
	webhook, err := cfg.Notifications.Slack.Webhook()
	if err == nil {
		host, _ := os.Hostname()
		err = notify.Slack(ctx, webhook, "Test message from dbbackup on "+host)
	}
	if err != nil {
		fmt.Fprintln(stderr, "dbbackup test-notification:", err)
		return exitFailed
	}
	fmt.Fprintln(stderr, "test message sent")
	return exitOK
}

// backup tests the database connection and the bucket first, so that a wrong
// password or key is reported before the dump. It returns what to log.
func backup(ctx context.Context, log *slog.Logger, cfg config.Config, db engine, keys *crypt.Keys, store *s3store.Store, kind string, stdout io.Writer) (result []any, note string, err error) {
	if _, err := db.Test(ctx); err != nil {
		return nil, "", fmt.Errorf("connection test: %w", err)
	}
	if store != nil {
		if err := store.Check(ctx); err != nil {
			return nil, "", fmt.Errorf("storage test: %w", err)
		}
	}
	var path string
	switch {
	case cfg.Database.Incremental && cfg.Database.Type == "mysql":
		path, note, err = chainBackup(ctx, log, cfg, mysqlChainer(db.(mysqlEngine).DB, keys), store, kind)
	case cfg.Database.Incremental:
		path, note, err = chainBackup(ctx, log, cfg, postgresChainer(db.(postgresEngine).DB, keys), store, kind)
	default:
		path, err = db.Backup(ctx, cfg.Storage.Path)
	}
	if err != nil {
		return nil, note, err
	}
	if err := encrypt(ctx, log, keys, path); err != nil {
		return nil, note, err
	}
	result = []any{"file", path}
	if info, err := os.Stat(path); err == nil {
		result = append(result, "bytes", info.Size())
	}

	location := path
	if store != nil {
		if location, err = store.Upload(ctx, path); err != nil {
			return nil, note, fmt.Errorf("%w (the backup is kept at %s)", err, path)
		}
		result = append(result, "uploaded", location)
	}
	// The location alone on stdout lets scripts capture it.
	fmt.Fprintln(stdout, location)

	// Old backups go only after the new one is safely stored.
	if cfg.Retention != (config.Retention{}) {
		deleted, err := prune(ctx, log, cfg, store, filepath.Base(path), false, stdout)
		if err != nil {
			return nil, note, fmt.Errorf("the new backup is saved at %s, but deleting old backups failed: %w", location, err)
		}
		result = append(result, "deleted", deleted)
	}
	return result, note, nil
}

// fetch returns a local path for file, downloading it into dir if it is in S3.
func fetch(ctx context.Context, store *s3store.Store, file, dir string) (string, func(), error) {
	if !strings.HasPrefix(file, s3store.Scheme) {
		return file, func() {}, nil
	}
	return store.Download(ctx, file, dir)
}

// checkSum stops a damaged file from being used. Backups made before checksums
// were added have none, and are only warned about.
func checkSum(ctx context.Context, log *slog.Logger, file string) (string, error) {
	err := backupfile.CheckSum(ctx, file)
	if errors.Is(err, backupfile.ErrNoChecksum) {
		log.Warn("no checksum file, so changes to the backup cannot be detected", "file", file)
		return "missing", nil
	}
	return "ok", err
}

func list(ctx context.Context, stdout, stderr io.Writer, cfg config.Config, store *s3store.Store) error {
	name, extensions := backupNames(cfg.Database)
	// Unfinished files are local even when the backups are in a bucket.
	backups, unfinished, err := backupfile.List(cfg.Storage.Path, name, extensions)
	if err != nil {
		return err
	}
	location := cfg.Storage.Path
	if store != nil {
		location = store.URL()
		if backups, err = store.List(ctx, name, extensions); err != nil {
			return err
		}
	}
	if len(backups) == 0 {
		fmt.Fprintf(stderr, "no backups of %s in %s\n", name, location)
	} else {
		w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "TAKEN (UTC)\tSIZE\tTYPE\tSINCE\tCHECKSUM\tFILE")
		for _, b := range backups {
			checksum := "yes"
			if !b.Checksum {
				checksum = "no"
			}
			since := "-"
			if !b.Parent.IsZero() {
				since = b.Parent.Format(time.DateTime)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", b.Taken.Format(time.DateTime), size(b.Size), b.Type, since, checksum, b.Path)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	if unfinished > 0 {
		fmt.Fprintf(stderr, "%d unfinished .partial file(s) in %s, from a running or interrupted backup\n", unfinished, cfg.Storage.Path)
	}
	return nil
}

func size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, prefix := float64(n)/unit, 0
	for value >= unit && prefix < 3 {
		value /= unit
		prefix++
	}
	return fmt.Sprintf("%.1f %ciB", value, "KMGT"[prefix])
}
