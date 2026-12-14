package mysql

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
)

// The comments mysqldump writes before each part of a dump.
const (
	tableStart = "-- Table structure for table `"
	dataStart  = "-- Dumping data for table `"
	// The first line of the closing settings.
	footerStart = "/*!40103 SET TIME_ZONE=@OLD_TIME_ZONE */;"
)

var otherStarts = []string{
	"-- Temporary view structure for view ",
	"-- Final view structure for view ",
	"-- Dumping events for database ",
	"-- Dumping routines for database ",
}

// cutter reads a dump and returns only its settings and the parts of the
// wanted tables, which include their triggers.
type cutter struct {
	source  *bufio.Reader
	wanted  []string
	found   []string // every table in the dump
	skip    bool
	inBlock bool // inside a trigger or routine, where comments are not markers
	buffer  []byte
	err     error
}

func newCutter(r io.Reader, wanted []string) *cutter {
	return &cutter{source: bufio.NewReader(r), wanted: wanted}
}

func (c *cutter) Read(p []byte) (int, error) {
	for len(c.buffer) == 0 {
		if c.err != nil {
			return 0, c.err
		}
		// Row data is always on the line of its INSERT, so a marker at the
		// start of a line cannot come from a row.
		line, err := c.source.ReadString('\n')
		c.err = err
		if c.keep(strings.TrimRight(line, "\r\n")) {
			c.buffer = []byte(line)
		}
	}
	n := copy(p, c.buffer)
	c.buffer = c.buffer[n:]
	return n, nil
}

func (c *cutter) keep(line string) bool {
	switch {
	case line == "DELIMITER ;;":
		c.inBlock = true
	case line == "DELIMITER ;":
		// Belongs to the part that opened the block.
		c.inBlock = false
	case c.inBlock:
	case strings.HasPrefix(line, tableStart), strings.HasPrefix(line, dataStart):
		name := tableOf(line)
		if !slices.Contains(c.found, name) {
			c.found = append(c.found, name)
		}
		c.skip = !slices.Contains(c.wanted, name)
	case line == footerStart:
		c.skip = false
	case slices.ContainsFunc(otherStarts, func(s string) bool { return strings.HasPrefix(line, s) }):
		c.skip = true
	}
	return !c.skip
}

// tableOf returns the name in a marker line, where backticks are doubled.
func tableOf(line string) string {
	_, name, _ := strings.Cut(line, "`")
	return strings.ReplaceAll(strings.TrimSuffix(name, "`"), "``", "`")
}

// restoreTables restores only the named tables.
func (db DB) restoreTables(ctx context.Context, file, target string, tables []string, force bool) error {
	open := func() (*cutter, func() error, error) {
		f, err := backupfile.Open(file)
		if err != nil {
			return nil, nil, err
		}
		return newCutter(backupfile.WithContext(ctx, f), tables), f.Close, nil
	}

	// Look up every name before anything is changed.
	cut, closeFile, err := open()
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, cut)
	if err = errors.Join(err, closeFile()); err != nil {
		return err
	}
	for _, t := range tables {
		if !slices.Contains(cut.found, t) {
			return fmt.Errorf("the backup has no table %q; it has: %s", t, strings.Join(cut.found, ", "))
		}
	}

	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = literal(t)
	}
	list := strings.Join(names, ", ")
	existing, err := db.query(ctx, target,
		"SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name IN ("+list+")")
	if err != nil {
		return err
	}
	if existing != "" && !force {
		return fmt.Errorf("table %s already exists in %s; use --force to replace it", strings.ReplaceAll(existing, "\n", ", "), target)
	}

	// Foreign key checks are off during the restore, so nothing stops a
	// replaced table from leaving other tables pointing at missing rows.
	linked, err := db.query(ctx, target,
		"SELECT DISTINCT table_name FROM information_schema.key_column_usage WHERE referenced_table_schema = DATABASE() "+
			"AND referenced_table_name IN ("+list+") AND NOT (table_schema = DATABASE() AND table_name IN ("+list+"))")
	if err != nil {
		return err
	}

	cut, closeFile, err = open()
	if err != nil {
		return err
	}
	err = db.checkRestorePrivileges(ctx, cut, target)
	if err = errors.Join(err, closeFile()); err != nil {
		return err
	}
	if linked != "" {
		db.Log.Warn("other tables have foreign keys to a restored table; their rows are not checked and may point to rows that no longer exist",
			"tables", strings.ReplaceAll(linked, "\n", ", "))
	}

	cut, closeFile, err = open()
	if err != nil {
		return err
	}
	defer closeFile()
	return db.load(ctx, cut, target)
}

// literal quotes a string for SQL.
func literal(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}
