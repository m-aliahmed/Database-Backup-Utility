package main

import (
	"path/filepath"
	"strings"
	"testing"
)

const sqliteTables = `
PRAGMA foreign_keys=OFF;
CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT UNIQUE, twice INT GENERATED ALWAYS AS (id * 2) STORED);
CREATE TABLE orders (id INTEGER PRIMARY KEY, user_id INT REFERENCES users);
CREATE TABLE "odd ""name" (v);
CREATE TABLE kv (k TEXT PRIMARY KEY, v) WITHOUT ROWID;
CREATE INDEX users_lower ON users (lower(name));
CREATE TRIGGER users_log AFTER INSERT ON users BEGIN INSERT INTO "odd ""name" VALUES ('added'); END;
CREATE VIEW names AS SELECT name FROM users;
CREATE VIRTUAL TABLE search USING fts5 (body);
INSERT INTO users (name) VALUES ('a'), ('b'), ('c');
DELETE FROM users WHERE name = 'c';
INSERT INTO orders VALUES (1, 1);
DELETE FROM "odd ""name";
INSERT INTO "odd ""name" (rowid, v) VALUES (7, x'00ff');
INSERT INTO kv VALUES ('x', 1);
`

func sqliteRun(t *testing.T, db, script string) string {
	t.Helper()
	return client(t, nil, script, "python3", "-I", "-c",
		"import sqlite3,sys; d=sqlite3.connect(sys.argv[1], isolation_level=None); d.executescript(sys.stdin.read())", db)
}

// sqliteTable describes a table: its schema objects, rows and row ids, and
// where AUTOINCREMENT continues.
func sqliteTable(t *testing.T, db, table string) string {
	t.Helper()
	return client(t, nil, "", "python3", "-I", "-c", `
import sqlite3,sys
d=sqlite3.connect(sys.argv[1]); n=sys.argv[2]; q='"'+n.replace('"','""')+'"'
for r in d.execute("select type,name,sql from sqlite_schema where tbl_name=? order by type,name",(n,)): print(r)
if d.execute("select 1 from sqlite_schema where name=?",(n,)).fetchone():
    cols = "*" if n == "kv" else "rowid,*"
    for r in d.execute(f"select {cols} from {q} order by 1"): print(r)
if d.execute("select 1 from sqlite_schema where name='sqlite_sequence'").fetchone():
    for r in d.execute("select seq from sqlite_sequence where name=?",(n,)): print("seq", r)
`, db, table)
}

