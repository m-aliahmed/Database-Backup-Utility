package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/crypt"
)

// decrypted returns, for each of the files, a path to read its plain contents
// from: the file itself if it is not encrypted, and otherwise a decrypted copy
// in a private temporary directory, which cleanup removes. Checksums are
// checked on the files before this, not on the copies.
//
// With optional, files that cannot be decrypted for lack of a key are not an
// error: the result is nil and the reason is logged.
func decrypted(ctx context.Context, log *slog.Logger, keys *crypt.Keys, files []string, optional bool) (plain []string, cleanup func(), err error) {
	cleanup = func() {}
	var dir string
	defer func() {
		if err != nil {
			cleanup()
			plain = nil
		}
	}()
	for i, f := range files {
		encrypted, err := crypt.IsEncrypted(f)
		if err != nil {
			return nil, cleanup, err
		}
		if !encrypted {
			plain = append(plain, f)
			continue
		}
		if optional && !keys.CanDecrypt() {
			log.Warn("the backup is encrypted and the config has no key for it, so only its checksum was checked", "file", f)
			return nil, cleanup, nil
		}
		if !keys.CanDecrypt() {
			return nil, cleanup, errors.New(filepath.Base(f) + " is encrypted, but the config has no encryption.identity_file, identity_env or passphrase for it")
		}
		if dir == "" {
			if dir, err = os.MkdirTemp("", "dbbackup-decrypt-*"); err != nil {
				return nil, cleanup, err
			}
			cleanup = func() { os.RemoveAll(dir) }
		}
		// Files of a chain can have the same name in two directories.
		sub := filepath.Join(dir, strconv.Itoa(i))
		if err := os.Mkdir(sub, 0o700); err != nil {
			return nil, cleanup, err
		}
		log.Info("decrypting", "file", filepath.Base(f))
		out, err := keys.Decrypt(ctx, f, sub)
		if err != nil {
			return nil, cleanup, err
		}
		plain = append(plain, out)
	}
	return plain, cleanup, nil
}

// readerFor makes a function that reads a parent backup, which may be
// encrypted, with read.
func readerFor[P any](keys *crypt.Keys, read func(io.Reader) (*P, error)) func(io.Reader) (*P, error) {
	return func(r io.Reader) (*P, error) {
		plain, err := keys.Decrypting(r)
		if err != nil {
			return nil, fmt.Errorf("reading the earlier backup: %w", err)
		}
		return read(plain)
	}
}

// encrypt replaces the backup with an encrypted one. If that fails, the plain
// backup is deleted: it is not what was asked for and should not stay behind.
func encrypt(ctx context.Context, log *slog.Logger, keys *crypt.Keys, path string) error {
	if keys == nil {
		return nil
	}
	if err := keys.Encrypt(ctx, path); err != nil {
		os.Remove(path)
		os.Remove(path + ".sha256")
		return fmt.Errorf("encrypting the backup, which was deleted: %w", err)
	}
	log.Info("encrypted", "file", filepath.Base(path), "with", keys.Description)
	return nil
}
