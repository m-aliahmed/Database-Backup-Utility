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
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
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
  dbbackup backup          --config <file>
  dbbackup restore         --config <file> --file <backup> [--target <db>] [--force] [--no-owner]
                           [--table <name>]...
  dbbackup verify          --config <file> --file <backup>
  dbbackup list            --config <file>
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
	case "test-connection", "backup", "restore", "verify", "list":
	default:
		fmt.Fprintf(stderr, "dbbackup: unknown command %q\n\n%s", command, usage)
		return exitUsage
	}

	flags := flag.NewFlagSet("dbbackup "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "path to the YAML config file (required)")

	var file, target string
	var opts restoreOptions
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

	var store *s3store.Store
	if s3 := cfg.Storage.S3; s3 != nil {
		if store, err = s3store.New(ctx, s3store.Config(*s3)); err != nil {
			fmt.Fprintln(stderr, "dbbackup:", err)
			return exitUsage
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
	if command != "verify" {
		if err := cfg.Database.LoadPassword(); err != nil {
			fmt.Fprintln(stderr, "dbbackup:", err)
			return exitUsage
		}
	}

	logOutput := stderr
	if cfg.Log.File != "" {
		f, err := os.OpenFile(cfg.Log.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintln(stderr, "dbbackup: log file:", err)
			return exitFailed
		}
		defer f.Close()
		logOutput = io.MultiWriter(stderr, f)
	}
	log := slog.New(slog.NewTextHandler(logOutput, nil)).With("operation", command)

	db, defaultTarget := newEngine(cfg.Database, log)
	if opts.noOwner && cfg.Database.Type != "postgres" {
		fmt.Fprintln(stderr, "dbbackup restore: --no-owner is for PostgreSQL only")
		return exitUsage
	}
	if target == "" {
		target = defaultTarget
	} else if cfg.Database.Type != "sqlite" {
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
	switch command {
	case "test-connection":
		log.Info("started", "database", source)
		var server string
		server, err = db.Test(ctx)
		if err == nil {
			result = []any{"server", server}
			if store != nil {
				result = append(result, "storage", store.URL())
				err = store.Check(ctx)
			}
		}
	case "backup":
		log.Info("started", "database", source)
		result, err = backup(ctx, db, cfg.Storage.Path, store, stdout)
	case "restore":
		started := []any{"file", file, "database", target}
		if len(opts.tables) > 0 {
			started = append(started, "tables", strings.Join(opts.tables, ","))
		}
		log.Info("started", started...)
		var local string
		var cleanup func()
		if local, cleanup, err = fetch(ctx, store, file, cfg.Storage.Path); err == nil {
			defer cleanup()
			if _, err = checkSum(ctx, log, local); err == nil {
				err = db.Restore(ctx, local, target, opts)
			}
		}
	case "verify":
		log.Info("started", "file", file)
		var local, checksum string
		var cleanup func()
		if local, cleanup, err = fetch(ctx, store, file, cfg.Storage.Path); err == nil {
			defer cleanup()
			if checksum, err = checkSum(ctx, log, local); err == nil {
				err = db.Verify(ctx, local)
				result = []any{"checksum", checksum}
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
		return code
	}
	log.Info("finished", append([]any{"status", "success", "duration", duration}, result...)...)
	return exitOK
}

// backup tests the database connection and the bucket first, so that a wrong
// password or key is reported before the dump. It returns what to log.
func backup(ctx context.Context, db engine, dir string, store *s3store.Store, stdout io.Writer) ([]any, error) {
	if _, err := db.Test(ctx); err != nil {
		return nil, fmt.Errorf("connection test: %w", err)
	}
	if store != nil {
		if err := store.Check(ctx); err != nil {
			return nil, fmt.Errorf("storage test: %w", err)
		}
	}
	path, err := db.Backup(ctx, dir)
	if err != nil {
		return nil, err
	}
	result := []any{"file", path}
	if info, err := os.Stat(path); err == nil {
		result = append(result, "bytes", info.Size())
	}

	location := path
	if store != nil {
		if location, err = store.Upload(ctx, path); err != nil {
			return nil, fmt.Errorf("%w (the backup is kept at %s)", err, path)
		}
		result = append(result, "uploaded", location)
	}
	// The location alone on stdout lets scripts capture it.
	fmt.Fprintln(stdout, location)
	return result, nil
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
		fmt.Fprintln(w, "TAKEN (UTC)\tSIZE\tCHECKSUM\tFILE")
		for _, b := range backups {
			checksum := "yes"
			if !b.Checksum {
				checksum = "no"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", b.Taken.Format(time.DateTime), size(b.Size), checksum, b.Path)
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
