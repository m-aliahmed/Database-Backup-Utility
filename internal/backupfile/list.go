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
	// Type is Full, Incremental or Differential.
	Type string
	// Parent is when the parent of an incremental or differential backup was
	// taken, and zero otherwise.
	Parent time.Time
}

// Object is a stored file, on disk or in a bucket.
type Object struct {
	Name string
	Size int64
}

// Select returns the backups among the objects that belong to the database
// called base and have one of the extensions, newest first. Path holds the name.
func Select(objects []Object, base string, extensions []string) []Backup {
	checksums := map[string]bool{}
	for _, o := range objects {
		if name, ok := strings.CutSuffix(o.Name, ChecksumSuffix); ok {
			checksums[name] = true
		}
	}
	finished := regexp.MustCompile(namePattern(base, extensions) + "$")

	var backups []Backup
	for _, o := range objects {
		m := finished.FindStringSubmatch(o.Name)
		if m == nil {
			continue
		}
		taken, err := time.Parse(timeLayout, m[1])
		if err != nil {
			continue
		}
		kind, parent := kindOf(o.Name)
		backups = append(backups, Backup{Path: o.Name, Taken: taken, Size: o.Size, Checksum: checksums[o.Name], Type: kind, Parent: parent})
	}
	slices.SortFunc(backups, func(a, b Backup) int { return b.Taken.Compare(a.Taken) })
	return backups
}

// namePattern matches from the start of a backup's name, so that "shop" does
// not match "shop_old".
func namePattern(base string, extensions []string) string {
	quoted := make([]string, len(extensions))
	for i, e := range extensions {
		if e == ChainSuffix {
			quoted[i] = chainPattern
		} else {
			quoted[i] = regexp.QuoteMeta(e)
		}
	}
	return "^" + regexp.QuoteMeta(base) + `_(\d{8}T\d{6}Z)(?:` + strings.Join(quoted, "|") + ")"
}

// List returns the backups in dir, selected as by Select, and the number of
// unfinished files of that database. A dir that does not exist holds nothing.
func List(dir, base string, extensions []string) (backups []Backup, unfinished int, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}

	partial := regexp.MustCompile(namePattern(base, extensions) + `\.\d+\.partial$`)
	var objects []Object
	for _, entry := range entries {
		if partial.MatchString(entry.Name()) {
			unfinished++
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, 0, err
		}
		objects = append(objects, Object{entry.Name(), info.Size()})
	}
	backups = Select(objects, base, extensions)
	for i := range backups {
		backups[i].Path = filepath.Join(dir, backups[i].Path)
	}
	return backups, unfinished, nil
}
