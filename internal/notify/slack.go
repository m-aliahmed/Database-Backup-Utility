// Package notify sends messages about backups.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const timeout = 10 * time.Second

// Slack posts text to an incoming webhook. It also sends after ctx has been
// cancelled, so that an interrupted backup is still reported. Errors do not
// contain the webhook address, which is a secret.
func Slack(ctx context.Context, webhook, text string) error {
	address, err := url.Parse(webhook)
	if err != nil || address.Scheme != "https" && address.Scheme != "http" || address.Host == "" {
		return errors.New("the Slack webhook is not an http or https address")
	}
	// Slack reads these three as markup.
	text = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)
	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return errors.New("the Slack webhook is not a usable address")
	}
	request.Header.Set("Content-Type", "application/json")

	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		var withAddress *url.Error
		if errors.As(err, &withAddress) {
			err = withAddress.Err
		}
		return fmt.Errorf("sending to Slack: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		reply, _ := io.ReadAll(io.LimitReader(response.Body, 200))
		return fmt.Errorf("sending to Slack: %s %s", response.Status, strings.TrimSpace(string(reply)))
	}
	return nil
}
