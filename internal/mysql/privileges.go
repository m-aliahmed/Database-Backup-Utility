package mysql

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
)

// grants is what SHOW GRANTS reports for one database.
type grants struct {
	global   []string
	database []string
}

var grantLine = regexp.MustCompile("^GRANT (.+) ON (\\*|`(.+)`)\\.\\* TO ")

func parseGrants(output, database string) grants {
	var g grants
	for line := range strings.Lines(output) {
		m := grantLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		privileges := strings.Split(strings.TrimSuffix(m[1], " PRIVILEGES"), ",")
		for i := range privileges {
			privileges[i] = strings.TrimSpace(privileges[i])
		}
		switch {
		case m[2] == "*":
			g.global = append(g.global, privileges...)
		case matchesPattern(m[3], database):
			g.database = append(g.database, privileges...)
		}
	}
	return g
}

// matchesPattern applies the wildcards MySQL allows in a database-level grant.
func matchesPattern(pattern, name string) bool {
	var expr strings.Builder
	escaped := false
	for _, r := range pattern {
		switch {
		case !escaped && r == '\\':
			escaped = true
			continue
		case !escaped && r == '%':
			expr.WriteString(".*")
		case !escaped && r == '_':
			expr.WriteString(".")
		default:
			expr.WriteString(regexp.QuoteMeta(string(r)))
		}
		escaped = false
	}
	matched, err := regexp.MatchString("^"+expr.String()+"$", name)
	return err == nil && matched
}

func (g grants) hasGlobal(names ...string) bool {
	return slices.ContainsFunc(append(names, "ALL"), func(n string) bool { return slices.Contains(g.global, n) })
}

func (g grants) has(name string) bool {
	return g.hasGlobal(name) || slices.Contains(g.database, name) || slices.Contains(g.database, "ALL")
}

// checkBackupPrivileges rejects a user for whom mysqldump would exit 0 and
// silently leave out triggers, procedures or functions. Missing SHOW VIEW or
// EVENT makes mysqldump fail by itself.
func (db DB) checkBackupPrivileges(ctx context.Context) error {
	out, err := db.query(ctx, db.Name, "SHOW GRANTS")
	if err != nil {
		return err
	}
	g := parseGrants(out, db.Name)

	var missing []string
	if !g.has("TRIGGER") {
		missing = append(missing, "TRIGGER on the database (triggers would be left out)")
	}
	// ALL ON *.* does not include the dynamic privilege SHOW_ROUTINE, but it
	// includes SELECT, which is enough.
	if !g.hasGlobal("SHOW_ROUTINE", "SELECT") {
		missing = append(missing, "SHOW_ROUTINE ON *.* (procedures and functions would be left out)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("the backup would be incomplete; grant the user: %s", strings.Join(missing, "; "))
	}
	return nil
}

// objects is what a dump creates that needs more than rights on the database.
type objects struct {
	definers []string // as user@host
	// triggerOrFunction needs SUPER on a server with binary logging.
	triggerOrFunction bool
}

var definerClause = regexp.MustCompile("DEFINER=`((?:[^`]|``)*)`@`((?:[^`]|``)*)`")

func scanDump(r io.Reader) (objects, error) {
	var found objects
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadString('\n')
		// Only statements written by mysqldump itself, never row data.
		if strings.HasPrefix(line, "/*!50003 CREATE*/") || strings.HasPrefix(line, "/*!50106 CREATE*/") ||
			strings.HasPrefix(line, "/*!50013 DEFINER=") || strings.HasPrefix(line, "CREATE DEFINER=") {
			if m := definerClause.FindStringSubmatch(line); m != nil {
				definer := strings.ReplaceAll(m[1], "``", "`") + "@" + strings.ReplaceAll(m[2], "``", "`")
				if !slices.Contains(found.definers, definer) {
					found.definers = append(found.definers, definer)
				}
				if strings.Contains(line, " TRIGGER ") || strings.Contains(line, " FUNCTION ") {
					found.triggerOrFunction = true
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return found, nil
		}
		if err != nil {
			return found, err
		}
	}
}

// checkRestorePrivileges finds, before anything is changed, the permission
// errors that would otherwise stop the restore half way.
func (db DB) checkRestorePrivileges(ctx context.Context, file, target string) error {
	f, err := backupfile.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	found, err := scanDump(backupfile.WithContext(ctx, f))
	if err != nil {
		return fmt.Errorf("backup file: %w", err)
	}
	if len(found.definers) == 0 {
		return nil
	}

	server, err := db.query(ctx, target, "SELECT CURRENT_USER(), @@log_bin, @@log_bin_trust_function_creators")
	if err != nil {
		return err
	}
	fields := strings.Split(server, "\t")
	if len(fields) != 3 {
		return fmt.Errorf("unexpected reply from the server: %q", server)
	}
	user, logBin, trusted := fields[0], fields[1] == "1", fields[2] == "1"

	out, err := db.query(ctx, target, "SHOW GRANTS")
	if err != nil {
		return err
	}
	g := parseGrants(out, target)

	if found.triggerOrFunction && logBin && !trusted && !g.hasGlobal("SUPER") {
		return errors.New("the backup has triggers or functions, and this server has binary logging on: " +
			"restore with a user that has SUPER, or set log_bin_trust_function_creators=1 on the server. Nothing was changed")
	}
	others := slices.DeleteFunc(found.definers, func(d string) bool { return d == user })
	if len(others) > 0 && !g.hasGlobal("SUPER", "SET_ANY_DEFINER") {
		return fmt.Errorf("the backup has objects defined by %s: restore with that user, or with one that has SET_ANY_DEFINER. Nothing was changed",
			strings.Join(others, ", "))
	}
	return nil
}
