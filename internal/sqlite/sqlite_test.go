package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
)

var ctx = context.Background()

func openRW(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := open(path, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func newDB(t *testing.T, path, journalMode string, rows int) *sql.DB {
	t.Helper()
	db := openRW(t, path)
	mustExec(t, db, "PRAGMA journal_mode="+journalMode)
	mustExec(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT, b BLOB, r REAL)")
	for i := range rows {
		mustExec(t, db, "INSERT INTO t(v,b,r) VALUES(?,?,?)", fmt.Sprintf("row %d ünïcode", i), []byte{0, byte(i), 255}, float64(i)/3)
	}
	return db
}

func dump(t *testing.T, path string) string {
	t.Helper()
	db := openRW(t, path)
	rows, err := db.Query("SELECT id, quote(v), quote(b), quote(r) FROM t ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var id, v, b, r string
		if err := rows.Scan(&id, &v, &b, &r); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&out, id, v, b, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func wantError(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), contains) {
		t.Fatalf("error = %v, want one containing %q", err, contains)
	}
}

func assertNoPartials(t *testing.T, dir string) {
	t.Helper()
	left, _ := filepath.Glob(filepath.Join(dir, "*.partial*"))
	if len(left) > 0 {
		t.Fatalf("partial files left behind: %v", left)
	}
}

func TestRoundTrip(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			// "?" and "#" would be read as URI syntax if not escaped.
			dir := filepath.Join(t.TempDir(), "a ?b#c%20")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(dir, "app.db")
			db := newDB(t, src, mode, 500)
			want := dump(t, src)

			backup, err := Backup(ctx, src, filepath.Join(dir, "backups"))
			if err != nil {
				t.Fatal(err)
			}
			assertNoPartials(t, filepath.Dir(backup))
			info, err := os.Stat(backup)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("backup mode = %v, want 0600", info.Mode().Perm())
			}

			restored := filepath.Join(dir, "restored.db")
			if err := Restore(ctx, backup, restored, false); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, restored); got != want {
				t.Error("data restored to a new path differs")
			}

			mustExec(t, db, "DELETE FROM t WHERE id > 10")
			wantError(t, Restore(ctx, backup, src, false), "--force")
			if err := Restore(ctx, backup, src, true); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, src); got != want {
				t.Error("data restored over the source differs")
			}
			// The connection that was open before the restore sees the new data.
			var n int
			if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil || n != 500 {
				t.Errorf("open connection sees %d rows, err %v", n, err)
			}
			var after string
			if err := db.QueryRow("PRAGMA journal_mode").Scan(&after); err != nil || after != mode {
				t.Errorf("journal mode after restore = %q (err %v), want %q", after, err, mode)
			}
		})
	}
}

func TestBackupWhileWriting(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "app.db")
			db := openRW(t, src)
			mustExec(t, db, "PRAGMA journal_mode="+mode)
			mustExec(t, db, "CREATE TABLE a(n INTEGER)")
			mustExec(t, db, "CREATE TABLE b(n INTEGER)")
			mustExec(t, db, "CREATE TABLE pad(x BLOB)")
			mustExec(t, db, "INSERT INTO pad VALUES(zeroblob(20000000))")

			// Every transaction adds one row to both tables, so a consistent
			// snapshot always has equal counts.
			stop := make(chan struct{})
			var wg sync.WaitGroup
			var written int
			var writeErr error
			started := make(chan struct{})
			var once sync.Once
			wg.Go(func() {
				defer once.Do(func() { close(started) })
				for {
					select {
					case <-stop:
						return
					default:
					}
					tx, err := db.Begin()
					if err != nil {
						writeErr = err
						return
					}
					_, err1 := tx.Exec("INSERT INTO a VALUES(1)")
					_, err2 := tx.Exec("INSERT INTO b VALUES(1)")
					if err1 != nil || err2 != nil {
						tx.Rollback()
						writeErr = fmt.Errorf("%v %v", err1, err2)
						return
					}
					if err := tx.Commit(); err != nil {
						writeErr = err
						return
					}
					written++
					once.Do(func() { close(started) })
				}
			})
			<-started

			backup, err := Backup(ctx, src, filepath.Join(dir, "backups"))
			close(stop)
			wg.Wait()
			if err != nil {
				t.Fatal(err)
			}
			if writeErr != nil {
				t.Fatalf("writer failed during backup: %v", writeErr)
			}

			plain := filepath.Join(dir, "plain.db")
			os.WriteFile(plain, nil, 0o600)
			if err := backupfile.Unpack(ctx, backup, plain); err != nil {
				t.Fatal(err)
			}
			copyDB := openRW(t, plain)
			var a, b int
			if err := copyDB.QueryRow("SELECT (SELECT count(*) FROM a), (SELECT count(*) FROM b)").Scan(&a, &b); err != nil {
				t.Fatal(err)
			}
			if a != b || a == 0 {
				t.Errorf("backup has %d rows in a and %d in b", a, b)
			}
			t.Logf("backup holds %d of %d transactions", a, written)
		})
	}
}

