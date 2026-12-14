package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const pgRows = "SELECT count(*) || ' ' || md5(coalesce(string_agg(i || ':' || v, ',' ORDER BY i), '')) FROM t"

func pgChainSetup(t *testing.T) {
	t.Helper()
	needServers(t)
	psql(t, "postgres", `DROP DATABASE IF EXISTS chain WITH (FORCE); DROP ROLE IF EXISTS chain_user;
		CREATE ROLE chain_user LOGIN REPLICATION PASSWORD '`+strings.ReplaceAll(userPassword, "'", "''")+`';
		CREATE DATABASE chain`)
	psql(t, "chain", "CREATE TABLE t (i int PRIMARY KEY, v text); INSERT INTO t SELECT i, md5(i::text) FROM generate_series(1, 20000) i")
}

func chainProject(t *testing.T) project {
	t.Helper()
	p := newProject(t, "postgres", 55432, "chain_user", "chain")
	content, err := os.ReadFile(p.config)
	if err != nil {
		t.Fatal(err)
	}
	content = []byte(strings.Replace(string(content), "  name: chain\n", "  name: chain\n  incremental: true\n", 1))
	if err := os.WriteFile(p.config, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// startRestored runs a server on the data directory and returns the rows of t
// in it. The server runs on port 55499 until stop is called.
func startRestored(t *testing.T, data string) (rows string, stop func()) {
	t.Helper()
	name := fmt.Sprintf("dbbackup-test-restored-%d", os.Getpid())
	client(t, nil, "", "docker", "run", "-d", "--name", name, "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-v", data+":/pg", "-p", "127.0.0.1:55499:5432", "--entrypoint", "/usr/lib/postgresql/18/bin/postgres", "postgres:18", "-D", "/pg",
		"-c", "summarize_wal=on")
	var once sync.Once
	stop = func() { once.Do(func() { client(t, nil, "", "docker", "rm", "-f", name) }) }
	t.Cleanup(stop)
	env := []string{"PGHOST=127.0.0.1", "PGPORT=55499", "PGUSER=postgres", "PGPASSWORD=admin"}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		ready := exec.Command("pg_isready", "-q", "-h", "127.0.0.1", "-p", "55499")
		if ready.Run() == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the restored server did not start:\n%s", client(t, nil, "", "docker", "logs", name))
		}
	}
	return client(t, env, pgRows, "psql", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-d", "chain"), stop
}

func TestPostgresChains(t *testing.T) {
	pgChainSetup(t)
	p := chainProject(t)
	dir := filepath.Dir(p.config)
	p.succeed("test-connection")

	// Without a full backup, one is made whatever was asked for.
	code, full, stderr := p.run("backup", "--type", "incremental")
	if code != exitOK || !strings.HasSuffix(full, ".full.tar.zst") || !strings.Contains(stderr, "no earlier full backup") {
		t.Fatalf("first backup: %d %q\n%s", code, full, stderr)
	}
	change := func(sql string) string {
		psql(t, "chain", sql)
		return psql(t, "chain", pgRows)
	}
	change("UPDATE t SET v = 'one' WHERE i <= 100")
	first := p.succeed("backup", "--type", "incremental")
	atSecond := change("DELETE FROM t WHERE i BETWEEN 500 AND 600; INSERT INTO t VALUES (100001, 'two')")
	second := p.succeed("backup", "--type", "incremental")
	atDiff := change("UPDATE t SET v = 'three' WHERE i > 19000")
	diff := p.succeed("backup", "--type", "differential")
	change("UPDATE t SET v = 'after every backup'")

	parent := func(file string) string {
		return "-" + strings.TrimSuffix(strings.TrimPrefix(filepath.Base(file), "chain_"), filepath.Ext(filepath.Ext(file)))[:16]
	}
	for file, on := range map[string]string{first: ".incr" + parent(full), second: ".incr" + parent(first), diff: ".diff" + parent(full)} {
		if !strings.Contains(file, on) {
			t.Errorf("%s should build on %s", filepath.Base(file), on)
		}
	}
	listed := p.succeed("list")
	for _, want := range []string{"TYPE", "full", "incremental", "differential"} {
		if !strings.Contains(listed, want) {
			t.Errorf("list has no %q:\n%s", want, listed)
		}
	}

	for name, test := range map[string]struct {
		file, want string
		backups    int
	}{
		"two incrementals": {second, atSecond, 3},
		"differential":     {diff, atDiff, 2},
	} {
		target := filepath.Join(t.TempDir(), "data")
		code, _, stderr := p.run("restore", "--file", test.file, "--target", target)
		if code != exitOK || !strings.Contains(stderr, fmt.Sprintf("backups=%d", test.backups)) {
			t.Fatalf("restore of %s: exit %d\n%s", name, code, stderr)
		}
		rows, stop := startRestored(t, target)
		same(t, name, rows, test.want)
		stop()
		p.succeed("verify", "--file", test.file)
		// The target is not empty now.
		p.fail("not empty", "restore", "--file", test.file, "--target", target)
	}

	for _, args := range [][]string{
		{"--file", second},
		{"--file", second, "--target", filepath.Join(dir, "x"), "--force"},
		{"--file", second, "--target", filepath.Join(dir, "x"), "--table", "t"},
	} {
		if code, _, stderr := p.run("restore", args...); code != exitUsage {
			t.Errorf("restore %v: exit %d, want 2\n%s", args, code, stderr)
		}
	}

	// A restored server must not build on backups of the history it left, which
	// PostgreSQL itself would allow.
	restored := filepath.Join(t.TempDir(), "data")
	p.succeed("restore", "--file", first, "--target", restored)
	_, stop := startRestored(t, restored)
	config, err := os.ReadFile(p.config)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p.config, []byte(strings.Replace(string(config), "port: 55432", "port: 55499", 1)), 0o600)
	kept := p.backups()
	code, file, stderr := p.run("backup", "--type", "incremental")
	if code != exitOK || !strings.HasSuffix(file, ".full.tar.zst") || !strings.Contains(stderr, "restarted or restored") {
		t.Errorf("incremental on a restored server: %d %q\n%s", code, file, stderr)
	}
	stop()
	os.WriteFile(p.config, config, 0o600)
	// The other checks go on from the original server's backups.
	for _, f := range p.backups() {
		if !slices.Contains(kept, f) {
			os.Remove(f)
		}
	}

	// A damaged or missing link stops a restore before anything is written.
	target := filepath.Join(t.TempDir(), "data")
	damaged := flipped(t, first)
	original, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(damaged)
	os.WriteFile(first, content, 0o600)
	p.fail("checksum mismatch", "restore", "--file", second, "--target", target)
	p.fail("checksum mismatch", "verify", "--file", second)
	os.Remove(first)
	p.fail("is missing", "restore", "--file", second, "--target", target)
	if _, err := os.Stat(target); err == nil {
		t.Error("a refused restore created the target")
	}

	// The next incremental cannot build on a broken chain.
	slack := &slackServer{}
	server := httptest.NewServer(slack)
	defer server.Close()
	t.Setenv("DBBACKUP_TEST_WEBHOOK", server.URL)
	appendConfig(t, p, "notifications:\n  slack: {webhook_env: DBBACKUP_TEST_WEBHOOK}\n")
	os.Remove(diff)
	code, file, stderr = p.run("backup", "--type", "incremental")
	if code != exitOK || !strings.HasSuffix(file, ".full.tar.zst") || !strings.Contains(stderr, "is missing") {
		t.Errorf("incremental on a broken chain: %d %q\n%s", code, file, stderr)
	}
	if got := slack.take(); len(got) != 1 || !strings.Contains(got[0], "made a full backup instead") {
		t.Errorf("messages: %q", got)
	}
	if err := os.WriteFile(first, original, 0o600); err != nil {
		t.Fatal(err)
	}

	// Nor when the server has discarded what it knew about the changes.
	// Wait until the changes since that full backup are summarised on disk.
	change("UPDATE t SET v = 'more'")
	lsn := strings.TrimSpace(psql(t, "chain", "SELECT pg_current_wal_lsn()"))
	psql(t, "chain", "CHECKPOINT")
	for deadline := time.Now().Add(time.Minute); psql(t, "chain", "SELECT summarized_lsn >= '"+lsn+"' FROM pg_get_wal_summarizer_state()") != "t\n"; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no summary was written")
		}
	}
	client(t, nil, "", "docker", "compose", "-f", "../../compose.test.yaml", "exec", "-T", "postgres",
		"sh", "-c", "rm -f $PGDATA/pg_wal/summaries/*")
	change("UPDATE t SET v = 'more again'")
	code, file, stderr = p.run("backup", "--type", "incremental")
	if code != exitOK || !strings.HasSuffix(file, ".full.tar.zst") || !strings.Contains(stderr, "WAL summaries are required") {
		t.Errorf("incremental without summaries: %d %q\n%s", code, file, stderr)
	}
	slack.take()

	if got := psql(t, "postgres", "SELECT count(*) FROM pg_replication_slots"); got != "0\n" {
		t.Errorf("replication slots left: %s", got)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "backups", "*.partial")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestPostgresChainsS3(t *testing.T) {
	needS3(t)
	pgChainSetup(t)
	p := chainProject(t)
	appendConfig(t, p, "  s3: {bucket: "+bucket+", endpoint: '"+s3Endpoint+"'}\nretention:\n  local: {keep_last: 1}\n")

	full := p.succeed("backup")
	want := func() string {
		psql(t, "chain", "UPDATE t SET v = 'changed' WHERE i < 50")
		return psql(t, "chain", pgRows)
	}()
	// The manifest has to come from the bucket.
	for _, file := range p.backups() {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	incr := p.succeed("backup", "--type", "incremental")
	if !strings.HasPrefix(full, "s3://") || !strings.Contains(incr, ".incr-") {
		t.Fatalf("backups %q %q", full, incr)
	}
	target := filepath.Join(t.TempDir(), "data")
	p.succeed("restore", "--file", incr, "--target", target)
	rows, stop := startRestored(t, target)
	same(t, "restored from S3", rows, want)
	stop()
	p.succeed("verify", "--file", incr)
}

func TestIncrementalRefused(t *testing.T) {
	p, _ := sqliteProject(t)
	for _, kind := range []string{"incremental", "differential", "other"} {
		if code, _, stderr := p.run("backup", "--type", kind); code != exitUsage {
			t.Errorf("--type %s: exit %d, want 2\n%s", kind, code, stderr)
		}
	}
	p.succeed("backup", "--type", "full")
}
