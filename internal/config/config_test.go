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
		"empty":         {"", "database.type is required"},
		"unknown field": {"database: {type: sqlite, pth: x}\n", "pth"},
		"bad type":      {"database: {type: oracle}\n", "not supported"},
		"no path":       {"database: {type: sqlite}\n", "database.path"},
		"no storage":    {"database: {type: sqlite, path: x}\n", "storage.path"},
		"bad yaml":      {"database: [\n", "yaml"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(write(t, tc.content))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}
