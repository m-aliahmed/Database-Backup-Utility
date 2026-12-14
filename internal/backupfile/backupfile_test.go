package backupfile

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var ctx = context.Background()

func writeBackup(t *testing.T, path, content string) {
	t.Helper()
	err := CreateBackup(ctx, path, func(partial string) error {
		return os.WriteFile(partial, []byte(content), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func files(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

func TestChecksum(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a_20260101T000000Z.sql")
	writeBackup(t, path, "hello")

	if err := CheckSum(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("sha256sum"); err == nil {
		cmd := exec.Command("sha256sum", "-c", filepath.Base(path)+".sha256")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("sha256sum -c: %v: %s", err, out)
		}
	}

	os.WriteFile(path, []byte("hellp"), 0o600)
	if err := CheckSum(ctx, path); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Errorf("changed file: %v", err)
	}
	os.Remove(path + ".sha256")
	if err := CheckSum(ctx, path); !errors.Is(err, ErrNoChecksum) {
		t.Errorf("without checksum file: %v", err)
	}
	if err := CheckSum(ctx, filepath.Join(dir, "missing")); errors.Is(err, ErrNoChecksum) || err == nil {
		t.Errorf("missing backup: %v", err)
	}
}

func TestFailedBackupLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a_20260101T000000Z.sql")
	err := CreateBackup(ctx, path, func(partial string) error {
		os.WriteFile(partial, []byte("half"), 0o600)
		return errors.New("boom")
	})
	if err == nil || files(t, dir) != "" {
		t.Errorf("err %v, files %q", err, files(t, dir))
	}

	// An existing backup and its checksum stay as they are.
	writeBackup(t, path, "first")
	err = CreateBackup(ctx, path, func(partial string) error {
		return os.WriteFile(partial, []byte("second"), 0o600)
	})
	if err == nil || CheckSum(ctx, path) != nil {
		t.Errorf("overwrite: %v, %v", err, CheckSum(ctx, path))
	}

	// The same without a checksum file, as made by older versions.
	os.Remove(path + ".sha256")
	err = CreateBackup(ctx, path, func(string) error { return nil })
	if err == nil || files(t, dir) != filepath.Base(path) {
		t.Errorf("err %v, files %q", err, files(t, dir))
	}
}

func TestCompression(t *testing.T) {
	dir := t.TempDir()
	plain, packed := filepath.Join(dir, "plain"), filepath.Join(dir, "packed")
	content := strings.Repeat("some repetitive text\n", 100000)
	os.WriteFile(plain, []byte(content), 0o600)
	os.WriteFile(packed, nil, 0o600)
	if err := CompressFile(ctx, plain, packed); err != nil {
		t.Fatal(err)
	}

	read := func(path string) (string, error) {
		r, err := Open(path)
		if err != nil {
			return "", err
		}
		defer r.Close()
		data, err := io.ReadAll(r)
		return string(data), err
	}
	for _, path := range []string{plain, packed} {
		if got, err := read(path); err != nil || got != content {
			t.Errorf("%s: wrong contents, err %v", filepath.Base(path), err)
		}
	}
	data, _ := os.ReadFile(packed)
	if len(data) > len(content)/10 {
		t.Errorf("compressed to %d of %d bytes", len(data), len(content))
	}
	for _, cut := range []int{len(data) - 1, len(data) / 2, 5} {
		os.WriteFile(packed, data[:cut], 0o600)
		if _, err := read(packed); err == nil {
			t.Errorf("reading %d of %d bytes succeeded", cut, len(data))
		}
	}
}

func TestList(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"shop_20260101T000000Z.sql", "shop_20260301T000000Z.sql.zst", "shop_20260201T000000Z.sql.zst",
		"shop_20260201T000000Z.sql.zst.sha256", "shop_v2_20260101T000000Z.sql.zst",
		"shop_20260101T000000Z.dump", "shop_20260401T000000Z.sql.zst.123.partial",
		"shop_20260401T000000Z.sql.zst.sha256.9.partial", "notes.txt",
	} {
		os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600)
	}
	backups, unfinished, err := List(dir, "shop", []string{".sql.zst", ".sql"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range backups {
		got = append(got, filepath.Base(b.Path))
	}
	want := "shop_20260301T000000Z.sql.zst shop_20260201T000000Z.sql.zst shop_20260101T000000Z.sql"
	if strings.Join(got, " ") != want {
		t.Errorf("listed %v", got)
	}
	if unfinished != 1 || !backups[1].Checksum || backups[0].Checksum {
		t.Errorf("unfinished %d, backups %+v", unfinished, backups)
	}
	if found, _, err := List(filepath.Join(dir, "none"), "shop", []string{".sql"}); err != nil || found != nil {
		t.Errorf("missing directory: %v %v", found, err)
	}
}
