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
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/sqlite"
)

const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

var version = "dev"

const usage = `Usage:
  dbbackup backup  --config <file>
  dbbackup restore --config <file> --file <backup> [--target <path>] [--force]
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
	case "backup", "restore":
	default:
		fmt.Fprintf(stderr, "dbbackup: unknown command %q\n\n%s", command, usage)
		return exitUsage
	}

	flags := flag.NewFlagSet("dbbackup "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "path to the YAML config file (required)")

	var file, target string
	var force bool
	if command == "restore" {
		flags.StringVar(&file, "file", "", "backup file to restore (required)")
		flags.StringVar(&target, "target", "", "database to restore into (default: database.path from the config)")
		flags.BoolVar(&force, "force", false, "overwrite the target if it exists")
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
	case command == "restore" && file == "":
		fmt.Fprintln(stderr, "dbbackup restore: --file is required")
		return exitUsage
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(stderr, "dbbackup:", err)
		return exitUsage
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

	if target == "" {
		target = cfg.Database.Path
	}

	start := time.Now()
	var result []any
	if command == "backup" {
		log.Info("started", "database", cfg.Database.Path)
		var path string
		path, err = sqlite.Backup(ctx, cfg.Database.Path, cfg.Storage.Path)
		if err == nil {
			result = []any{"file", path}
			if info, statErr := os.Stat(path); statErr == nil {
				result = append(result, "bytes", info.Size())
			}
			// The path alone on stdout lets scripts capture it.
			fmt.Fprintln(stdout, path)
		}
	} else {
		log.Info("started", "file", file, "database", target)
		err = sqlite.Restore(ctx, file, target, force)
	}
	duration := time.Since(start).Round(time.Millisecond)

	if err != nil {
		code := exitFailed
		var interrupted signalError
		if errors.As(context.Cause(ctx), &interrupted) {
			code = 128 + int(interrupted.sig)
			err = interrupted
		}
		log.Error("finished", "status", "failed", "duration", duration, "error", err)
		return code
	}
	log.Info("finished", append([]any{"status", "success", "duration", duration}, result...)...)
	return exitOK
}