func TestSQLiteTables(t *testing.T) {
	p, src := sqliteProject(t)
	dir := t.TempDir()
	dst := filepath.Join(dir, "other.db")
	sqliteRun(t, src, "DROP TABLE t;"+sqliteTables)
	backup := p.succeed("backup")

	// The target has other data, and damaged versions of the tables.
	sqliteRun(t, dst, `CREATE TABLE keep (x); INSERT INTO keep VALUES (1);
		CREATE TABLE users (id INTEGER PRIMARY KEY, broken); INSERT INTO users VALUES (9, 9);
		CREATE TABLE orders (id INTEGER PRIMARY KEY, user_id INT REFERENCES users); INSERT INTO orders VALUES (5, 2);`)
	keep, orders, users := sqliteTable(t, dst, "keep"), sqliteTable(t, dst, "orders"), sqliteTable(t, dst, "users")

	p.fail("has no table", "restore", "--file", backup, "--target", dst, "--table", "users", "--table", "nope", "--force")
	p.fail("--force", "restore", "--file", backup, "--target", dst, "--table", "users")
	p.fail("cannot be restored", "restore", "--file", backup, "--target", dst, "--table", "names")
	p.fail("cannot be restored", "restore", "--file", backup, "--target", dst, "--table", "search")
	same(t, "users after refused restores", sqliteTable(t, dst, "users"), users)

	// Row 5 in orders points to user 2, which the backup has.
	p.succeed("restore", "--file", backup, "--target", dst, "--force",
		"--table", "USERS", "--table", `odd "name`, "--table", "kv")
	for _, name := range []string{"users", `odd "name`, "kv"} {
		same(t, "table "+name, sqliteTable(t, dst, name), sqliteTable(t, src, name))
	}
	same(t, "keep", sqliteTable(t, dst, "keep"), keep)
	same(t, "orders", sqliteTable(t, dst, "orders"), orders)

	// An order pointing to a user the backup does not have stops the restore.
	sqliteRun(t, dst, "INSERT INTO users (name) VALUES ('new'); INSERT INTO orders VALUES (6, (SELECT id FROM users WHERE name = 'new'));")
	users, orders = sqliteTable(t, dst, "users"), sqliteTable(t, dst, "orders")
	p.fail("foreign key", "restore", "--file", backup, "--target", dst, "--table", "users", "--force")
	same(t, "users after a broken link", sqliteTable(t, dst, "users"), users)
	same(t, "orders after a broken link", sqliteTable(t, dst, "orders"), orders)

	// A dropped table comes back without --force, unless a row points to
	// something the backup does not have.
	sqliteRun(t, dst, "DROP TABLE users")
	orders = sqliteTable(t, dst, "orders")
	p.fail("foreign key", "restore", "--file", backup, "--target", dst, "--table", "users")
	if got := sqliteTable(t, dst, "users"); strings.Contains(got, "CREATE") {
		t.Errorf("users was created: %s", got)
	}
	same(t, "orders after a refused restore", sqliteTable(t, dst, "orders"), orders)
	sqliteRun(t, dst, "DELETE FROM orders WHERE id = 6")
	p.succeed("restore", "--file", backup, "--target", dst, "--table", "users")
	same(t, "dropped users", sqliteTable(t, dst, "users"), sqliteTable(t, src, "users"))

	// A link that is already broken in the source does not stop a restore.
	sqliteRun(t, src, "INSERT INTO orders VALUES (9, 99)")
	waitForNextName(t, backup)
	broken := p.succeed("backup")
	p.succeed("restore", "--file", broken, "--target", dst, "--table", "users", "--table", "orders", "--force")
	same(t, "orders with a broken link", sqliteTable(t, dst, "orders"), sqliteTable(t, src, "orders"))
	sqliteRun(t, src, "DELETE FROM orders WHERE id = 9")

	fresh := filepath.Join(dir, "fresh.db")
	p.succeed("restore", "--file", backup, "--target", fresh, "--table", "users", "--table", `odd "name`)
	same(t, "users in a new file", sqliteTable(t, fresh, "users"), sqliteTable(t, src, "users"))
	if got := sqliteTable(t, fresh, "orders"); strings.Contains(got, "CREATE") {
		t.Errorf("orders was restored too: %s", got)
	}
}

// pgTable is the definition and data of one table, with what belongs to it.
func pgTable(t *testing.T, db, table string) string {
	t.Helper()
	out := client(t, pgAdmin, "", "pg_dump", "--table="+table, db)
	return cleanDump(out)
}

