package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/tool"
)

// entry is one line of the table of contents of a dump.
type entry struct {
	line      string
	id        int
	kind      string
	rest      string // schema, name and owner
	dependsOn []int
}

// The kinds of entry that can depend on a table. Longer names that start with
// shorter ones come first.
var tableParts = []string{
	"SEQUENCE OWNED BY", "SEQUENCE SET", "SEQUENCE", "TABLE ATTACH", "TABLE DATA", "TABLE",
	"DEFAULT", "CHECK CONSTRAINT", "FK CONSTRAINT", "CONSTRAINT", "INDEX ATTACH", "INDEX",
	"TRIGGER", "VIEW", "COMMENT", "ACL", "ROW SECURITY", "POLICY", "STATISTICS", "RULE",
}

var (
	entryLine      = regexp.MustCompile(`^(\d+); \d+ \d+ (.*)$`)
	dependencyLine = regexp.MustCompile(`^;\s+depends on: ([\d ]+)$`)
)

// parseList reads the output of pg_restore --list --verbose.
func parseList(output string) []entry {
	var entries []entry
	for line := range strings.Lines(output) {
		line = strings.TrimRight(line, "\r\n")
		if m := dependencyLine.FindStringSubmatch(line); m != nil && len(entries) > 0 {
			for field := range strings.FieldsSeq(m[1]) {
				if id, err := strconv.Atoi(field); err == nil {
					last := &entries[len(entries)-1]
					last.dependsOn = append(last.dependsOn, id)
				}
			}
			continue
		}
		m := entryLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		e := entry{line: line, id: id}
		for _, kind := range tableParts {
			if rest, ok := strings.CutPrefix(m[2], kind+" "); ok {
				e.kind, e.rest = kind, rest
				break
			}
		}
		entries = append(entries, e)
	}
	return entries
}

type tableName struct{ schema, name string }

func (t tableName) String() string { return t.schema + "." + t.name }

// parseTableName reads "table" or "schema.table".
func parseTableName(s string) tableName {
	if schema, name, ok := strings.Cut(s, "."); ok {
		return tableName{schema, name}
	}
	return tableName{"public", s}
}

// matches reports whether the entry's text is "schema name owner".
func (e entry) matches(t tableName) bool {
	rest, ok := strings.CutPrefix(e.rest, t.schema+" "+t.name+" ")
	return ok && rest != "" && !strings.Contains(rest, " ")
}

// selectEntries returns the entries for the tables and everything that depends
// on them. A view over one of them, and a foreign key in another table that
// points to one of them, are included only if the view or that table is in the
// target: they are dropped and created again, which for a foreign key also
// checks its rows.
// view returns the schema and name of a VIEW entry. Only the owner, which is
// last, is assumed to have no spaces.
func (e entry) view() (schema, name string) {
	i := strings.LastIndex(e.rest, " ")
	schema, name, _ = strings.Cut(e.rest[:max(i, 0)], " ")
	return schema, name
}

func selectEntries(entries []entry, tables []tableName, inTarget func(schemaAndName string) bool) ([]entry, error) {
	selected := map[int]bool{}
	var available []string
	for _, e := range entries {
		if e.kind == "TABLE" {
			fields := strings.Fields(e.rest)
			if len(fields) >= 3 {
				available = append(available, fields[0]+"."+strings.Join(fields[1:len(fields)-1], " "))
			}
		}
	}
	for _, t := range tables {
		i := slices.IndexFunc(entries, func(e entry) bool { return e.kind == "TABLE" && e.matches(t) })
		if i < 0 {
			return nil, fmt.Errorf("the backup has no table %q; it has: %s", t, strings.Join(available, ", "))
		}
		selected[entries[i].id] = true
	}

	for added := true; added; {
		added = false
		for _, e := range entries {
			if selected[e.id] || e.kind == "" || !slices.ContainsFunc(e.dependsOn, func(id int) bool { return selected[id] }) {
				continue
			}
			switch e.kind {
			case "TABLE":
				// Another table that inherits from this one.
				continue
			case "TABLE ATTACH":
				return nil, errors.New("restoring a partitioned table on its own is not supported")
			case "VIEW":
				if schema, name := e.view(); !inTarget(schema + " " + name) {
					continue
				}
			case "FK CONSTRAINT":
				own := slices.ContainsFunc(tables, func(t tableName) bool {
					return strings.HasPrefix(e.rest, t.schema+" "+t.name+" ")
				})
				if fields := strings.Fields(e.rest); !own && (len(fields) < 2 || !inTarget(fields[0]+" "+fields[1])) {
					continue
				}
			}
			selected[e.id] = true
			added = true
		}
	}

	var result []entry
	for _, e := range entries {
		if selected[e.id] {
			result = append(result, e)
		}
	}
	return result, nil
}

