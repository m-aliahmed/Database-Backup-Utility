// Command dbbackup backs up and restores databases.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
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
  dbbackup verify          --config <file> --file <backup>
  dbbackup list            --config <file>
  dbbackup version
  dbbackup help

Run "dbbackup <command> --help" for the options of a command.
`

type signalError struct{ sig syscall.Signal }

func (e signalError) Error() string { return "stopped by signal: " + e.sig.String() }

func main() {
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

	// list only reads the storage directory, so it logs nothing.
	if command == "list" {
		if err := list(stdout, stderr, cfg); err != nil {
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
		}
	case "backup":
		log.Info("started", "database", source)
		var path string
		path, err = backup(ctx, db, cfg.Storage.Path)
		if err == nil {
			result = []any{"file", path}
			if info, statErr := os.Stat(path); statErr == nil {
				result = append(result, "bytes", info.Size())
			}
			// The path alone on stdout lets scripts capture it.
			fmt.Fprintln(stdout, path)
		}
	case "restore":
		log.Info("started", "file", file, "database", target)
		if _, err = checkSum(ctx, log, file); err == nil {
			err = db.Restore(ctx, file, target, opts)
		}
	case "verify":
		log.Info("started", "file", file)
		var checksum string
		if checksum, err = checkSum(ctx, log, file); err == nil {
			err = db.Verify(ctx, file)
			result = []any{"checksum", checksum}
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

// backup tests the connection first, so that a wrong password or a stopped
// server is reported before any file is created.
func backup(ctx context.Context, db engine, dir string) (string, error) {
	if _, err := db.Test(ctx); err != nil {
		return "", fmt.Errorf("connection test: %w", err)
	}
	return db.Backup(ctx, dir)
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

func list(stdout, stderr io.Writer, cfg config.Config) error {
	name, extensions := backupNames(cfg.Database)
	backups, unfinished, err := backupfile.List(cfg.Storage.Path, name, extensions)
	if err != nil {
		return err
	}
	if len(backups) == 0 {
		fmt.Fprintf(stderr, "no backups of %s in %s\n", name, cfg.Storage.Path)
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
