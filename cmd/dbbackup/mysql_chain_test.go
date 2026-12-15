package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/mysql"
)

// mysqlState is what a restore has to give back: the rows and the tables.
const mysqlState = `SELECT count(*), md5(coalesce(group_concat(i, ':', v ORDER BY i), '')) FROM chain.t;
SELECT group_concat(table_name ORDER BY table_name) FROM information_schema.tables WHERE table_schema = 'chain';
SELECT count(*), coalesce(sum(x), 0) FROM chain.u`

func mysqlChainSetup(t *testing.T) {
	t.Helper()
	needServers(t)
	password := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(userPassword)
	mysqlRun(t, "", `
DROP DATABASE IF EXISTS chain; DROP USER IF EXISTS chain_user;
CREATE DATABASE chain;
CREATE USER chain_user IDENTIFIED BY '`+password+`';
GRANT ALL ON chain.* TO chain_user;
GRANT SHOW_ROUTINE, RELOAD, REPLICATION CLIENT, REPLICATION SLAVE ON *.* TO chain_user;
USE chain;
CREATE TABLE t (i int PRIMARY KEY, v text); INSERT INTO t VALUES (1, 'a'), (2, 'b');
CREATE TABLE u (x int); INSERT INTO u VALUES (9)`)
}

func mysqlChainProject(t *testing.T) project {
	t.Helper()
	p := newProject(t, "mysql", 53306, "chain_user", "chain")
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

func TestMySQLChains(t *testing.T) {
	mysqlChainSetup(t)
	p := mysqlChainProject(t)
	p.succeed("test-connection")

	change := func(sql string) string {
		mysqlRun(t, "chain", sql)
		return mysqlRun(t, "", mysqlState)
	}

	code, full, stderr := p.run("backup", "--type", "incremental")
	if code != exitOK || !strings.HasSuffix(full, ".full.tar.zst") || !strings.Contains(stderr, "no earlier full backup") {
		t.Fatalf("first backup: %d %q\n%s", code, full, stderr)
	}
	change("INSERT INTO t VALUES (3, 'c'), (4, 'd'); UPDATE t SET v = 'z' WHERE i = 1; CREATE TABLE zz (y int); INSERT INTO u VALUES (1)")
	first := p.succeed("backup", "--type", "incremental")
	// Statements in more than one binary log.
	mysqlRun(t, "", "FLUSH BINARY LOGS")
	// Row changes are kept whichever database the session is in.
	mysqlRun(t, "", "INSERT INTO chain.t VALUES (6, 'no default database'); UPDATE chain.t SET v = 'qualified' WHERE i = 3")
	atSecond := change("DELETE FROM t WHERE i = 2; INSERT INTO t VALUES (5, 'e'); INSERT INTO u VALUES (2); " +
		"CREATE PROCEDURE chain.p() SELECT 1")
	second := p.succeed("backup", "--type", "incremental")
	// Backups with the same name but one second apart could not be told apart.
	time.Sleep(1100 * time.Millisecond)
	atDiff := change("UPDATE t SET v = 'diff' WHERE i > 3; DROP TABLE zz")
	diff := p.succeed("backup", "--type", "differential")
	change("INSERT INTO t VALUES (99, 'after every backup')")

	for file, on := range map[string]string{first: ".incr-", second: ".incr-", diff: ".diff-"} {
		if !strings.Contains(file, on) {
			t.Errorf("%s should be %s", filepath.Base(file), on)
		}
	}
	listed := p.succeed("list")
	for _, want := range []string{"TYPE", "full", "incremental", "differential"} {
		if !strings.Contains(listed, want) {
			t.Errorf("list has no %q:\n%s", want, listed)
		}
	}

	restore := func(file string) (int, string) {
		mysqlRun(t, "", "DROP DATABASE chain; CREATE DATABASE chain")
		code, _, stderr := p.run("restore", "--file", file)
		return code, stderr
	}

	// A user who may not run row changes is stopped before anything is written.
	code, stderr = restore(second)
	if code != exitFailed || !strings.Contains(stderr, "Nothing was changed") || mysqlRun(t, "chain", "SHOW TABLES") != "" {
		t.Errorf("restore without BINLOG_ADMIN: %d\n%s", code, stderr)
	}
	mysqlRun(t, "", "GRANT BINLOG_ADMIN, SESSION_VARIABLES_ADMIN ON *.* TO chain_user")
	// The procedure was created by root.
	code, stderr = restore(second)
	if code != exitFailed || !strings.Contains(stderr, "SET_ANY_DEFINER") || mysqlRun(t, "chain", "SHOW TABLES") != "" {
		t.Errorf("restore of objects with another definer: %d\n%s", code, stderr)
	}
	mysqlRun(t, "", "GRANT SET_ANY_DEFINER, SYSTEM_USER ON *.* TO chain_user")

	for name, test := range map[string]struct{ file, want string }{
		"two incrementals": {second, atSecond},
		"differential":     {diff, atDiff},
	} {
		code, stderr := restore(test.file)
		if code != exitOK {
			t.Fatalf("restore of %s: exit %d\n%s", name, code, stderr)
		}
		same(t, name, mysqlRun(t, "", mysqlState), test.want)
		p.succeed("verify", "--file", test.file)
	}

	// The database is not empty now.
	p.fail("not empty", "restore", "--file", diff)
	for _, args := range [][]string{
		{"--file", diff, "--target", "other"},
		{"--file", diff, "--force", "--table", "t"},
	} {
		if code, _, stderr := p.run("restore", args...); code == exitOK {
			t.Errorf("restore %v worked\n%s", args, stderr)
		}
	}
	// The full backup alone can go into another database.
	mysqlRun(t, "", "DROP DATABASE IF EXISTS dst; CREATE DATABASE dst; GRANT ALL ON dst.* TO chain_user")
	p.succeed("restore", "--file", full, "--target", "dst")
	same(t, "full backup in another database", mysqlRun(t, "", "SELECT count(*) FROM dst.t"), "2\n")

	// A statement that names the database without it being the default would be
	// left out of the changes, so the backup is a full one.
	mysqlRun(t, "", "CREATE TABLE chain.gap (x int)")
	code, file, stderr := p.run("backup", "--type", "incremental")
	if code != exitOK || !strings.HasSuffix(file, ".full.tar.zst") || !strings.Contains(stderr, "would be left out") {
		t.Errorf("incremental after a statement the filter drops: %d %q\n%s", code, file, stderr)
	}
	// Not even in a log other than the first.
	mysqlRun(t, "", "FLUSH BINARY LOGS; INSERT INTO chain.t VALUES (500, 'quiet')")
	mysqlRun(t, "", "FLUSH BINARY LOGS; DROP TABLE chain.gap")
	code, file, stderr = p.run("backup", "--type", "differential")
	if code != exitOK || !strings.HasSuffix(file, ".full.tar.zst") || !strings.Contains(stderr, "binlog.0") {
		t.Errorf("differential after a statement in a later log: %d %q\n%s", code, file, stderr)
	}

	// Changes of other databases are not in the backup.
	mysqlRun(t, "", "CREATE DATABASE IF NOT EXISTS elsewhere; CREATE TABLE IF NOT EXISTS elsewhere.e (a int); INSERT INTO elsewhere.e VALUES (1)")
	mysqlRun(t, "chain", "INSERT INTO t VALUES (600, 'mine')")
	incr := p.succeed("backup", "--type", "incremental")
	if !strings.Contains(incr, ".incr-") {
		t.Fatalf("expected an incremental backup, got %s", incr)
	}
	changes := t.TempDir()
	if err := backupfile.ReadArchive(context.Background(), incr, changes); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(changes, "changes.sql")); err != nil || len(data) == 0 || strings.Contains(string(data), "elsewhere") {
		t.Errorf("changes of the incremental backup: %v, %d bytes, %v", err, len(data), strings.Contains(string(data), "elsewhere"))
	}

	// The server has dropped the log the next changes start in.
	mysqlRun(t, "", "INSERT INTO chain.t VALUES (700, 'x')")
	mysqlRun(t, "", "FLUSH BINARY LOGS; FLUSH BINARY LOGS")
	last := strings.Fields(mysqlRun(t, "", "SHOW BINARY LOGS"))
	mysqlRun(t, "", "PURGE BINARY LOGS TO '"+last[len(last)-3]+"'")
	code, file, stderr = p.run("backup", "--type", "incremental")
	if code != exitOK || !strings.HasSuffix(file, ".full.tar.zst") || !strings.Contains(stderr, "has been deleted") {
		t.Errorf("incremental after a purge: %d %q\n%s", code, file, stderr)
	}

	// Another server has other logs under the same names.
	db := mysql.DB{Host: "127.0.0.1", Port: 53306, User: "chain_user", Name: "chain", Password: userPassword, Incremental: true, Log: slog.New(slog.DiscardHandler)}
	_, err := db.BackupChain(context.Background(), t.TempDir(), ".incr-20200101T000000Z.tar.zst",
		&mysql.Meta{ServerUUID: "someone-else", Start: mysql.Position{File: "binlog.000001", Pos: 4}, End: mysql.Position{File: "binlog.000001", Pos: 4}})
	if !errors.Is(err, mysql.ErrChainBroken) {
		t.Errorf("a backup built on another server: %v", err)
	}

	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p.config), "backups", "*.partial")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestMySQLChainsS3(t *testing.T) {
	needS3(t)
	mysqlChainSetup(t)
	mysqlRun(t, "", "GRANT BINLOG_ADMIN, SESSION_VARIABLES_ADMIN ON *.* TO chain_user")
	p := mysqlChainProject(t)
	appendConfig(t, p, "  s3: {bucket: "+bucket+", endpoint: '"+s3Endpoint+"'}\nretention:\n  local: {keep_last: 1}\n")

	full := p.succeed("backup")
	mysqlRun(t, "chain", "UPDATE t SET v = 'changed'; INSERT INTO u VALUES (5)")
	want := mysqlRun(t, "", mysqlState)
	// The position has to come from the bucket.
	for _, file := range p.backups() {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	incr := p.succeed("backup", "--type", "incremental")
	if !strings.HasPrefix(full, "s3://") || !strings.Contains(incr, ".incr-") {
		t.Fatalf("backups %q %q", full, incr)
	}
	mysqlRun(t, "", "DROP DATABASE chain; CREATE DATABASE chain")
	p.succeed("restore", "--file", incr)
	same(t, "restored from S3", mysqlRun(t, "", mysqlState), want)
	p.succeed("verify", "--file", incr)
}

// Incremental backups read their parent, so it has to be possible to read an
// encrypted one.
func TestEncryptedChains(t *testing.T) {
	t.Setenv("DBBACKUP_TEST_PASSPHRASE", "a passphrase for the chains")
	const encryption = "encryption: {passphrase_env: DBBACKUP_TEST_PASSPHRASE}\n"

	t.Run("mysql", func(t *testing.T) {
		mysqlChainSetup(t)
		mysqlRun(t, "", "GRANT BINLOG_ADMIN, SESSION_VARIABLES_ADMIN ON *.* TO chain_user")
		p := mysqlChainProject(t)
		appendConfig(t, p, encryption)

		p.succeed("backup")
		mysqlRun(t, "chain", "INSERT INTO t VALUES (3, 'c'); UPDATE t SET v = 'z' WHERE i = 1")
		first := p.succeed("backup", "--type", "incremental")
		mysqlRun(t, "chain", "DELETE FROM t WHERE i = 2; INSERT INTO u VALUES (4)")
		want := mysqlRun(t, "", mysqlState)
		second := p.succeed("backup", "--type", "incremental")
		if !strings.Contains(first, ".incr-") || !strings.Contains(second, ".incr-") {
			t.Fatalf("expected incremental backups: %s %s", first, second)
		}
		for _, f := range p.backups() {
			if strings.HasSuffix(f, ".tar.zst") {
				if data, _ := os.ReadFile(f); !strings.HasPrefix(string(data), "age-encryption.org/v1\n") {
					t.Errorf("%s is not encrypted", f)
				}
			}
		}
		p.succeed("verify", "--file", second)
		mysqlRun(t, "", "DROP DATABASE chain; CREATE DATABASE chain")
		p.succeed("restore", "--file", second)
		same(t, "restored from encrypted chain", mysqlRun(t, "", mysqlState), want)
	})

	t.Run("postgres", func(t *testing.T) {
		pgChainSetup(t)
		p := chainProject(t)
		appendConfig(t, p, encryption)

		p.succeed("backup")
		psql(t, "chain", "UPDATE t SET v = 'one' WHERE i <= 100")
		incr := p.succeed("backup", "--type", "incremental")
		if !strings.Contains(incr, ".incr-") {
			t.Fatalf("expected an incremental backup, got %s", incr)
		}
		want := psql(t, "chain", pgRows)
		target := filepath.Join(t.TempDir(), "data")
		p.succeed("restore", "--file", incr, "--target", target)
		rows, stop := startRestored(t, target)
		defer stop()
		same(t, "restored from encrypted chain", rows, want)
	})
}
