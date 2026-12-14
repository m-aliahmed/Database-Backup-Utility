package backupfile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ChecksumSuffix is added to a backup's name to get its checksum file.
const ChecksumSuffix = ".sha256"

// ErrNoChecksum is returned by CheckSum for a backup without a checksum file.
var ErrNoChecksum = errors.New("no checksum file")

// writeChecksum records the checksum of the file at path as that of dst, in the
// format of sha256sum.
func writeChecksum(ctx context.Context, path, dst string) error {
	sum, err := hashFile(ctx, path)
	if err != nil {
		return err
	}
	return Create(ctx, dst+ChecksumSuffix, func(partial string) error {
		return os.WriteFile(partial, fmt.Appendf(nil, "%s  %s\n", sum, filepath.Base(dst)), 0o600)
	})
}

// CheckSum compares the backup at path with its checksum file.
func CheckSum(ctx context.Context, path string) error {
	data, err := os.ReadFile(path + ChecksumSuffix)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(path); err != nil {
			return err
		}
		return ErrNoChecksum
	}
	if err != nil {
		return err
	}
	want, _, _ := strings.Cut(string(data), " ")
	got, err := hashFile(ctx, path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("checksum mismatch: %s does not match %s%s, the file is damaged or was changed", path, filepath.Base(path), ChecksumSuffix)
	}
	return nil
}

func hashFile(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, WithContext(ctx, f)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
