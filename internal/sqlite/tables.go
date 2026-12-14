package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
)

// RestoreTables copies the named tables, with their indexes and triggers, from
// the backup into target in one transaction. A table that exists is replaced
// only when force is set. A target that does not exist is created.
func RestoreTables(ctx context.Context, backup, target string, tables []string, force bool) error {
	targetInfo, err := os.Stat(target)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("target: %w", err)
	}
	if exists {
		backupInfo, err := os.Stat(backup)
		if err != nil {
			return fmt.Errorf("backup file: %w", err)
		}
		if os.SameFile(targetInfo, backupInfo) {
			return errors.New("target and backup file are the same file")
		}
	}

	plain, cleanup, err := unpack(ctx, backup, filepath.Dir(target))
	if err != nil {
		return err
	}
	defer cleanup()
	if err := checkDatabase(ctx, plain); err != nil {
		return err
	}

	if exists {
		return copyTables(ctx, plain, target, tables, force)
	}
	return backupfile.Create(ctx, target, func(partial string) error {
		return copyTables(ctx, plain, partial, tables, force)
	})
}

type table struct {
	name         string
	withoutRowid bool
}

func copyTables(ctx context.Context, backup, target string, names []string, force bool) (err error) {
	db, err := open(target, "rw")
	if err != nil {
		return err
	}
	defer db.Close()
	// ATTACH and the transaction belong to one connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("target %s: %w", target, err)
	}
	defer conn.Close()

	source, err := uri(backup, "ro")
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "ATTACH ? AS backup", source); err != nil {
		return err
	}
	tables, err := findTables(ctx, conn, names)
	if err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("target %s: %w", target, err)
	}
	defer func() {
		if err != nil {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	for _, t := range tables {
		if err := copyTable(ctx, conn, t, force); err != nil {
			return fmt.Errorf("table %s: %w", t.name, err)
		}
	}
	if err := checkLinks(ctx, conn, tables); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

// findTables looks up every name in the backup before anything is changed.
// SQLite compares names without case.
func findTables(ctx context.Context, conn *sql.Conn, names []string) ([]table, error) {
	var tables []table
	seen := map[string]bool{}
	for _, name := range names {
		var t table
		var kind string
		err := conn.QueryRowContext(ctx,
			"SELECT name, type, wr FROM pragma_table_list WHERE schema = 'backup' AND name = ? COLLATE NOCASE AND name NOT LIKE 'sqlite~_%' ESCAPE '~'",
			name).Scan(&t.name, &kind, &t.withoutRowid)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			available, listErr := column(ctx, conn, "SELECT name FROM pragma_table_list WHERE schema = 'backup' AND type = 'table' AND name NOT LIKE 'sqlite~_%' ESCAPE '~' ORDER BY name")
			if listErr != nil {
				return nil, listErr
			}
			return nil, fmt.Errorf("the backup has no table %q; it has: %s", name, strings.Join(available, ", "))
		case err != nil:
			return nil, err
		case kind != "table":
			return nil, fmt.Errorf("%q is a %s table or view, which cannot be restored on its own", name, kind)
		}
		if !seen[t.name] {
			seen[t.name] = true
			tables = append(tables, t)
		}
	}
	return tables, nil
}

func copyTable(ctx context.Context, conn *sql.Conn, t table, force bool) error {
	var existing string
	err := conn.QueryRowContext(ctx, "SELECT type FROM main.sqlite_schema WHERE name = ? COLLATE NOCASE", t.name).Scan(&existing)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case existing != "table":
		return fmt.Errorf("the target has a %s of that name", existing)
	case !force:
		return errors.New("it already exists; use --force to replace it")
	default:
		// Also drops its indexes and triggers.
		if _, err := conn.ExecContext(ctx, "DROP TABLE main."+quote(t.name)); err != nil {
			return err
		}
	}

	create, err := column(ctx, conn, "SELECT sql FROM backup.sqlite_schema WHERE type = 'table' AND name = ?", t.name)
	if err != nil {
		return err
	}
	// Generated columns cannot be written, so the rest are named.
	columns, err := column(ctx, conn, "SELECT name FROM pragma_table_xinfo(?, 'backup') WHERE hidden = 0", t.name)
	if err != nil {
		return err
	}
	for i := range columns {
		columns[i] = quote(columns[i])
	}
	if !t.withoutRowid {
		columns = append(columns, "_rowid_")
	}
	list := strings.Join(columns, ", ")

	statements := append(create,
		fmt.Sprintf("INSERT INTO main.%[1]s (%[2]s) SELECT %[2]s FROM backup.%[1]s", quote(t.name), list))
	// Where AUTOINCREMENT continues from.
	var counted int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM backup.sqlite_schema WHERE name = 'sqlite_sequence'").Scan(&counted); err != nil {
		return err
	}
	var sequence sql.NullInt64
	if counted > 0 {
		err := conn.QueryRowContext(ctx, "SELECT seq FROM backup.sqlite_sequence WHERE name = ?", t.name).Scan(&sequence)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	// Triggers come after the rows, so that they do not fire for them.
	rest, err := column(ctx, conn,
		"SELECT sql FROM backup.sqlite_schema WHERE type IN ('index', 'trigger') AND tbl_name = ? AND sql IS NOT NULL ORDER BY type, name", t.name)
	if err != nil {
		return err
	}
	for _, statement := range append(statements, rest...) {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if sequence.Valid {
		if _, err := conn.ExecContext(ctx, "DELETE FROM main.sqlite_sequence WHERE name = ?", t.name); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO main.sqlite_sequence (name, seq) VALUES (?, ?)", t.name, sequence.Int64); err != nil {
			return err
		}
	}
	return nil
}

// checkLinks fails if a restored table is left with more broken foreign keys,
// to it or from it, than the backup itself has. The target's state before the
// restore does not count: with a table missing, every link to it is broken.
func checkLinks(ctx context.Context, conn *sql.Conn, tables []table) error {
	allowed, err := brokenLinks(ctx, conn, "backup")
	if err != nil {
		return err
	}
	broken, err := brokenLinks(ctx, conn, "main")
	if err != nil {
		return err
	}
	restored := func(name string) bool {
		return slices.ContainsFunc(tables, func(t table) bool { return strings.EqualFold(t.name, name) })
	}
	for link, count := range broken {
		if count > allowed[link] && (restored(link.child) || restored(link.parent)) {
			return fmt.Errorf("restoring would leave rows in table %s that point to missing rows in %s (foreign key); restore the linked tables together. Nothing was changed", link.child, link.parent)
		}
	}
	return nil
}

type brokenLink struct {
	child, parent string
	row           int64 // zero in a table without rowids
	key           int
}

// brokenLinks counts the rows of a schema that violate a foreign key.
func brokenLinks(ctx context.Context, conn *sql.Conn, schema string) (map[brokenLink]int, error) {
	rows, err := conn.QueryContext(ctx, "PRAGMA "+schema+".foreign_key_check")
	if err != nil {
		return nil, fmt.Errorf("foreign key check: %w", err)
	}
	defer rows.Close()
	broken := map[brokenLink]int{}
	for rows.Next() {
		var link brokenLink
		var row sql.NullInt64
		if err := rows.Scan(&link.child, &row, &link.parent, &link.key); err != nil {
			return nil, err
		}
		link.row = row.Int64
		broken[link]++
	}
	return broken, rows.Err()
}

// column returns the first column of every row.
func column(ctx context.Context, conn *sql.Conn, query string, args ...any) ([]string, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		values = append(values, v)
	}
	return values, rows.Err()
}

func quote(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
