package backupfile

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// An incremental or differential backup holds only the changes since an earlier
// one, its parent. Its name says which:
//
//	shop_<taken>.full.tar.zst
//	shop_<taken>.incr-<parent taken>.tar.zst
//	shop_<taken>.diff-<parent taken>.tar.zst
//
// The full backup and what depends on it form a chain.
const (
	ChainSuffix = ".tar.zst"

	Full         = "full"
	Incremental  = "incremental"
	Differential = "differential"
)

var chainName = regexp.MustCompile(`\.(?:full|(incr|diff)-(\d{8}T\d{6}Z))\.tar\.zst$`)

const chainPattern = `\.(?:full|(?:incr|diff)-\d{8}T\d{6}Z)\.tar\.zst`

// ChainExtension ends the name of a backup of the kind. parent is when its
// parent was taken.
func ChainExtension(kind string, parent time.Time) string {
	switch kind {
	case Incremental:
		return ".incr-" + parent.UTC().Format(timeLayout) + ChainSuffix
	case Differential:
		return ".diff-" + parent.UTC().Format(timeLayout) + ChainSuffix
	}
	return ".full" + ChainSuffix
}

// InChain reports whether the name is that of a backup which is, or can be, part
// of a chain.
func InChain(name string) bool { return chainName.MatchString(name) }

// kindOf reads the type and the parent's time from a backup's name.
func kindOf(name string) (string, time.Time) {
	m := chainName.FindStringSubmatch(name)
	if m == nil || m[1] == "" {
		return Full, time.Time{}
	}
	parent, err := time.Parse(timeLayout, m[2])
	if err != nil {
		return Full, time.Time{}
	}
	if m[1] == "diff" {
		return Differential, parent
	}
	return Incremental, parent
}

func baseName(b Backup) string { return path.Base(filepath.ToSlash(b.Path)) }

// parentOf returns the backup that b was made against.
func parentOf(backups []Backup, b Backup) (Backup, bool) {
	// A parent is always older, which also rules out loops.
	if b.Parent.IsZero() || !b.Parent.Before(b.Taken) {
		return Backup{}, false
	}
	i := slices.IndexFunc(backups, func(c Backup) bool { return InChain(baseName(c)) && c.Taken.Equal(b.Parent) })
	if i < 0 {
		return Backup{}, false
	}
	return backups[i], true
}

// Chain returns the backups needed to restore the one with the file name name:
// the full backup first and that one last.
func Chain(backups []Backup, name string) ([]Backup, error) {
	i := slices.IndexFunc(backups, func(b Backup) bool { return baseName(b) == name })
	if i < 0 {
		return nil, fmt.Errorf("there is no backup called %s", name)
	}
	chain := []Backup{backups[i]}
	for b := backups[i]; !b.Parent.IsZero(); {
		parent, ok := parentOf(backups, b)
		if !ok {
			return nil, fmt.Errorf("the backup that %s was made against, taken %s, is missing", baseName(b), b.Parent.Format(timeLayout))
		}
		chain, b = append(chain, parent), parent
	}
	slices.Reverse(chain)
	return chain, nil
}

// group identifies the chain that b belongs to. Backups that are not part of a
// chain are each their own.
func group(backups []Backup, b Backup) string {
	if !InChain(baseName(b)) {
		return b.Path
	}
	for !b.Parent.IsZero() {
		parent, ok := parentOf(backups, b)
		if !ok {
			return b.Parent.Format(timeLayout)
		}
		b = parent
	}
	return b.Taken.Format(timeLayout)
}