func TestPostgresTables(t *testing.T) {
	needServers(t)
	pgSetup(t)
	psql(t, "src", `SET ROLE backup_user;
		CREATE INDEX users_lower ON users (lower(name)); COMMENT ON TABLE users IS 'people';
		ALTER TABLE users ADD code serial; GRANT SELECT ON users TO reader;
		CREATE SCHEMA audit; CREATE TABLE audit.log (id serial PRIMARY KEY, what text); INSERT INTO audit.log (what) VALUES ('x');
		CREATE TABLE parts (n int) PARTITION BY RANGE (n); CREATE TABLE parts_1 PARTITION OF parts FOR VALUES FROM (0) TO (10);`)
	p := newProject(t, "postgres", 55432, "backup_user", "src")
	backup := p.succeed("backup")
	p.succeed("restore", "--file", backup, "--target", "dst")

	// Damage users, and change data elsewhere.
	psql(t, "dst", `SET ROLE backup_user; DROP INDEX users_lower; DROP TRIGGER touched ON users;
		UPDATE users SET name = 'damaged'; ALTER TABLE users DROP code; DELETE FROM audit.log;
		UPDATE orders SET id = id + 100;`)
	orders, users, log := pgTable(t, "dst", "orders"), pgTable(t, "dst", "users"), pgTable(t, "dst", "audit.log")
	restore := func(args ...string) []string { return append([]string{"--file", backup, "--target", "dst"}, args...) }

	p.fail("public.nope", "restore", restore("--table", "users", "--table", "nope", "--force")...)
	p.fail("--force", "restore", restore("--table", "users")...)
	p.fail("partitioned", "restore", restore("--table", "parts", "--force")...)
	same(t, "users after refused restores", pgTable(t, "dst", "users"), users)

	// A view that is not in the backup stops the restore.
	psql(t, "dst", "SET ROLE backup_user; CREATE VIEW extra AS SELECT id FROM users")
	p.fail("view extra depends", "restore", restore("--table", "users", "--force")...)
	same(t, "users after a blocking view", pgTable(t, "dst", "users"), users)
	psql(t, "dst", "DROP VIEW extra")

	// orders has a foreign key to users, which is dropped and added again, as
	// is the view names.
	p.succeed("restore", restore("--table", "users", "--force")...)
	same(t, "users", pgTable(t, "dst", "users"), pgTable(t, "src", "users"))
	same(t, "orders", pgTable(t, "dst", "orders"), orders)
	same(t, "view", pgTable(t, "dst", "names"), pgTable(t, "src", "names"))
	same(t, "audit.log", pgTable(t, "dst", "audit.log"), log)

	p.succeed("restore", restore("--table", "audit.log", "--force")...)
	same(t, "audit.log restored", pgTable(t, "dst", "audit.log"), pgTable(t, "src", "audit.log"))

	// An order for a user that the backup does not have stops the restore.
	psql(t, "dst", "SET ROLE backup_user; INSERT INTO users (name) VALUES ('new'); INSERT INTO orders (user_id) SELECT max(id) FROM users")
	orders, users = pgTable(t, "dst", "orders"), pgTable(t, "dst", "users")
	p.fail("violates foreign key", "restore", restore("--table", "users", "--force")...)
	same(t, "users after a broken link", pgTable(t, "dst", "users"), users)
	same(t, "orders after a broken link", pgTable(t, "dst", "orders"), orders)

	// A dropped table comes back without --force, with the foreign key that
	// dropping it removed from orders.
	psql(t, "dst", "DROP TABLE users CASCADE")
	p.fail("violates foreign key", "restore", restore("--table", "users")...)
	if got := psql(t, "dst", "SELECT to_regclass('users') IS NULL"); got != "t\n" {
		t.Error("users was created")
	}
	psql(t, "dst", "DELETE FROM orders WHERE user_id NOT IN (1, 2)")
	p.succeed("restore", restore("--table", "users")...)
	same(t, "dropped users", pgTable(t, "dst", "users"), pgTable(t, "src", "users"))
	if got := psql(t, "dst", "SELECT count(*) FROM pg_constraint WHERE contype = 'f' AND conrelid = 'orders'::regclass"); got != "1\n" {
		t.Errorf("foreign keys on orders: %q", got)
	}

	// Into a database without the other tables.
	psql(t, "dst", "DROP SCHEMA public CASCADE; CREATE SCHEMA public AUTHORIZATION backup_user; GRANT USAGE ON SCHEMA public TO PUBLIC")
	p.fail("does not exist", "restore", restore("--table", "orders")...)
	psql(t, "dst", "SET ROLE backup_user; CREATE TYPE mood AS ENUM ('ok', 'bad'); CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN NEW.seen := now(); RETURN NEW; END'")
	p.succeed("restore", restore("--table", "users")...)
	same(t, "users alone", pgTable(t, "dst", "users"), pgTable(t, "src", "users"))
	if got := psql(t, "dst", "SELECT to_regclass('orders') IS NULL"); got != "t\n" {
		t.Error("orders was restored too")
	}
}

func mysqlTable(t *testing.T, db, table string) string {
	t.Helper()
	args := append(append([]string{}, mysqlArgs...), "--skip-comments", "--triggers", "--hex-blob",
		"--no-tablespaces", "--set-gtid-purged=OFF", "--single-transaction", db, table)
	return client(t, mysqlAdmin, "", "mysqldump", args...)
}

