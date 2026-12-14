package backupfile

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"
)

// Expired returns the backups that neither rule keeps: the last newest ones,
// and those taken in the past days. A zero switches a rule off. The newest
// backup and the one called protect are always kept. The backups must be
// sorted newest first, as Select returns them.
func Expired(backups []Backup, last, days int, protect string, now time.Time) []Backup {
	var expired []Backup
	for i, b := range backups {
		recent := days > 0 && now.Sub(b.Taken) <= time.Duration(days)*24*time.Hour
		if i == 0 || i < last || recent || path.Base(filepath.ToSlash(b.Path)) == protect {
			continue
		}
		expired = append(expired, b)
	}
	return expired
}

// Remove deletes a backup and then its checksum file.
func Remove(file string) error {
	if err := os.Remove(file); err != nil {
		return err
	}
	if err := os.Remove(file + ChecksumSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
