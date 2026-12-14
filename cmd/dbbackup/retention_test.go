package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func appendConfig(t *testing.T, p project, text string) {
	t.Helper()
	content, err := os.ReadFile(p.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.config, append(content, text...), 0o600); err != nil {
		t.Fatal(err)
	}
}

// oldBackups copies a backup under the names that older ones would have, and
// returns the new paths.
func oldBackups(t *testing.T, backup string, years ...string) []string {
	t.Helper()
	var made []string
	for _, year := range years {
		name := filepath.Join(filepath.Dir(backup), "shop_"+year+"0101T000000Z.db.zst")
		for _, suffix := range []string{"", ".sha256"} {
			data, err := os.ReadFile(backup + suffix)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(name+suffix, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		made = append(made, name)
	}
	return made
}

func names(paths []string) []string {
	out := []string{}
	for _, p := range paths {
		out = append(out, filepath.Base(p))
	}
	slices.Sort(out)
	return out
}

func withSums(backups ...string) []string {
	var files []string
	for _, b := range backups {
		files = append(files, b, b+".sha256")
	}
	return names(files)
}

func TestRetention(t *testing.T) {
	p, _ := sqliteProject(t)
	first := p.succeed("backup")
	dir := filepath.Dir(first)
	old := oldBackups(t, first, "2001", "2002", "2003")
	// Not backups of this database, whatever their age.
	for _, name := range []string{"shop_old_20000101T000000Z.db.zst", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	others := []string{"notes.txt", "shop_old_20000101T000000Z.db.zst"}

	if code, _, stderr := p.run("prune"); code != exitUsage || !strings.Contains(stderr, "no retention rules") {
		t.Errorf("prune without rules: %d %s", code, stderr)
	}
	appendConfig(t, p, "retention:\n  local: {keep_last: 2}\n")

	before := names(p.backups())
	out := p.succeed("prune", "--dry-run")
	if !strings.Contains(out, old[0]) || !strings.Contains(out, old[1]) || strings.Contains(out, old[2]) {
		t.Errorf("dry run printed:\n%s", out)
	}
	if got := names(p.backups()); !slices.Equal(got, before) {
		t.Errorf("a dry run changed the files: %v", got)
	}

	p.succeed("prune")
	want := append(withSums(first, old[2]), others...)
	slices.Sort(want)
	if got := names(p.backups()); !slices.Equal(got, want) {
		t.Errorf("after prune: %v, want %v", got, want)
	}

	// A backup prunes too, but only if it succeeds.
	config, _ := os.ReadFile(p.config)
	broken := strings.Replace(string(config), "path: shop.db", "path: missing.db", 1)
	os.WriteFile(p.config, []byte(strings.Replace(broken, "keep_last: 2", "keep_last: 1", 1)), 0o600)
	if code, _, _ := p.run("backup"); code != exitFailed {
		t.Errorf("backup of a missing database: exit %d", code)
	}
	os.WriteFile(p.config, config, 0o600)
	if got := names(p.backups()); len(got) != len(want) {
		t.Errorf("a failed backup pruned: %v", got)
	}

	// Names have one second resolution.
	waitForNextName(t, first)
	second := p.succeed("backup")
	want = append(withSums(first, second), others...)
	slices.Sort(want)
	if got := names(p.backups()); !slices.Equal(got, want) {
		t.Errorf("after a backup: %v, want %v", got, want)
	}
}

// slackServer records the messages posted to it.
type slackServer struct {
	sync.Mutex
	messages []string
}

func (s *slackServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var message struct{ Text string }
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &message)
	s.Lock()
	defer s.Unlock()
	s.messages = append(s.messages, message.Text)
}

func (s *slackServer) take() []string {
	s.Lock()
	defer s.Unlock()
	messages := s.messages
	s.messages = nil
	return messages
}

func TestSlackNotifications(t *testing.T) {
	slack := &slackServer{}
	server := httptest.NewServer(slack)
	defer server.Close()
	t.Setenv("DBBACKUP_TEST_WEBHOOK", server.URL+"/SECRET")

	p, _ := sqliteProject(t)
	appendConfig(t, p, "notifications:\n  slack: {webhook_env: DBBACKUP_TEST_WEBHOOK}\n")
	config, _ := os.ReadFile(p.config)

	first := p.succeed("backup")
	p.succeed("list")
	if got := slack.take(); len(got) != 0 {
		t.Errorf("messages after success: %q", got)
	}

	// A backup that fails, and one that cannot even start.
	for _, broken := range []string{
		strings.Replace(string(config), "path: shop.db", "path: missing.db", 1),
		string(config) + "log: {file: no/such/dir/log}\n",
	} {
		os.WriteFile(p.config, []byte(broken), 0o600)
		if code, _, _ := p.run("backup"); code != exitFailed {
			t.Errorf("exit %d, want 1", code)
		}
		if got := slack.take(); len(got) != 1 || !strings.Contains(got[0], "FAILED") || !strings.Contains(got[0], "(sqlite) on ") {
			t.Errorf("messages after a failure: %q", got)
		}
	}

	os.WriteFile(p.config, []byte(strings.Replace(string(config), "WEBHOOK}", "WEBHOOK, on: always}", 1)), 0o600)
	waitForNextName(t, first)
	second := p.succeed("backup")
	if got := slack.take(); len(got) != 1 || !strings.Contains(got[0], "succeeded") || !strings.Contains(got[0], second) {
		t.Errorf("messages after success with on: always: %q", got)
	}
	p.succeed("test-notification")
	if got := slack.take(); len(got) != 1 || !strings.Contains(got[0], "Test message") {
		t.Errorf("test message: %q", got)
	}

	// Slack being down does not fail a good backup, and the log does not show
	// the address.
	server.Close()
	waitForNextName(t, second)
	code, _, stderr := p.run("backup")
	if code != exitOK || !strings.Contains(stderr, "Slack was not notified") || strings.Contains(stderr, "SECRET") {
		t.Errorf("with Slack down: exit %d\n%s", code, stderr)
	}
	p.fail("sending to Slack", "test-notification")

	// Nor does a missing webhook.
	t.Setenv("DBBACKUP_TEST_WEBHOOK", "")
	found, _ := filepath.Glob(filepath.Join(filepath.Dir(first), "*.db.zst"))
	waitForNextName(t, found[len(found)-1])
	code, _, stderr = p.run("backup")
	if code != exitOK || !strings.Contains(stderr, "Slack will not be notified") {
		t.Errorf("without a webhook: exit %d\n%s", code, stderr)
	}
}

// waitForNextName returns once a new backup cannot get the name of the last.
func waitForNextName(t *testing.T, last string) {
	t.Helper()
	taken := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(last), "shop_"), ".db.zst")
	for time.Now().UTC().Format("20060102T150405Z") <= taken {
		time.Sleep(50 * time.Millisecond)
	}
}

