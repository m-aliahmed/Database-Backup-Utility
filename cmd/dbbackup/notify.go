package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/notify"
)

// notifier reports the outcome of a backup to Slack. A nil one does nothing.
type notifier struct {
	webhook string
	always  bool
	subject string
	log     *slog.Logger
}

// newNotifier returns nil if Slack is not configured or its webhook cannot be
// read. The second is logged and does not stop the backup.
func newNotifier(cfg config.Config, log *slog.Logger) *notifier {
	slack := cfg.Notifications.Slack
	if slack == nil {
		return nil
	}
	webhook, err := slack.Webhook()
	if err != nil {
		log.Error("Slack will not be notified", "error", err)
		return nil
	}
	host, err := os.Hostname()
	if err != nil {
		host = "unknown host"
	}
	database := cfg.Database.Path
	if database == "" {
		database = cfg.Database.Name
	}
	return &notifier{webhook, slack.On == "always", fmt.Sprintf("%s (%s) on %s", database, cfg.Database.Type, host), log}
}

// backup sends the result. result holds the pairs that are logged. A note about
// something the user should know is sent even after a success.
func (n *notifier) backup(ctx context.Context, failure error, duration time.Duration, note string, result []any) {
	if n == nil || failure == nil && !n.always && note == "" {
		return
	}
	var text string
	if failure != nil {
		message := []rune(failure.Error())
		if len(message) > 1500 {
			message = append(message[:1500], []rune("...")...)
		}
		text = fmt.Sprintf("Backup FAILED: %s\nAfter: %s\nError: %s", n.subject, duration, string(message))
	} else {
		text = fmt.Sprintf("Backup succeeded: %s\nTook: %s", n.subject, duration)
		if note != "" {
			text += "\nNote: " + note
		}
		for i := 0; i+1 < len(result); i += 2 {
			text += fmt.Sprintf("\n%s: %v", result[i], result[i+1])
		}
	}
	if err := notify.Slack(ctx, n.webhook, text); err != nil {
		n.log.Error("Slack was not notified", "error", err)
	}
}
