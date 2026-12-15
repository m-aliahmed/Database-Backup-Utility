package mysql

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/tool"
)

// Incremental backups are logical. A full backup is a dump plus the place in
// the server's binary log where the dump was taken. An incremental or
// differential backup is the changes to the database from that place on, as
// SQL made by mysqlbinlog. Restoring loads the dump and replays the changes.
//
// An archive holds meta first, then dump.sql (full) or changes.sql.

const (
	metaFile    = "dbbackup_meta"
	dumpFile    = "dump.sql"
	changesFile = "changes.sql"
)

// Position is a place in the binary log.
type Position struct {
	File string `json:"file"`
	Pos  int64  `json:"pos"`
}

// Meta is what an archive says about itself. A full backup starts and ends where
// its dump was taken.
type Meta struct {
	Database   string   `json:"database"`
	ServerUUID string   `json:"server_uuid"`
	Start      Position `json:"start"`
	End        Position `json:"end"`
}

// ReadParent reads from an archive made by BackupChain what is needed to build
// on it. It reads only the start of the archive.
func ReadParent(r io.Reader) (*Meta, error) {
	files, err := backupfile.ReadFirst(r, metaFile)
	if err != nil {
		return nil, err
	}
	return parseMeta(files[0])
}

func parseMeta(data []byte) (*Meta, error) {
	var m Meta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("reading %s: %w", metaFile, err)
	}
	if m.ServerUUID == "" || m.End.File == "" || m.Start.File == "" {
		return nil, fmt.Errorf("%s is incomplete", metaFile)
	}
	return &m, nil
}

// ErrChainBroken means the changes since the parent backup cannot be had, so a
// full backup is needed.
var ErrChainBroken = errors.New("the server cannot give the changes since the earlier backup")

// checkChains reports what the server or the user still lacks for incremental
// backups.
func (db DB) checkChains(ctx context.Context) error {
	out, err := db.query(ctx, db.Name, "SELECT @@version, @@log_bin, @@binlog_format, @@gtid_mode")
	if err != nil {
		return err
	}
	fields := strings.Split(out, "\t")
	if len(fields) != 4 {
		return fmt.Errorf("unexpected reply from the server: %q", out)
	}
	version, logBin, format, gtid := fields[0], fields[1], fields[2], fields[3]
	var major, minor int
	fmt.Sscanf(version, "%d.%d", &major, &minor)
	switch {
	case strings.Contains(version, "MariaDB") || major < 8 || major == 8 && minor < 4:
		return fmt.Errorf("incremental backups need MySQL 8.4 or later, not %s", version)
	case logBin != "1":
		return errors.New("incremental backups need binary logging on the server (log_bin)")
	case format != "ROW":
		return fmt.Errorf("incremental backups need binlog_format = ROW on the server, not %s", format)
	case gtid != "OFF":
		return errors.New("incremental backups do not support gtid_mode = " + gtid)
	}
	if _, err := exec.LookPath("mysqlbinlog"); err != nil {
		return errors.New("incremental backups need mysqlbinlog in PATH (package mysql-server-core on Debian and Ubuntu)")
	}

	grantsOut, err := db.query(ctx, db.Name, "SHOW GRANTS")
	if err != nil {
		return err
	}
	g := parseGrants(grantsOut, db.Name)
	var missing []string
	if !g.hasGlobal("RELOAD", "FLUSH_TABLES") {
		missing = append(missing, "RELOAD or FLUSH_TABLES")
	}
	if !g.hasGlobal("REPLICATION CLIENT", "SUPER") {
		missing = append(missing, "REPLICATION CLIENT")
	}
	if !g.hasGlobal("REPLICATION SLAVE") {
		missing = append(missing, "REPLICATION SLAVE")
	}
	if len(missing) > 0 {
		return fmt.Errorf("incremental backups need these privileges ON *.* for the user: %s", strings.Join(missing, ", "))
	}
	return nil
}

