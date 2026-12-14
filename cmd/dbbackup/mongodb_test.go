package main

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// mongoRun runs JavaScript in the server container as the administrator and
// returns what it printed.
func mongoRun(t *testing.T, script string) string {
	t.Helper()
	return client(t, nil, script, "docker", "compose", "-f", "../../compose.test.yaml", "exec", "-T", "mongodb",
		"mongosh", "--quiet", "-u", "root", "-p", "admin", "--authenticationDatabase", "admin", "--file", "/dev/stdin")
}

// mongoDump describes every collection of a database: options, indexes and
// documents with their BSON types.
func mongoDump(t *testing.T, name string) string {
	t.Helper()
	return mongoRun(t, `
const d = db.getSiblingDB('`+name+`');
for (const c of d.getCollectionInfos().sort((a, b) => a.name.localeCompare(b.name))) {
  if (c.name.startsWith('system.') && c.name !== 'system.js') continue;
  print(c.name, c.type, EJSON.stringify(c.options));
  if (c.type === 'view') continue;
  print(EJSON.stringify(d.getCollection(c.name).getIndexes().sort((a, b) => a.name.localeCompare(b.name))));
  for (const doc of d.getCollection(c.name).find().sort({_id: 1, at: 1}).toArray()) print(EJSON.stringify(doc, {relaxed: false}));
}
`)
}

// mongoSetup creates src, and the users with the roles the README lists.
func mongoSetup(t *testing.T) {
	t.Helper()
	password := strconv.Quote(userPassword)
	mongoRun(t, `
for (const n of ['src', 'dst']) db.getSiblingDB(n).dropDatabase();
const admin = db.getSiblingDB('admin');
if (admin.getRole('no_index')) admin.dropRole('no_index');
admin.createRole({role: 'no_index', roles: [], privileges: [
  {resource: {db: 'dst', collection: ''}, actions: ['find', 'insert', 'createCollection', 'listCollections']},
]});
for (const [user, roles] of [
  ['limited_user', ['no_index']],
  ['backup_user', ['backup']],
  ['restore_user', ['restore']],
  ['reader', [{role: 'read', db: 'src'}]],
  ['owner_user', [{role: 'dbOwner', db: 'src'}, {role: 'dbOwner', db: 'dst'}]],
]) {
  if (admin.getUser(user)) admin.dropUser(user);
  admin.createUser({user, pwd: `+password+`, roles});
}
const d = db.getSiblingDB('src');
d.users.insertMany([
  {_id: 1, name: null, n: NumberLong('9007199254740993'), dec: NumberDecimal('12345678901234.000001')},
  {_id: 2, name: '', at: ISODate('2026-03-29T01:30:00Z'), bin: BinData(0, 'AP8A'), nested: {a: [1, null]}},
  {_id: ObjectId(), name: 'ünï 漢 😀 \n " \\', re: /x/i, ts: Timestamp(1, 2), i: NumberInt(3), f: 1.5},
]);
d.users.createIndex({name: 1}, {name: 'by_name'});
d.getCollection('dot.ted').insertOne({_id: 1});
d.createCollection('empty');
d.createCollection('capped', {capped: true, size: 4096});
d.capped.insertOne({_id: 1});
d.createView('names', 'users', [{$project: {name: 1}}]);
`)
}

// Objects that only the restore role can bring back.
const mongoSpecial = `
const d = db.getSiblingDB('src');
d.system.js.insertOne({_id: 'twice', value: Code('function (n) { return n * 2; }')});
d.createCollection('strict', {validator: {n: {$type: 'number'}}});
d.strict.insertOne({_id: 1, n: 'older than the rule'}, {bypassDocumentValidation: true});
d.createCollection('series', {timeseries: {timeField: 'at', metaField: 'm'}});
d.series.insertMany([{_id: 1, at: ISODate('2026-01-01'), m: 'a', v: 1}, {_id: 2, at: ISODate('2026-01-02'), m: 'b', v: 2}]);
`

func TestMongoDB(t *testing.T) {
	needServers(t)
	mongoSetup(t)
	backupAs := newProject(t, "mongodb", 57017, "backup_user", "src")
	owner := newProject(t, "mongodb", 57017, "owner_user", "src")
	restorer := newProject(t, "mongodb", 57017, "restore_user", "src")

	// Plain collections need only rights on the database.
	want := mongoDump(t, "src")
	backupAs.succeed("test-connection")
	backup := backupAs.succeed("backup")
	if !strings.HasSuffix(backup, ".archive.gz") {
		t.Errorf("backup file %q", backup)
	}
	if info, err := os.Stat(backup); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("backup file: %v %v", info, err)
	}
	owner.succeed("restore", "--file", backup, "--target", "dst")
	same(t, "restored database", mongoDump(t, "dst"), want)
	backupAs.checkBackup(backup)
	owner.fail("checksum mismatch", "restore", "--file", flipped(t, backup), "--target", "dst", "--force")
	same(t, "database after damaged restore", mongoDump(t, "dst"), want)

	// A failure while loading is reported: this user cannot create indexes.
	mongoRun(t, "db.getSiblingDB('dst').dropDatabase()")
	limited := newProject(t, "mongodb", 57017, "limited_user", "dst")
	limited.fail("partly restored", "restore", "--file", backup)
	mongoRun(t, "db.getSiblingDB('dst').dropDatabase()")
	owner.succeed("restore", "--file", backup, "--target", "dst")

	mongoRun(t, mongoSpecial)
	want = mongoDump(t, "src")
	backup = backupAs.succeed("backup", "--config", newProject(t, "mongodb", 57017, "backup_user", "src").config)

	changed := mongoDump(t, "dst")
	restorer.fail("not empty", "restore", "--file", backup, "--target", "dst")
	restorer.fail("backup file", "restore", "--file", truncated(t, backup), "--target", "dst", "--force")
	owner.fail("Nothing was changed", "restore", "--file", backup, "--target", "dst", "--force")
	same(t, "database after refused restores", mongoDump(t, "dst"), changed)

	mongoRun(t, "const d = db.getSiblingDB('dst'); d.users.deleteMany({}); d.extra.insertOne({x: 1})")
	restorer.succeed("restore", "--file", backup, "--target", "dst", "--force")
	mongoRun(t, "db.getSiblingDB('dst').extra.drop()")
	same(t, "database after forced restore", mongoDump(t, "dst"), want)

	// Again, with stored JavaScript already in the target.
	mongoRun(t, "db.getSiblingDB('dst').users.deleteMany({})")
	restorer.succeed("restore", "--file", backup, "--target", "dst", "--force")
	same(t, "database after second forced restore", mongoDump(t, "dst"), want)

	// Users without the backup role fail instead of leaving things out.
	owner.fail("backup role", "backup")
	newProject(t, "mongodb", 57017, "reader", "src").fail("backup role", "backup")
}

func TestMongoDBConnectionFailures(t *testing.T) {
	needServers(t)
	mongoSetup(t)

	down := newProject(t, "mongodb", 1, "backup_user", "src")
	down.fail("connection test", "backup")
	missing := newProject(t, "mongodb", 57017, "backup_user", "nope")
	missing.fail("no collections", "backup")
	t.Setenv("DBBACKUP_TEST_PASSWORD", "wrong")
	wrong := newProject(t, "mongodb", 57017, "backup_user", "src")
	wrong.fail("Authentication failed", "backup")

	for _, p := range []project{down, missing, wrong} {
		if len(p.backups()) != 0 {
			t.Errorf("failed backup left %v", p.backups())
		}
	}
}
