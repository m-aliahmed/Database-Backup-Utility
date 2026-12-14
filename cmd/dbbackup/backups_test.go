package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
)

// flipped copies a backup and its checksum file and changes one byte in the
// middle of the copy.
func flipped(t *testing.T, backup string) string {
	t.Helper()
	data, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(backup + ".sha256")
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 1
	path := filepath.Join(t.TempDir(), filepath.Base(backup))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".sha256", sum, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// checkBackup covers what every database type does with a finished backup.
func (p project) checkBackup(backup string) {
	p.t.Helper()
	p.succeed("verify", "--file", backup)
	p.fail("checksum mismatch", "verify", "--file", flipped(p.t, backup))
	p.fail("", "verify", "--file", truncated(p.t, backup))
	if listed := p.succeed("list"); !strings.Contains(listed, "yes") || !strings.Contains(listed, backup) {
		p.t.Errorf("list does not show %s:\n%s", backup, listed)
	}
}

func sqliteProject(t *testing.T) (project, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	os.WriteFile(cfg, []byte("database: {type: sqlite, path: shop.db}\nstorage: {path: backups}\n"), 0o600)
	db := filepath.Join(dir, "shop.db")
	// An empty table is enough to make a real database file.
	client(t, nil, "", "python3", "-I", "-c",
		"import sqlite3,sys; d=sqlite3.connect(sys.argv[1]); d.execute('create table t(x)'); d.execute('insert into t values (1)'); d.commit()", db)
	return project{t, cfg}, db
}

func TestBackupLifecycle(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 creates the sample database")
	}
	p, db := sqliteProject(t)

	if code, stdout, stderr := p.run("list"); code != exitOK || stdout != "" || !strings.Contains(stderr, "no backups") {
		t.Errorf("list without backups: %d %q %q", code, stdout, stderr)
	}
	backup := p.succeed("backup")
	if !strings.HasSuffix(backup, ".db.zst") {
		t.Errorf("backup file %q", backup)
	}
	p.checkBackup(backup)

	before, _ := os.ReadFile(db)
	p.fail("checksum mismatch", "restore", "--file", flipped(t, backup), "--force")
	if after, _ := os.ReadFile(db); string(after) != string(before) {
		t.Error("a refused restore changed the database")
	}

	// Backups of another database in the same directory are not listed, and
	// unfinished files are counted.
	dir := filepath.Dir(backup)
	other := filepath.Join(dir, "shop_old_20260101T000000Z.db.zst")
	os.WriteFile(other, []byte("x"), 0o600)
	os.WriteFile(filepath.Join(dir, "shop_20260101T000000Z.db.zst.1.partial"), []byte("x"), 0o600)
	code, stdout, stderr := p.run("list")
	if code != exitOK || strings.Contains(stdout, "shop_old") || !strings.Contains(stderr, "1 unfinished") {
		t.Errorf("list: %d\n%s%s", code, stdout, stderr)
	}

	// A missing checksum file is a warning.
	if err := os.Remove(backup + ".sha256"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"verify", "--file", backup}, {"restore", "--file", backup, "--force"}} {
		code, _, stderr := p.run(args[0], args[1:]...)
		if code != exitOK || !strings.Contains(stderr, "no checksum file") {
			t.Errorf("%v: exit %d\n%s", args, code, stderr)
		}
	}
}

// fakeMySQL puts stand-ins for the client programs first in PATH.
func fakeMySQL(t *testing.T, mysqldump string) project {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts")
	}
	dir := t.TempDir()
	scripts := map[string]string{
		"mysql": `case "$*" in
*VERSION*) echo 8.4.0 ;;
*GRANTS*) printf 'GRANT SELECT, SHOW_ROUTINE ON *.* TO x\nGRANT TRIGGER ON *.* TO x\n' ;;
esac`,
		"mysqldump": mysqldump,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := filepath.Join(dir, "c.yaml")
	os.WriteFile(cfg, []byte("database: {type: mysql, name: shop}\nstorage: {path: backups}\n"), 0o600)
	return project{t, cfg}
}

// The dump is compressed while the program writes it, so a program that fails
// part way must not leave a backup.
func TestDumpFailsPartWay(t *testing.T) {
	cases := map[string]struct{ script, want string }{
		"error exit":            {"echo 'CREATE TABLE half'; echo 'lost connection' >&2; exit 2", "lost connection"},
		"killed":                {"echo 'CREATE TABLE half'; kill -9 $$", "mysqldump failed"},
		"exit 0 but incomplete": {"echo 'CREATE TABLE half'", "not a complete mysqldump file"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := fakeMySQL(t, c.script)
			p.fail(c.want, "backup")
			if left := p.backups(); len(left) != 0 {
				t.Errorf("left %v", left)
			}
		})
	}
}

func TestDumpIsCompressed(t *testing.T) {
	p := fakeMySQL(t, "echo 'CREATE TABLE t (x int);'; echo '-- Dump completed on now'")
	backup := p.succeed("backup")
	if !strings.HasSuffix(backup, ".sql.zst") {
		t.Fatalf("backup file %q", backup)
	}
	r, err := backupfile.Open(backup)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	plain := filepath.Join(t.TempDir(), "old.sql")
	os.WriteFile(plain, nil, 0o600)
	if err := backupfile.Unpack(context.Background(), backup, plain); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(plain)
	if !strings.HasPrefix(string(data), "CREATE TABLE") {
		t.Errorf("contents %q", data)
	}
	// A dump made before compression was added is still accepted.
	p.succeed("verify", "--file", plain)
}