// BackupChain writes an archive into dir and returns its path. Without parent
// it holds a dump, and otherwise the changes since the end of the parent.
// extension ends the file's name.
func (db DB) BackupChain(ctx context.Context, dir, extension string, parent *Meta) (string, error) {
	if err := db.checkBackupPrivileges(ctx); err != nil {
		return "", err
	}
	uuid, err := db.query(ctx, db.Name, "SELECT @@server_uuid")
	if err != nil {
		return "", err
	}
	// A server rebuilt from a backup has other logs under the same names.
	if parent != nil && parent.ServerUUID != uuid {
		return "", fmt.Errorf("%w: this is another server than the one of the earlier backup", ErrChainBroken)
	}
	dst, err := backupfile.Name(dir, db.Name, extension)
	if err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(dir, filepath.Base(dst)+".*.partial")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)

	m := Meta{Database: db.Name, ServerUUID: uuid}
	if parent == nil {
		if m.Start, err = db.dumpWithPosition(ctx, filepath.Join(work, dumpFile)); err != nil {
			return "", err
		}
		m.End = m.Start
	} else {
		m.Start = parent.End
		if m.End, err = db.changes(ctx, filepath.Join(work, changesFile), m.Start); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(work, metaFile), data, 0o600); err != nil {
		return "", err
	}
	err = backupfile.CreateBackup(ctx, dst, func(partial string) error {
		if err := backupfile.WriteArchive(ctx, partial, work, metaFile); err != nil {
			return err
		}
		return backupfile.ReadArchive(ctx, partial, "")
	})
	if err != nil {
		return "", err
	}
	return dst, nil
}

var sourcePosition = regexp.MustCompile(`SOURCE_LOG_FILE='([^']+)', SOURCE_LOG_POS=(\d+)`)

// dumpWithPosition writes a dump to path and returns where in the binary log it
// was taken. mysqldump reads the position in the same snapshot as the data.
func (db DB) dumpWithPosition(ctx context.Context, path string) (Position, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Position{}, err
	}
	err = db.dumpTo(ctx, f, "--source-data=2")
	if err = errors.Join(err, f.Close()); err != nil {
		return Position{}, err
	}

	in, err := os.Open(path)
	if err != nil {
		return Position{}, err
	}
	defer in.Close()
	if err := checkEnd(ctx, path, in); err != nil {
		return Position{}, err
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return Position{}, err
	}
	// The line is among the first of the dump.
	scanner := bufio.NewScanner(in)
	scanner.Buffer(nil, 1<<20)
	for i := 0; i < 200 && scanner.Scan(); i++ {
		if m := sourcePosition.FindStringSubmatch(scanner.Text()); m != nil {
			pos, err := strconv.ParseInt(m[2], 10, 64)
			return Position{File: m[1], Pos: pos}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return Position{}, err
	}
	return Position{}, errors.New("the dump does not say where in the binary log it was taken")
}

type binaryLog struct {
	name string
	size int64
}

func (db DB) binaryLogs(ctx context.Context) ([]binaryLog, error) {
	out, err := db.query(ctx, db.Name, "SHOW BINARY LOGS")
	if err != nil {
		return nil, err
	}
	var logs []binaryLog
	for line := range strings.Lines(out) {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < 2 {
			return nil, fmt.Errorf("unexpected reply from the server: %q", line)
		}
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return nil, err
		}
		logs = append(logs, binaryLog{fields[0], size})
	}
	return logs, nil
}

// changes writes the changes to the database from start up to now into the file
// at path, and returns where they end.
func (db DB) changes(ctx context.Context, path string, start Position) (Position, error) {
	// The end is read before the list of logs, which can only have grown since.
	out, err := db.query(ctx, db.Name, "SHOW BINARY LOG STATUS")
	if err != nil {
		return Position{}, err
	}
	fields := strings.Split(out, "\t")
	if len(fields) < 2 {
		return Position{}, fmt.Errorf("unexpected reply from the server: %q", out)
	}
	end := Position{File: fields[0]}
	if end.Pos, err = strconv.ParseInt(fields[1], 10, 64); err != nil {
		return Position{}, err
	}
	logs, err := db.binaryLogs(ctx)
	if err != nil {
		return Position{}, err
	}

	first := slices.IndexFunc(logs, func(l binaryLog) bool { return l.name == start.File })
	last := slices.IndexFunc(logs, func(l binaryLog) bool { return l.name == end.File })
	switch {
	case first < 0:
		return Position{}, fmt.Errorf("%w: the binary log %s has been deleted", ErrChainBroken, start.File)
	case logs[first].size < start.Pos:
		return Position{}, fmt.Errorf("%w: the binary log %s is shorter than when the earlier backup was taken, so the logs were reset", ErrChainBroken, start.File)
	case last < first || last == first && end.Pos < start.Pos:
		return Position{}, fmt.Errorf("%w: the server's binary log is behind the earlier backup, so the logs were reset", ErrChainBroken)
	}

	if end == start {
		return end, os.WriteFile(path, nil, 0o600)
	}
	names := make([]string, 0, last-first+1)
	for _, l := range logs[first : last+1] {
		names = append(names, l.name)
	}
	kept, err := db.binlog(ctx, path, names, start.Pos, end.Pos, "--database="+db.Name)
	if err != nil {
		return Position{}, err
	}
	// --database drops a statement that names the database but runs without it
	// as the default one, such as CREATE TABLE shop.t from a session with no
	// USE. Look at what the server wrote without the filter.
	all, err := db.binlog(ctx, "", names, start.Pos, end.Pos)
	if err != nil {
		return Position{}, err
	}
	for key := range all {
		if !kept[key] {
			return Position{}, fmt.Errorf("%w: a statement in %s names the database but would be left out of the changes", ErrChainBroken, key.describe(names))
		}
	}
	return end, nil
}

