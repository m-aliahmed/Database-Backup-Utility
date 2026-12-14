// Package tool runs the database client programs.
package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Command is one run of an external program. Arguments go to the program
// directly, never through a shell.
type Command struct {
	Name  string
	Args  []string
	Env   []string // added to the current environment
	Stdin io.Reader
	// Quiet is for programs that write progress to stderr: it is not logged
	// when they succeed.
	Quiet bool
	// Summarize, if set, shortens stderr for an error message.
	Summarize func(string) string
}

// Output runs the command and returns what it wrote to stdout. A non-zero
// exit is an error carrying the program's stderr. Anything written to stderr
// by a successful run is logged as a warning unless Quiet is set.
func (c Command) Output(ctx context.Context, log *slog.Logger) (string, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Stdin = c.Stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// Give the program a chance to clean up before it is killed.
	cmd.Cancel = func() error {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 10 * time.Second

	err := cmd.Run()
	output := stderr.String()
	if err != nil && c.Summarize != nil {
		output = c.Summarize(output)
	}
	message := oneLine(output)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && message != "" {
			return "", fmt.Errorf("%s failed (%w): %s", c.Name, err, message)
		}
		return "", fmt.Errorf("%s failed: %w", c.Name, err)
	}
	if message != "" && !c.Quiet {
		log.Warn("tool wrote to stderr", "tool", c.Name, "message", message)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func oneLine(s string) string {
	var lines []string
	for line := range strings.Lines(s) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	out := strings.Join(lines, "; ")
	// The cause can be at either end of a long output.
	if len(out) > 1000 {
		out = out[:500] + " ... " + out[len(out)-500:]
	}
	return out
}