func TestBackupFailures(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "app.db")
	newDB(t, src, "delete", 5)

	missing := filepath.Join(dir, "missing.db")
	_, err := Backup(ctx, missing, dir)
	wantError(t, err, "no such file")
	if _, err := os.Stat(missing); err == nil {
		t.Error("backup of a missing database created it")
	}

	empty := filepath.Join(dir, "empty.db")
	os.WriteFile(empty, nil, 0o600)
	_, err = Backup(ctx, empty, dir)
	wantError(t, err, "not a SQLite database")

	locked := filepath.Join(dir, "locked")
	os.Mkdir(locked, 0o500)
	if os.Geteuid() != 0 {
		_, err = Backup(ctx, src, locked)
		wantError(t, err, "permission denied")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	out := filepath.Join(dir, "cancelled")
	if _, err := Backup(cancelled, src, out); err == nil {
		t.Error("cancelled backup succeeded")
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("cancelled backup left %v", entries)
	}
}

func TestRestoreFailures(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "app.db")
	db := newDB(t, src, "delete", 2000)
	backup, err := Backup(ctx, src, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	want := dump(t, src)
	if err := Verify(ctx, backup); err != nil {
		t.Fatal(err)
	}

	// Backups made before compression are plain database files.
	plain := filepath.Join(dir, "plain.db")
	os.WriteFile(plain, nil, 0o600)
	if err := backupfile.Unpack(ctx, backup, plain); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "from-old.db")
	if err := Restore(ctx, plain, old, false); err != nil || dump(t, old) != want {
		t.Fatalf("restore of an uncompressed backup to a new path: %v", err)
	}
	if err := Restore(ctx, plain, old, true); err != nil || dump(t, old) != want {
		t.Fatalf("restore of an uncompressed backup over a database: %v", err)
	}
	database, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}

	damaged := map[string][]byte{
		"plain, header only":     database[:100],
		"plain, half":            database[:len(database)/2],
		"plain, one page short":  database[:len(database)-4096],
		"plain, cut within page": database[:len(database)-100],
		"empty":                  nil,
		"compressed, half":       data[:len(data)/2],
		"compressed, short":      data[:len(data)-1],
		"not sqlite":             []byte("hello"),
	}
	for name, content := range damaged {
		t.Run(name, func(t *testing.T) {
			bad := filepath.Join(dir, "bad.db")
			if err := os.WriteFile(bad, content, 0o600); err != nil {
				t.Fatal(err)
			}
			fresh := filepath.Join(dir, "fresh.db")
			if err := Verify(ctx, bad); err == nil {
				t.Error("verify succeeded")
			}
			if err := Restore(ctx, bad, fresh, false); err == nil {
				t.Error("restore to a new path succeeded")
			}
			if _, err := os.Stat(fresh); err == nil {
				t.Error("target was created")
			}
			if err := Restore(ctx, bad, src, true); err == nil {
				t.Error("restore over the database succeeded")
			}
			if dump(t, src) != want {
				t.Error("target was modified")
			}
		})
	}

	t.Run("same file", func(t *testing.T) {
		wantError(t, Restore(ctx, src, src, true), "same file")
	})

	t.Run("leftover wal", func(t *testing.T) {
		gone := filepath.Join(dir, "gone.db")
		os.WriteFile(gone+"-wal", []byte("x"), 0o600)
		wantError(t, Restore(ctx, backup, gone, false), "-wal")
	})

	t.Run("target locked", func(t *testing.T) {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec("DELETE FROM t"); err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithCancel(ctx)
		defer cancel()
		wantError(t, Restore(short, backup, src, true), "locked")
	})

	t.Run("wal page size differs", func(t *testing.T) {
		other := filepath.Join(dir, "other.db")
		o := openRW(t, other)
		mustExec(t, o, "PRAGMA page_size=8192")
		mustExec(t, o, "PRAGMA journal_mode=wal")
		mustExec(t, o, "CREATE TABLE keep(x)")
		wantError(t, Restore(ctx, backup, other, true), "page size")
	})

	assertNoPartials(t, dir)
}