type eventKey struct {
	file int
	pos  string
}

func (k eventKey) describe(names []string) string {
	if k.file >= 0 && k.file < len(names) {
		return fmt.Sprintf("%s at position %s", names[k.file], k.pos)
	}
	return "position " + k.pos
}

// binlog reads the logs from start in the first to end in the last. It writes
// the text to the file at path, unless that is empty, and returns the statements
// in it, not row changes, that name the database.
func (db DB) binlog(ctx context.Context, path string, names []string, start, end int64, extra ...string) (map[eventKey]bool, error) {
	scan := newMentionScanner(db.Name)
	var f *os.File
	if path != "" {
		var err error
		if f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err != nil {
			return nil, err
		}
		scan.out = f
	}
	err := db.with(func(args []string) error {
		args = append(args, "--read-from-remote-server",
			"--start-position="+strconv.FormatInt(start, 10), "--stop-position="+strconv.FormatInt(end, 10))
		args = append(args, extra...)
		args = append(args, names...)
		// mysqlbinlog warns that --database may cut transactions, which is meant.
		_, err := tool.Command{Name: "mysqlbinlog", Args: args, Stdout: scan, Quiet: true}.Output(ctx, db.Log)
		return err
	})
	if f != nil {
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		return nil, err
	}
	scan.flush()
	return scan.found, nil
}

// mentionScanner reads the text mysqlbinlog writes, line by line, and notes the
// events that are statements naming the database. Row changes are base64 and
// carry the database name, so --database handles them.
type mentionScanner struct {
	name  *regexp.Regexp
	out   io.Writer
	found map[eventKey]bool

	partial []byte
	// file counts the logs read so far, from 0. Each log starts with an event at
	// position 4, except the first when reading starts later.
	file    int
	begun   bool
	current eventKey
	rows    bool
}

func newMentionScanner(database string) *mentionScanner {
	const notName = `[^A-Za-z0-9_$]`
	return &mentionScanner{
		name:  regexp.MustCompile(`(?i)(?:^|` + notName + `)` + regexp.QuoteMeta(database) + `(?:$|` + notName + `)`),
		found: map[eventKey]bool{},
	}
}

func (s *mentionScanner) Write(p []byte) (int, error) {
	if s.out != nil {
		if _, err := s.out.Write(p); err != nil {
			return 0, err
		}
	}
	data := p
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			s.partial = append(s.partial, data...)
			return len(p), nil
		}
		s.line(string(append(s.partial, data[:i]...)))
		s.partial = s.partial[:0]
		data = data[i+1:]
	}
}

func (s *mentionScanner) flush() {
	if len(s.partial) > 0 {
		s.line(string(s.partial))
	}
}

func (s *mentionScanner) line(line string) {
	switch {
	case strings.HasPrefix(line, "# at "):
		pos := strings.TrimPrefix(line, "# at ")
		switch {
		case !s.begun:
			s.begun = true
		case pos == "4":
			s.file++
		}
		s.current, s.rows = eventKey{s.file, pos}, false
	case strings.HasPrefix(line, "BINLOG '"):
		s.rows = true
	case strings.HasPrefix(line, "#") || s.rows:
	case s.name.MatchString(line):
		s.found[s.current] = true
	}
}

