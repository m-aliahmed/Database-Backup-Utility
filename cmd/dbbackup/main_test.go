package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestExitCodes(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "c.yaml")
	content := "database: {type: sqlite, path: missing.db}\nstorage: {path: backups}\n"
	if err := os.WriteFile(cfg, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		args []string
		want int
	}{
		{nil, exitUsage},
		{[]string{"help"}, exitOK},
		{[]string{"version"}, exitOK},
		{[]string{"nope"}, exitUsage},
		{[]string{"backup"}, exitUsage},
		{[]string{"backup", "--help"}, exitOK},
		{[]string{"backup", "--nope"}, exitUsage},
		{[]string{"backup", "--config", "none.yaml"}, exitUsage},
		{[]string{"backup", "--config", cfg, "extra"}, exitUsage},
		{[]string{"restore", "--config", cfg}, exitUsage},
		{[]string{"backup", "--config", cfg}, exitFailed},
		{[]string{"restore", "--config", cfg, "--file", "none.db"}, exitFailed},
	}
	for _, c := range cases {
		if got := run(context.Background(), c.args, io.Discard, io.Discard); got != c.want {
			t.Errorf("run(%q) = %d, want %d", c.args, got, c.want)
		}
	}
}
