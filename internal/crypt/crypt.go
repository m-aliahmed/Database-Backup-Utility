// Package crypt encrypts and decrypts backups with age (https://age-encryption.org).
// An encrypted backup keeps its name; the age header at the start of the file
// tells it from a plain one.
package crypt

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
)

var header = []byte("age-encryption.org/v1\n")

// Keys are what the configuration gives for encrypting and decrypting. A nil
// *Keys means encryption is off, and every method accepts it.
type Keys struct {
	recipients []age.Recipient
	identities []age.Identity
	// Description is for the logs; it holds no secret.
	Description string
}

// Load reads the keys named in the config. It returns nil without encryption.
func Load(e *config.Encryption) (*Keys, error) {
	if e == nil {
		return nil, nil
	}
	k := &Keys{}
	if e.Recipient != "" {
		var r age.Recipient
		var err error
		// age-keygen makes post-quantum keys by default.
		if strings.HasPrefix(e.Recipient, "age1pq1") {
			r, err = age.ParseHybridRecipient(e.Recipient)
		} else {
			r, err = age.ParseX25519Recipient(e.Recipient)
		}
		if err != nil {
			return nil, fmt.Errorf("encryption.recipient: %w", err)
		}
		k.recipients, k.Description = []age.Recipient{r}, "age public key"
		text, err := e.Identity()
		if err != nil {
			return nil, err
		}
		if text != "" {
			if k.identities, err = age.ParseIdentities(strings.NewReader(text)); err != nil {
				return nil, fmt.Errorf("encryption identity: %w", err)
			}
			if len(k.identities) == 0 {
				return nil, errors.New("encryption identity: no key found")
			}
		}
		return k, nil
	}
	pass, err := e.Passphrase()
	if err != nil {
		return nil, err
	}
	r, err := age.NewScryptRecipient(pass)
	if err != nil {
		return nil, err
	}
	i, err := age.NewScryptIdentity(pass)
	if err != nil {
		return nil, err
	}
	k.recipients, k.identities, k.Description = []age.Recipient{r}, []age.Identity{i}, "age passphrase"
	return k, nil
}

// CanDecrypt reports whether the private key or passphrase is configured.
func (k *Keys) CanDecrypt() bool { return k != nil && len(k.identities) > 0 }

// IsEncrypted reports whether the file at path starts like an age file.
func IsEncrypted(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	start := make([]byte, len(header))
	n, err := io.ReadFull(f, start)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	return bytes.Equal(start[:n], header), nil
}

// Encrypt replaces the backup at path, and its checksum file, with an encrypted
// one.
func (k *Keys) Encrypt(ctx context.Context, path string) error {
	return backupfile.Replace(ctx, path, func(dst io.Writer, src io.Reader) error {
		w, err := age.Encrypt(dst, k.recipients...)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, src)
		return errors.Join(err, w.Close())
	})
}

func (k *Keys) decrypt(r io.Reader) (io.Reader, error) {
	if !k.CanDecrypt() {
		return nil, errors.New("the backup is encrypted, but the config has no private key or passphrase for it (encryption.identity_file, identity_env, or a passphrase)")
	}
	plain, err := age.Decrypt(r, k.identities...)
	var noMatch *age.NoIdentityMatchError
	if errors.As(err, &noMatch) {
		return nil, errors.New("the backup was encrypted for another key or passphrase")
	}
	return plain, err
}

// Decrypting returns what can be read from r, decrypted if it is an age file.
// A backup made before encryption was turned on is returned as it is.
func (k *Keys) Decrypting(r io.Reader) (io.Reader, error) {
	buffered := bufio.NewReader(r)
	start, err := buffered.Peek(len(header))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if !bytes.Equal(start, header) {
		return buffered, nil
	}
	return k.decrypt(buffered)
}

// Decrypt writes the decrypted contents of the file src into a new file called
// like it in dir, and returns its path.
func (k *Keys) Decrypt(ctx context.Context, src, dir string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	plain, err := k.decrypt(backupfile.WithContext(ctx, in))
	if err != nil {
		return "", fmt.Errorf("%s: %w", filepath.Base(src), err)
	}
	dst := filepath.Join(dir, filepath.Base(src))
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, plain)
	if err = errors.Join(err, out.Close()); err != nil {
		return "", fmt.Errorf("decrypting %s: %w", filepath.Base(src), err)
	}
	return dst, nil
}