func TestMySQLTables(t *testing.T) {
	needServers(t)
	mysqlSetup(t)
	mysqlRun(t, "src", "INSERT INTO users (name) VALUES ('-- Table structure for table `orders`\\nDROP TABLE orders;');"+
		"CREATE TABLE `od``d name` (v int); INSERT INTO `od``d name` VALUES (1);")
	p := newProject(t, "mysql", 53306, "backup_user", "src")
	backup := p.succeed("backup")
	p.succeed("restore", "--file", backup, "--target", "dst")

	mysqlRun(t, "dst", "DROP TRIGGER touched; UPDATE users SET name = 'damaged'; UPDATE orders SET id = id + 100; DELETE FROM `od``d name`")
	orders, users := mysqlTable(t, "dst", "orders"), mysqlTable(t, "dst", "users")
	restore := func(args ...string) []string { return append([]string{"--file", backup, "--target", "dst"}, args...) }

	p.fail("has no table", "restore", restore("--table", "users", "--table", "nope", "--force")...)
	p.fail("has no table", "restore", restore("--table", "names", "--force")...)
	p.fail("--force", "restore", restore("--table", "users")...)
	same(t, "users after refused restores", mysqlTable(t, "dst", "users"), users)

	code, _, stderr := p.run("restore", restore("--table", "users", "--table", "od`d name", "--force")...)
	if code != exitOK || !strings.Contains(stderr, "foreign keys") || !strings.Contains(stderr, "tables=orders") {
		t.Errorf("exit %d, want a warning naming orders\n%s", code, stderr)
	}
	same(t, "users", mysqlTable(t, "dst", "users"), mysqlTable(t, "src", "users"))
	same(t, "odd table", mysqlTable(t, "dst", "od`d name"), mysqlTable(t, "src", "od`d name"))
	same(t, "orders", mysqlTable(t, "dst", "orders"), orders)

	mysqlRun(t, "dst", "SET FOREIGN_KEY_CHECKS = 0; DROP TABLE users")
	code, _, stderr = p.run("restore", restore("--table", "users")...)
	if code != exitOK || !strings.Contains(stderr, "tables=orders") {
		t.Errorf("exit %d, want a warning naming orders\n%s", code, stderr)
	}
	same(t, "dropped users", mysqlTable(t, "dst", "users"), mysqlTable(t, "src", "users"))

	// Only the table, not the views, routines or other tables.
	mysqlRun(t, "", "DROP DATABASE dst; CREATE DATABASE dst")
	p.succeed("restore", restore("--table", "users")...)
	same(t, "users alone", mysqlTable(t, "dst", "users"), mysqlTable(t, "src", "users"))
	got := mysqlRun(t, "", "SELECT table_name FROM information_schema.tables WHERE table_schema = 'dst';"+
		"SELECT routine_name FROM information_schema.routines WHERE routine_schema = 'dst'")
	if got != "users\n" {
		t.Errorf("restored %q", got)
	}
}

// mongoCollection describes one collection.
func mongoCollection(t *testing.T, db, name string) string {
	t.Helper()
	return mongoRun(t, `
const d = db.getSiblingDB('`+db+`');
print(EJSON.stringify(d.getCollectionInfos({name: '`+name+`'}).map(c => c.options)));
if (d.getCollectionNames().includes('`+name+`')) {
  print(EJSON.stringify(d.getCollection('`+name+`').getIndexes().sort((a, b) => a.name.localeCompare(b.name))));
  for (const doc of d.getCollection('`+name+`').find().sort({_id: 1}).toArray()) print(EJSON.stringify(doc, {relaxed: false}));
}
`)
}

func TestMongoDBTables(t *testing.T) {
	needServers(t)
	mongoSetup(t)
	mongoRun(t, mongoSpecial)
	mongoRun(t, "db.getSiblingDB('src').getCollection('u*').insertOne({_id: 1})")
	p := newProject(t, "mongodb", 57017, "backup_user", "src")
	restorer := newProject(t, "mongodb", 57017, "restore_user", "src")
	owner := newProject(t, "mongodb", 57017, "owner_user", "src")
	backup := p.succeed("backup")
	restore := func(args ...string) []string { return append([]string{"--file", backup, "--target", "dst"}, args...) }

	mongoRun(t, "const d = db.getSiblingDB('dst'); d.users.insertOne({_id: 'damaged'}); d.other.insertOne({_id: 1})")
	users, other := mongoCollection(t, "dst", "users"), mongoCollection(t, "dst", "other")

	restorer.fail("has no collection", "restore", restore("--table", "users", "--table", "nope", "--force")...)
	restorer.fail("has no collection", "restore", restore("--table", "names")...)
	restorer.fail("--force", "restore", restore("--table", "users")...)
	owner.fail("Nothing was changed", "restore", restore("--table", "strict")...)
	same(t, "users after refused restores", mongoCollection(t, "dst", "users"), users)

	owner.succeed("restore", restore("--table", "u*")...)
	same(t, "collection u*", mongoCollection(t, "dst", "u*"), mongoCollection(t, "src", "u*"))
	same(t, "users after restoring u*", mongoCollection(t, "dst", "users"), users)

	// A plain collection needs only rights on the database.
	owner.succeed("restore", restore("--table", "users", "--table", "dot.ted", "--force")...)
	restorer.succeed("restore", restore("--table", "series", "--table", "strict")...)
	for _, name := range []string{"users", "dot.ted", "series", "strict"} {
		same(t, "collection "+name, mongoCollection(t, "dst", name), mongoCollection(t, "src", name))
	}
	same(t, "other", mongoCollection(t, "dst", "other"), other)
	if got := mongoRun(t, "print(db.getSiblingDB('dst').getCollectionNames().filter(n => !n.startsWith('system.')).sort().join())"); got != "dot.ted,other,series,strict,u*,users\n" {
		t.Errorf("collections in the target: %q", got)
	}
}
