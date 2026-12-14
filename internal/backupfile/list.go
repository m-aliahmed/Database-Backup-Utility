package backupfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const timeLayout = "20060102T150405Z"

// Backup is one finished backup file.
type Backup struct {
	Path     string
	Taken    time.Time
	Size     int64
	Checksum bool
}

// List returns the backups in dir of the database called base with one of the
// extensions, newest first, and the number of unfinished files of that
// database. A dir that does not exist holds nothing.
func List(dir, base string, extensions []string) (backups []Backup, unfinished int, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}

	quoted := make([]string, len(extensions))
	for i, e := range extensions {
		quoted[i] = regexp.QuoteMeta(e)
	}
	// The whole name has to match, so "shop" does not list "shop_old".
	start := "^" + regexp.QuoteMeta(base) + `_(\d{8}T\d{6}Z)(?:` + strings.Join(quoted, "|") + ")"
	finished := regexp.MustCompile(start + "$")
	partial := regexp.MustCompile(start + `\.\d+\.partial$`)

	for _, entry := range entries {
		if partial.MatchString(entry.Name()) {
			unfinished++
			continue
		}
		m := finished.FindStringSubmatch(entry.Name())
		if m == nil {
			continue
		}
		taken, err := time.Parse(timeLayout, m[1])
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, 0, err
		}
		path := filepath.Join(dir, entry.Name())
		_, err = os.Stat(path + checksumSuffix)
		backups = append(backups, Backup{Path: path, Taken: taken, Size: info.Size(), Checksum: err == nil})
	}
	slices.SortFunc(backups, func(a, b Backup) int { return b.Taken.Compare(a.Taken) })
	return backups, unfinished, nil
}
