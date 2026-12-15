package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadResolvesRelativePaths(t *testing.T) {
	path := write(t, "database: {type: sqlite, path: app.db}\nstorage: {path: /srv/backups}\n")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(filepath.Dir(path), "app.db"); c.Database.Path != want {
		t.Errorf("database.path = %q, want %q", c.Database.Path, want)
	}
	if c.Storage.Path != "/srv/backups" || c.Log.File != "" {
		t.Errorf("unexpected config %+v", c)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := map[string]struct{ content, want string }{
		"empty":               {"", "database.type is required"},
		"unknown field":       {"database: {type: sqlite, pth: x}\n", "pth"},
		"bad type":            {"database: {type: oracle}\n", "not supported"},
		"no path":             {"database: {type: sqlite}\n", "database.path"},
		"no storage":          {"database: {type: sqlite, path: x}\n", "storage.path"},
		"bad yaml":            {"database: [\n", "yaml"},
		"user no pass":        {"database: {type: mongodb, name: a, user: u}\n", "both database.user"},
		"system db":           {"database: {type: mongodb, name: admin}\n", "system database"},
		"dotted db":           {"database: {type: mongodb, name: a.b}\n", "must not"},
		"auth db mysql":       {"database: {type: mysql, name: a, auth_database: x}\n", "mongodb only"},
		"s3 no bucket":        {"database: {type: sqlite, path: x}\nstorage: {path: b, s3: {}}\n", "bucket"},
		"s3 endpoint":         {"database: {type: sqlite, path: x}\nstorage: {path: b, s3: {bucket: a, endpoint: host:9000}}\n", "http"},
		"s3 secret":           {"database: {type: sqlite, path: x}\nstorage: {path: b, s3: {bucket: a, secret_key: k}}\n", "secret_key"},
		"host sqlite":         {"database: {type: sqlite, path: x, host: h}\nstorage: {path: b}\n", "sqlite uses only"},
		"no name":             {"database: {type: postgres}\n", "database.name is required"},
		"conn string":         {"database: {type: postgres, name: 'host=x'}\n", "must not"},
		"option name":         {"database: {type: mysql, name: '-x'}\n", "must not"},
		"path mysql":          {"database: {type: mysql, name: a, path: x}\n", "for sqlite"},
		"bad port":            {"database: {type: mysql, name: a, port: 70000}\n", "out of range"},
		"two passwords":       {"database: {type: mysql, name: a, password_env: A, password_file: b}\n", "not both"},
		"inline secret":       {"database: {type: mysql, name: a, password: hunter2}\n", "password"},
		"unset env":           {"database: {type: mysql, name: a, password_env: DBBACKUP_UNSET}\nstorage: {path: b}\n", "not set"},
		"no file":             {"database: {type: mysql, name: a, password_file: nope}\nstorage: {path: b}\n", "password file"},
		"encryption none":     {"database: {type: sqlite, path: x}\nstorage: {path: b}\nencryption: {}\n", "one of them"},
		"encryption both":     {"database: {type: sqlite, path: x}\nstorage: {path: b}\nencryption: {recipient: age1x, passphrase_env: A}\n", "one of them"},
		"passphrase twice":    {"database: {type: sqlite, path: x}\nstorage: {path: b}\nencryption: {passphrase_env: A, passphrase_file: b}\n", "not both"},
		"passphrase identity": {"database: {type: sqlite, path: x}\nstorage: {path: b}\nencryption: {passphrase_env: A, identity_file: b}\n", "go with recipient"},
		"inline key":          {"database: {type: sqlite, path: x}\nstorage: {path: b}\nencryption: {passphrase: x}\n", "passphrase"},
		"incremental no key":  {"database: {type: mysql, name: a, incremental: true}\nstorage: {path: b}\nencryption: {recipient: age1x}\n", "identity_file"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, err := Load(write(t, tc.content))
			if err == nil {
				err = c.Database.LoadPassword()
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestLoadPassword(t *testing.T) {
	t.Setenv("DBBACKUP_TEST_PASSWORD", "from env")
	c, err := Load(write(t, "database: {type: postgres, name: a, password_env: DBBACKUP_TEST_PASSWORD}\nstorage: {path: b}\n"))
	if err == nil {
		err = c.Database.LoadPassword()
	}
	if err != nil || c.Database.Password != "from env" {
		t.Errorf("password = %q, err %v", c.Database.Password, err)
	}

	path := write(t, "database: {type: mysql, name: a, password_file: secret}\nstorage: {path: b}\n")
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "secret"), []byte(" p w \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(path)
	if err == nil {
		err = c.Database.LoadPassword()
	}
	if err != nil || c.Database.Password != " p w " {
		t.Errorf("password = %q, err %v", c.Database.Password, err)
	}
}

func TestLoadS3Prefix(t *testing.T) {
	for in, want := range map[string]string{"": "", "/": "", "a": "a/", "/a/b/": "a/b/"} {
		c, err := Load(write(t, "database: {type: sqlite, path: x}\nstorage: {path: b, s3: {bucket: k, prefix: '"+in+"'}}\n"))
		if err != nil || c.Storage.S3.Prefix != want {
			t.Errorf("prefix %q became %q, err %v", in, c.Storage.S3.Prefix, err)
		}
	}
}

func TestLoadRetentionAndSlack(t *testing.T) {
	const base = "database: {type: sqlite, path: a.db}\nstorage: {path: out}\n"
	for content, want := range map[string]string{
		"retention: {local: {}}":                              "keep_last or keep_days",
		"retention: {local: {keep_last: -1}}":                 "keep_last or keep_days",
		"retention: {local: {keep_lats: 1}}":                  "keep_lats",
		"retention: {s3: {keep_last: 1}}":                     "needs storage.s3",
		"notifications: {slack: {}}":                          "webhook_env or webhook_file",
		"notifications: {slack: {webhook: http://x}}":         "webhook",
		"notifications: {slack: {webhook_env: A, on: never}}": "failure or always",
	} {
		if _, err := Load(write(t, base+content+"\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", content, err, want)
		}
	}

	path := write(t, base+"notifications: {slack: {webhook_file: hook}}\n")
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "hook"), []byte("https://example.invalid/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.Notifications.Slack.Webhook(); err != nil || got != "https://example.invalid/x" {
		t.Errorf("webhook %q, %v", got, err)
	}
}
