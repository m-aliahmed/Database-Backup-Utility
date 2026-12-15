package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

func TestEncryptedBackups(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 creates the sample database")
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	hybrid, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DBBACKUP_TEST_PASSPHRASE", "correct horse #battery 'staple'")

	cases := map[string]struct{ encryption, wrong, key string }{
		"passphrase": {"encryption: {passphrase_env: DBBACKUP_TEST_PASSPHRASE}\n", "encryption: {passphrase_file: other}\n", ""},
		// A key file from age-keygen has comment lines.
		"key pair": {"encryption: {recipient: " + identity.Recipient().String() + ", identity_file: key.txt}\n", "",
			"# created: today\n# public key: " + identity.Recipient().String() + "\n" + identity.String() + "\n"},
		"post-quantum key pair": {"encryption: {recipient: " + hybrid.Recipient().String() + ", identity_file: key.txt}\n", "",
			"# created: today\n# public key: " + hybrid.Recipient().String() + "\n" + hybrid.String() + "\n"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			p, db := sqliteProject(t)
			dir := filepath.Dir(p.config)
			plain, err := os.ReadFile(p.config)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "key.txt"), []byte(test.key), 0o600); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(dir, "other"), []byte("another passphrase\n"), 0o600)

			// A backup made before encryption was turned on stays usable.
			old := p.succeed("backup")
			time.Sleep(1100 * time.Millisecond)
			appendConfig(t, p, test.encryption)
			backup := p.succeed("backup")

			data, err := os.ReadFile(backup)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(data, []byte("age-encryption.org/v1\n")) || bytes.Contains(data, []byte("SQLite")) {
				t.Fatalf("%s is not encrypted", backup)
			}
			p.succeed("verify", "--file", backup)
			p.fail("checksum mismatch", "verify", "--file", flipped(t, backup))
			if _, err := os.Stat(backup + ".sha256"); err != nil {
				t.Error(err)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "backups", "*.partial")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
			listed := p.succeed("list")
			if !strings.Contains(listed, backup) || !strings.Contains(listed, old) {
				t.Errorf("list:\n%s", listed)
			}

			target := filepath.Join(dir, "restored.db")
			p.succeed("restore", "--file", backup, "--target", target)
			want := client(t, nil, "", "python3", "-I", "-c", "import sqlite3,sys; print(sqlite3.connect(sys.argv[1]).execute('select x from t').fetchall())", db)
			got := client(t, nil, "", "python3", "-I", "-c", "import sqlite3,sys; print(sqlite3.connect(sys.argv[1]).execute('select x from t').fetchall())", target)
			same(t, "restored data", got, want)
			p.succeed("restore", "--file", old, "--target", filepath.Join(dir, "old.db"))
			// The decrypted copy does not stay.
			if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "dbbackup-decrypt-*")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}

			if test.wrong != "" {
				content, _ := os.ReadFile(p.config)
				os.WriteFile(p.config, []byte(strings.Replace(string(content), test.encryption, test.wrong, 1)), 0o600)
				p.fail("another key or passphrase", "restore", "--file", backup, "--target", filepath.Join(dir, "wrong.db"))
			}

			// Without a key in the config, only the checksum can be checked.
			os.WriteFile(p.config, plain, 0o600)
			p.fail("is encrypted", "restore", "--file", backup, "--target", filepath.Join(dir, "nokey.db"))
			code, _, stderr := p.run("verify", "--file", backup)
			if code != exitOK || !strings.Contains(stderr, "only its checksum was checked") {
				t.Errorf("verify without a key: %d\n%s", code, stderr)
			}
			if _, err := os.Stat(filepath.Join(dir, "nokey.db")); err == nil {
				t.Error("a refused restore wrote the target")
			}
		})
	}
}

func TestEncryptionKeyErrors(t *testing.T) {
	p, _ := sqliteProject(t)
	for config, want := range map[string]string{
		"encryption: {recipient: not-a-key}\n":                                                                        "encryption.recipient",
		"encryption: {passphrase_env: DBBACKUP_TEST_UNSET_PASSPHRASE}\n":                                              "not set",
		"encryption: {recipient: age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq, identity_file: nope}\n": "",
	} {
		appendConfig(t, p, config)
		code, _, stderr := p.run("backup")
		if code != exitUsage || (want != "" && !strings.Contains(stderr, want)) {
			t.Errorf("%s: exit %d, want 2 with %q\n%s", config, code, want, stderr)
		}
		content, _ := os.ReadFile(p.config)
		os.WriteFile(p.config, []byte(strings.TrimSuffix(string(content), config)), 0o600)
	}
	if files := p.backups(); len(files) > 0 {
		t.Errorf("a backup was made without a usable key: %v", files)
	}
}