// restoreTables restores only the named tables, in one transaction.
func (db DB) restoreTables(ctx context.Context, file, target string, opts RestoreOptions) error {
	listing, err := tool.Command{Name: "pg_restore", Args: []string{"--list", "--verbose", file}, Quiet: true}.Output(ctx, db.Log)
	if err != nil {
		return err
	}
	// Every table of the target, as "schema name".
	out, err := db.command("psql", target, "--no-password", "--no-psqlrc", "--tuples-only", "--no-align", "--set=ON_ERROR_STOP=1",
		"--command=SELECT n.nspname || ' ' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p', 'v')",
	).Output(ctx, db.Log)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for line := range strings.Lines(out) {
		existing[strings.TrimRight(line, "\r\n")] = true
	}

	var tables []tableName
	for _, name := range opts.Tables {
		tables = append(tables, parseTableName(name))
	}
	entries, err := selectEntries(parseList(listing), tables, func(t string) bool { return existing[t] })
	if err != nil {
		return err
	}
	replacing := false
	for _, t := range tables {
		if existing[t.schema+" "+t.name] {
			if !opts.Force {
				return fmt.Errorf("table %s already exists; use --force to replace it", t)
			}
			replacing = true
		}
	}

	// The dump's SQL is written out completely before any of it runs, next to
	// the backup because it holds the tables' rows uncompressed.
	list, removeList, err := backupfile.Temp(filepath.Dir(file), filepath.Base(file))
	if err != nil {
		return err
	}
	defer removeList()
	script, removeScript, err := backupfile.Temp(filepath.Dir(file), filepath.Base(file))
	if err != nil {
		return err
	}
	defer removeScript()

	var contents strings.Builder
	for _, e := range entries {
		fmt.Fprintln(&contents, e.line)
	}
	if err := os.WriteFile(list, []byte(contents.String()), 0o600); err != nil {
		return err
	}
	args := []string{"--use-list=" + list, "--file=" + script}
	if opts.NoOwner {
		args = append(args, "--no-owner", "--no-privileges")
	}
	if _, err := (tool.Command{Name: "pg_restore", Args: append(args, file)}).Output(ctx, db.Log); err != nil {
		return err
	}

	psql := []string{"--no-password", "--no-psqlrc", "--quiet", "--single-transaction", "--set=ON_ERROR_STOP=1"}
	if replacing {
		psql = append(psql, "--command="+dropStatements(entries, tables))
	}
	_, err = db.command("psql", target, append(psql, "--file="+script)...).Output(ctx, db.Log)
	return err
}

// dropStatements removes what is about to be restored. pg_restore --clean is
// not used because it fails when the table in the target differs, for example
// when it has lost a column. Without CASCADE, anything else that depends on a
// table stops the restore.
func dropStatements(entries []entry, tables []tableName) string {
	var statements, views []string
	for _, e := range entries {
		if e.kind == "VIEW" {
			schema, name := e.view()
			views = append(views, quote(schema)+"."+quote(name))
		}
		// Foreign keys of other tables are in the dump, which adds them again.
		fields := strings.Fields(e.rest)
		if e.kind != "FK CONSTRAINT" || len(fields) != 4 || slices.Contains(tables, tableName{fields[0], fields[1]}) {
			continue
		}
		statements = append(statements, fmt.Sprintf("ALTER TABLE %s.%s DROP CONSTRAINT IF EXISTS %s",
			quote(fields[0]), quote(fields[1]), quote(fields[2])))
	}
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = quote(t.schema) + "." + quote(t.name)
	}
	// Views go first, in one statement so that their order does not matter.
	if len(views) > 0 {
		statements = append(statements, "DROP VIEW IF EXISTS "+strings.Join(views, ", "))
	}
	statements = append(statements, "DROP TABLE IF EXISTS "+strings.Join(names, ", "))
	return strings.Join(statements, "; ")
}

func quote(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}