func TestS3Retention(t *testing.T) {
	client := needS3(t)
	p, db := s3Project(t, s3Endpoint, bucket)
	// The S3 tests use a large database, which is not needed here.
	sqliteRun(t, db, "DELETE FROM t WHERE rowid > 1")
	url := p.succeed("backup")
	local := p.backups()[0]
	old := oldBackups(t, local, "2001", "2002", "2003")

	// 2001 and 2002 are in the bucket, but 2003's upload "failed".
	for _, file := range append([]string{old[0], old[1]}, old[0]+".sha256", old[1]+".sha256") {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("nightly/" + filepath.Base(file)), Body: f})
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	appendConfig(t, p, "retention:\n  local: {keep_last: 1}\n  s3: {keep_last: 2}\n")

	code, _, stderr := p.run("prune")
	if code != exitOK || !strings.Contains(stderr, "no copy") {
		t.Fatalf("prune: exit %d\n%s", code, stderr)
	}
	if got, want := names(p.backups()), withSums(local, old[2]); !slices.Equal(got, want) {
		t.Errorf("on disk: %v, want %v", got, want)
	}
	if got, want := names(keys(t, client)), withSums(url, old[1]); !slices.Equal(got, want) {
		t.Errorf("in the bucket: %v, want %v", got, want)
	}

	// Nothing is deleted if the bucket cannot be listed.
	config, _ := os.ReadFile(p.config)
	os.WriteFile(p.config, []byte(strings.Replace(string(config), s3Endpoint, "http://127.0.0.1:1", 1)), 0o600)
	p.fail("bucket", "prune")
	if got, want := names(p.backups()), withSums(local, old[2]); !slices.Equal(got, want) {
		t.Errorf("on disk after a failed prune: %v, want %v", got, want)
	}
}