// RestoreChain loads the dump of the full backup, the first of the archives, into
// the database called target and replays the changes of the others in order.
// Changes carry the name of their database, so with more than one archive the
// target must be the database they were taken from. MySQL cannot roll back, so
// a failure part way leaves the database half restored.
func (db DB) RestoreChain(ctx context.Context, files []string, target string, force bool) error {
	work, err := os.MkdirTemp("", "dbbackup-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	var parts []string
	var metas []*Meta
	for i, file := range files {
		part := filepath.Join(work, strconv.Itoa(i))
		if err := os.Mkdir(part, 0o700); err != nil {
			return err
		}
		if err := backupfile.ReadArchive(ctx, file, part); err != nil {
			return fmt.Errorf("unpacking %s: %w", filepath.Base(file), err)
		}
		data, err := os.ReadFile(filepath.Join(part, metaFile))
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
		m, err := parseMeta(data)
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
		parts, metas = append(parts, part), append(metas, m)
	}

	// Everything is checked before anything is changed.
	if len(files) == 0 {
		return errors.New("no backups to restore")
	}
	if _, err := os.Stat(filepath.Join(parts[0], dumpFile)); err != nil {
		return fmt.Errorf("%s is not a full backup: %w", filepath.Base(files[0]), err)
	}
	for i := 1; i < len(metas); i++ {
		name := filepath.Base(files[i])
		switch {
		case metas[i].ServerUUID != metas[0].ServerUUID || metas[i].Database != metas[0].Database:
			return fmt.Errorf("%s was taken from another server or database than the full backup", name)
		case metas[i].Start != metas[i-1].End:
			return fmt.Errorf("%s does not continue where %s ends", name, filepath.Base(files[i-1]))
		}
	}
	if len(files) > 1 {
		if target != metas[0].Database {
			return fmt.Errorf("the changes in incremental and differential backups name the database %s, so they can only be restored into it: use --target %s, or restore the full backup alone",
				metas[0].Database, metas[0].Database)
		}
		if err := db.checkReplayPrivileges(ctx, target); err != nil {
			return err
		}
		// Procedures, triggers and the like are replayed with their definers.
		for i := 1; i < len(parts); i++ {
			f, err := os.Open(filepath.Join(parts[i], changesFile))
			if err != nil {
				return fmt.Errorf("%s: %w", filepath.Base(files[i]), err)
			}
			err = db.checkRestorePrivileges(ctx, f, target)
			if err = errors.Join(err, f.Close()); err != nil {
				return fmt.Errorf("%s: %w", filepath.Base(files[i]), err)
			}
		}
	}

	dump := func() (io.ReadCloser, error) { return os.Open(filepath.Join(parts[0], dumpFile)) }
	f, err := dump()
	if err != nil {
		return err
	}
	err = checkEnd(ctx, files[0], f)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := db.restoreDump(ctx, dump, target, force); err != nil {
		return err
	}

	for i := 1; i < len(parts); i++ {
		started := time.Now()
		f, err := os.Open(filepath.Join(parts[i], changesFile))
		if err != nil {
			return fmt.Errorf("%s: %w (the database %s is partly restored)", filepath.Base(files[i]), err, target)
		}
		err = db.load(ctx, f, target)
		if err = errors.Join(err, f.Close()); err != nil {
			return fmt.Errorf("replaying %s: %w", filepath.Base(files[i]), err)
		}
		db.Log.Info("replayed", "backup", filepath.Base(files[i]), "duration", time.Since(started).Round(time.Millisecond))
	}
	return nil
}

// checkReplayPrivileges finds out before anything is changed whether the user
// may run the BINLOG statements that carry row changes.
func (db DB) checkReplayPrivileges(ctx context.Context, target string) error {
	out, err := db.query(ctx, target, "SHOW GRANTS")
	if err != nil {
		return err
	}
	g := parseGrants(out, target)
	if g.hasGlobal("SUPER", "REPLICATION_APPLIER") || g.hasGlobal("BINLOG_ADMIN") && g.hasGlobal("SESSION_VARIABLES_ADMIN", "SYSTEM_VARIABLES_ADMIN") {
		return nil
	}
	return errors.New("replaying changes needs a user with SUPER or REPLICATION_APPLIER, or with BINLOG_ADMIN and SESSION_VARIABLES_ADMIN, ON *.*. Nothing was changed")
}
