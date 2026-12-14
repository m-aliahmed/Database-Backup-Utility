package main

// Tests against the servers in compose.test.yaml. They are skipped unless
// DBBACKUP_TEST_SERVERS is set.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
)

// The password has characters that need escaping in option files.
const userPassword = `p w"o'r\d #;$x`

func needServers(t *testing.T) {
	t.Helper()
	if os.Getenv("DBBACKUP_TEST_SERVERS") == "" {
		t.Skip("set DBBACKUP_TEST_SERVERS=1 with the servers from compose.test.yaml running")
	}
	t.Setenv("DBBACKUP_TEST_PASSWORD", userPassword)
}

// client runs a database program as the server's administrator.
func client(t *testing.T, env []string, stdin, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, stderr.String())
	}
	return stdout.String()
}

var pgAdmin = []string{"PGHOST=127.0.0.1", "PGPORT=55432", "PGUSER=postgres", "PGPASSWORD=admin"}

func psql(t *testing.T, db, sql string) string {
	t.Helper()
	return client(t, pgAdmin, sql, "psql", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-d", db)
}

// pgDump is the schema and data of a database without the parts that differ
// between two dumps of equal databases.
func pgDump(t *testing.T, db string) string {
	t.Helper()
	out := client(t, pgAdmin, "", "pg_dump", db)
	return cleanDump(out)
}

func cleanDump(dump string) string {
	return regexp.MustCompile(`(?m)^(--|\\(un)?restrict).*$`).ReplaceAllString(dump, "")
}

var mysqlAdmin = []string{"MYSQL_PWD=admin"}

var mysqlArgs = []string{"--host=127.0.0.1", "--port=53306", "--protocol=TCP", "--user=root"}

func mysqlRun(t *testing.T, db, sql string) string {
	t.Helper()
	args := append(append([]string{}, mysqlArgs...), "--batch", "--skip-column-names")
	if db != "" {
		args = append(args, "--database="+db)
	}
	return client(t, mysqlAdmin, sql, "mysql", args...)
}

func mysqlDump(t *testing.T, db string) string {
	t.Helper()
	args := append(append([]string{}, mysqlArgs...), "--skip-comments", "--routines", "--events", "--triggers",
		"--hex-blob", "--no-tablespaces", "--set-gtid-purged=OFF", "--single-transaction", db)
	return client(t, mysqlAdmin, "", "mysqldump", args...)
}

type project struct {
	t      *testing.T
	config string
}

func newProject(t *testing.T, kind string, port int, user, name string) project {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.yaml")
	content := fmt.Sprintf("database:\n  type: %s\n  host: 127.0.0.1\n  port: %d\n  user: %s\n  name: %s\n  password_env: DBBACKUP_TEST_PASSWORD\nstorage:\n  path: backups\n",
		kind, port, user, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return project{t, path}
}

func (p project) run(command string, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(context.Background(), append([]string{command, "--config", p.config}, args...), &out, &errOut)
	return code, strings.TrimSpace(out.String()), errOut.String()
}

func (p project) succeed(command string, args ...string) string {
	p.t.Helper()
	code, stdout, stderr := p.run(command, args...)
	if code != exitOK {
		p.t.Fatalf("%s %v: exit %d\n%s", command, args, code, stderr)
	}
	return stdout
}

func (p project) fail(contains, command string, args ...string) {
	p.t.Helper()
	code, _, stderr := p.run(command, args...)
	if code != exitFailed || !strings.Contains(stderr, contains) {
		p.t.Errorf("%s %v: exit %d, want 1 with %q\n%s", command, args, code, contains, stderr)
	}
}

func (p project) backups() []string {
	found, _ := filepath.Glob(filepath.Join(filepath.Dir(p.config), "backups", "*"))
	return found
}

func truncated(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "truncated")
	if err := os.WriteFile(path, data[:len(data)*2/3], 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func same(t *testing.T, what, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			t.Errorf("%s differs at line %d:\n got %.200q\nwant %.200q", what, i+1, g[i], w[i])
			return
		}
	}
	t.Errorf("%s differs in length: %d lines, want %d", what, len(g), len(w))
}

const pgSchema = `
CREATE TYPE mood AS ENUM ('ok', 'bad');
CREATE TABLE users (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text, mood mood, data bytea,
  seen timestamptz, price numeric(20,6), doc jsonb);
CREATE TABLE orders (id serial PRIMARY KEY, user_id int NOT NULL REFERENCES users);
CREATE INDEX ON users (name);
INSERT INTO users (name, mood, data, seen, price, doc) VALUES
  (NULL, NULL, NULL, NULL, NULL, NULL),
  ('', 'ok', ''::bytea, '2026-03-29 01:30:00+05', 0.000001, '{}'),
  (E'ünï 漢 😀 \t \\ '' " \n x', 'bad', '\x00ff00', 'infinity', 12345678901234.5, '{"a":[1,null]}');
INSERT INTO orders (user_id) SELECT id FROM users;
CREATE VIEW names AS SELECT name FROM users;
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN NEW.seen := now(); RETURN NEW; END';
CREATE TRIGGER touched BEFORE UPDATE ON users FOR EACH ROW EXECUTE FUNCTION touch();
`

func pgSetup(t *testing.T) {
	t.Helper()
	psql(t, "postgres", `
DROP DATABASE IF EXISTS src WITH (FORCE); DROP DATABASE IF EXISTS dst WITH (FORCE); DROP DATABASE IF EXISTS other WITH (FORCE);
DROP ROLE IF EXISTS other_owner;
DROP ROLE IF EXISTS backup_user; DROP ROLE IF EXISTS reader;
CREATE ROLE backup_user LOGIN PASSWORD '`+strings.ReplaceAll(userPassword, "'", "''")+`';
CREATE ROLE reader LOGIN PASSWORD '`+strings.ReplaceAll(userPassword, "'", "''")+`';
GRANT pg_read_all_data TO reader;
CREATE DATABASE src OWNER backup_user; CREATE DATABASE dst OWNER backup_user;
`)
	psql(t, "src", "SET ROLE backup_user;"+pgSchema)
}

func TestPostgres(t *testing.T) {
	needServers(t)
	pgSetup(t)
	p := newProject(t, "postgres", 55432, "backup_user", "src")
	want := pgDump(t, "src")

	p.succeed("test-connection")
	backup := p.succeed("backup")

	p.succeed("restore", "--file", backup, "--target", "dst")
	same(t, "restored database", pgDump(t, "dst"), want)
	p.checkBackup(backup)
	p.fail("checksum mismatch", "restore", "--file", flipped(t, backup), "--target", "dst", "--force")
	same(t, "database after damaged restore", pgDump(t, "dst"), want)

	// A database that is not empty needs --force.
	psql(t, "dst", "DELETE FROM orders; CREATE TABLE extra (x int)")
	changed := pgDump(t, "dst")
	p.fail("not empty", "restore", "--file", backup, "--target", "dst")
	p.fail("backup file", "restore", "--file", truncated(t, backup), "--target", "dst", "--force")
	same(t, "database after refused restores", pgDump(t, "dst"), changed)
	p.succeed("restore", "--file", backup, "--target", "dst", "--force")
	if got := psql(t, "dst", "SELECT (SELECT count(*) FROM orders), to_regclass('extra')"); got != "3|extra\n" {
		t.Errorf("after forced restore: %q", got)
	}

	// A forced restore that fails part way changes nothing.
	psql(t, "dst", "DELETE FROM orders; CREATE TABLE blocker (user_id int REFERENCES users)")
	changed = pgDump(t, "dst")
	p.fail("pg_restore failed", "restore", "--file", backup, "--target", "dst", "--force")
	same(t, "database after failed restore", pgDump(t, "dst"), changed)

}

// A user that can only read is enough for a backup. Restoring its dump into a
// database owned by someone else needs --no-owner.
func TestPostgresReadOnlyUser(t *testing.T) {
	needServers(t)
	pgSetup(t)
	psql(t, "postgres", `
CREATE ROLE other_owner LOGIN PASSWORD '`+strings.ReplaceAll(userPassword, "'", "''")+`';
CREATE DATABASE other OWNER other_owner;
`)
	backup := newProject(t, "postgres", 55432, "reader", "src").succeed("backup")

	other := newProject(t, "postgres", 55432, "other_owner", "other")
	other.fail("pg_restore failed", "restore", "--file", backup)
	if got := psql(t, "other", "SELECT to_regclass('users') IS NULL"); got != "t\n" {
		t.Errorf("failed restore left objects behind: %q", got)
	}
	other.succeed("restore", "--file", backup, "--no-owner")
	if got := psql(t, "other", "SELECT count(*), min(tableowner) FROM users, pg_tables WHERE tablename = 'users'"); got != "3|other_owner\n" {
		t.Errorf("restore with --no-owner: %q", got)
	}
}

func TestPostgresWhileWriting(t *testing.T) {
	needServers(t)
	pgSetup(t)
	psql(t, "src", "SET ROLE backup_user; CREATE TABLE a (n int); CREATE TABLE b (n int);"+
		"CREATE TABLE pad AS SELECT repeat(md5(i::text), 30) AS v FROM generate_series(1, 200000) i")
	p := newProject(t, "postgres", 55432, "backup_user", "src")
	writeDuring(t, func() {
		psql(t, "src", "BEGIN; INSERT INTO a VALUES (1); INSERT INTO b VALUES (1); COMMIT")
	}, func() {
		p.succeed("restore", "--file", p.succeed("backup"), "--target", "dst")
	})
	out := psql(t, "dst", "SELECT (SELECT count(*) FROM a) = (SELECT count(*) FROM b), (SELECT count(*) FROM a) > 0")
	if out != "t|t\n" {
		t.Errorf("tables are inconsistent or empty: %q", out)
	}
}

// writeDuring calls write repeatedly while action runs.
func writeDuring(t *testing.T, write, action func()) {
	t.Helper()
	stop := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	var wg sync.WaitGroup
	wg.Go(func() {
		defer once.Do(func() { close(started) })
		for {
			write()
			once.Do(func() { close(started) })
			select {
			case <-stop:
				return
			default:
			}
		}
	})
	defer wg.Wait()
	defer close(stop)
	<-started
	action()
}

const mysqlSchema = `
CREATE TABLE users (id int AUTO_INCREMENT PRIMARY KEY, name varchar(200), data blob, bits bit(10),
  seen timestamp NULL, price decimal(20,6), doc json, KEY (name)) CHARACTER SET utf8mb4;
CREATE TABLE orders (id int AUTO_INCREMENT PRIMARY KEY, user_id int NOT NULL, FOREIGN KEY (user_id) REFERENCES users (id));
INSERT INTO users (name, data, bits, seen, price, doc) VALUES
  (NULL, NULL, NULL, NULL, NULL, NULL),
  ('', '', b'0', '2026-03-29 01:30:00', 0.000001, '{}'),
  ('ünï 漢 😀 \t \\ '' " \n \0 x', x'00ff000d0a1a', b'1010101010', '2001-01-01', 12345678901234.5, '{"a":[1,null]}');
INSERT INTO orders (user_id) SELECT id FROM users;
DELETE FROM orders WHERE id = 3;
CREATE VIEW names AS SELECT name FROM users;
CREATE PROCEDURE count_users() SELECT count(*) FROM users;
CREATE FUNCTION double_it(n int) RETURNS int DETERMINISTIC RETURN n * 2;
CREATE TRIGGER touched BEFORE UPDATE ON users FOR EACH ROW SET NEW.seen = now();
CREATE EVENT nightly ON SCHEDULE EVERY 1 DAY STARTS '2030-01-01' DO DELETE FROM orders WHERE id < 0;
`

// mysqlSetup creates src with objects defined by the backup user.
func mysqlSetup(t *testing.T) {
	t.Helper()
	password := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(userPassword)
	mysqlRun(t, "", `
SET GLOBAL log_bin_trust_function_creators = 1;
DROP DATABASE IF EXISTS src; DROP DATABASE IF EXISTS dst; DROP USER IF EXISTS backup_user;
CREATE DATABASE src; CREATE DATABASE dst;
CREATE USER backup_user IDENTIFIED BY '`+password+`';
GRANT ALL ON src.* TO backup_user; GRANT ALL ON dst.* TO backup_user; GRANT SHOW_ROUTINE ON *.* TO backup_user;
`)
	args := []string{"--host=127.0.0.1", "--port=53306", "--protocol=TCP", "--user=backup_user", "--database=src", "--default-character-set=utf8mb4"}
	client(t, []string{"MYSQL_PWD=" + userPassword}, mysqlSchema, "mysql", args...)
	t.Cleanup(func() { mysqlRun(t, "", "SET GLOBAL log_bin_trust_function_creators = 0") })
}

func TestMySQL(t *testing.T) {
	needServers(t)
	mysqlSetup(t)
	p := newProject(t, "mysql", 53306, "backup_user", "src")
	want := mysqlDump(t, "src")

	// The least a backup needs. The README lists the same grants.
	mysqlRun(t, "", "REVOKE ALL ON src.* FROM backup_user; GRANT SELECT, SHOW VIEW, TRIGGER, EVENT ON src.* TO backup_user")

	p.succeed("test-connection")
	backup := p.succeed("backup")

	p.succeed("restore", "--file", backup, "--target", "dst")
	same(t, "restored database", mysqlDump(t, "dst"), want)
	p.checkBackup(backup)
	p.fail("checksum mismatch", "restore", "--file", flipped(t, backup), "--target", "dst", "--force")
	same(t, "database after damaged restore", mysqlDump(t, "dst"), want)

	// An uncompressed dump without a checksum, as made by earlier versions.
	old := filepath.Join(t.TempDir(), "old.sql")
	os.WriteFile(old, nil, 0o600)
	if err := backupfile.Unpack(context.Background(), backup, old); err != nil {
		t.Fatal(err)
	}
	p.succeed("restore", "--file", old, "--target", "dst", "--force")
	same(t, "database restored from an old backup", mysqlDump(t, "dst"), want)

	mysqlRun(t, "dst", "DELETE FROM orders; CREATE TABLE extra (x int)")
	changed := mysqlDump(t, "dst")
	p.fail("not empty", "restore", "--file", backup, "--target", "dst")
	p.fail("not a complete", "restore", "--file", truncated(t, backup), "--target", "dst", "--force")
	same(t, "database after refused restores", mysqlDump(t, "dst"), changed)

	p.succeed("restore", "--file", backup, "--target", "dst", "--force")
	mysqlRun(t, "dst", "DROP TABLE extra")
	same(t, "database after forced restore", mysqlDump(t, "dst"), want)

	// Restoring objects defined by someone else needs SET_ANY_DEFINER, which
	// root has.
	mysqlRun(t, "", "DROP USER IF EXISTS other; CREATE USER other IDENTIFIED BY 'admin'; GRANT ALL ON dst.* TO other")
	changed = mysqlDump(t, "dst")
	t.Setenv("DBBACKUP_TEST_PASSWORD", "admin")
	newProject(t, "mysql", 53306, "other", "dst").fail("SET_ANY_DEFINER", "restore", "--file", backup, "--force")
	same(t, "database after refused restore", mysqlDump(t, "dst"), changed)
	mysqlRun(t, "", "SET GLOBAL log_bin_trust_function_creators = 0")
	newProject(t, "mysql", 53306, "root", "dst").succeed("restore", "--file", backup, "--force")
	same(t, "database restored by root", mysqlDump(t, "dst"), want)
	t.Setenv("DBBACKUP_TEST_PASSWORD", userPassword)

	// Refused before anything changes, because MySQL cannot roll back.
	mysqlRun(t, "", "SET GLOBAL log_bin_trust_function_creators = 0")
	mysqlRun(t, "dst", "DELETE FROM orders")
	changed = mysqlDump(t, "dst")
	p.fail("Nothing was changed", "restore", "--file", backup, "--target", "dst", "--force")
	same(t, "database after refused restore", mysqlDump(t, "dst"), changed)

	// Permissions granted through a default role count too.
	mysqlRun(t, "", "REVOKE SELECT, SHOW VIEW, TRIGGER, EVENT ON src.* FROM backup_user; REVOKE SHOW_ROUTINE ON *.* FROM backup_user;"+
		"DROP ROLE IF EXISTS dumper; CREATE ROLE dumper; GRANT SELECT, SHOW VIEW, TRIGGER, EVENT ON src.* TO dumper;"+
		"GRANT SHOW_ROUTINE ON *.* TO dumper; GRANT dumper TO backup_user; SET DEFAULT ROLE dumper TO backup_user")
	p.succeed("backup", "--config", newProject(t, "mysql", 53306, "backup_user", "src").config)
	mysqlRun(t, "", "REVOKE dumper FROM backup_user; GRANT SELECT, SHOW VIEW, TRIGGER, EVENT ON src.* TO backup_user; GRANT SHOW_ROUTINE ON *.* TO backup_user")

	mysqlRun(t, "", "REVOKE TRIGGER ON src.* FROM backup_user")
	mysqlRun(t, "", "REVOKE SHOW_ROUTINE ON *.* FROM backup_user")
	before := len(p.backups())
	p.fail("TRIGGER", "backup")
	p.fail("SHOW_ROUTINE", "backup")
	if after := len(p.backups()); after != before {
		t.Errorf("refused backup left files: %v", p.backups())
	}
}

func TestMySQLWhileWriting(t *testing.T) {
	needServers(t)
	mysqlSetup(t)
	mysqlRun(t, "src", "CREATE TABLE a (n int); CREATE TABLE b (n int); CREATE TABLE pad (v longtext);"+
		"INSERT INTO pad SELECT repeat('x', 1000000) FROM information_schema.columns LIMIT 100")
	p := newProject(t, "mysql", 53306, "backup_user", "src")
	writeDuring(t, func() {
		mysqlRun(t, "src", "BEGIN; INSERT INTO a VALUES (1); INSERT INTO b VALUES (1); COMMIT")
	}, func() {
		p.succeed("restore", "--file", p.succeed("backup"), "--target", "dst")
	})
	out := mysqlRun(t, "dst", "SELECT (SELECT count(*) FROM a) = (SELECT count(*) FROM b), (SELECT count(*) FROM a) > 0")
	if out != "1\t1\n" {
		t.Errorf("tables are inconsistent or empty: %q", out)
	}
}

func TestConnectionFailures(t *testing.T) {
	needServers(t)
	pgSetup(t)
	mysqlSetup(t)
	for kind, port := range map[string]int{"postgres": 55432, "mysql": 53306} {
		t.Run(kind, func(t *testing.T) {
			down := newProject(t, kind, 1, "backup_user", "src")
			down.fail("failed", "test-connection")
			down.fail("connection test", "backup")

			missing := newProject(t, kind, port, "backup_user", "nope")
			missing.fail("nope", "test-connection")

			t.Setenv("DBBACKUP_TEST_PASSWORD", "wrong")
			wrong := newProject(t, kind, port, "backup_user", "src")
			wrong.fail("connection test", "backup")
			if len(wrong.backups())+len(down.backups()) != 0 {
				t.Error("failed backups left files")
			}
		})
	}
}
