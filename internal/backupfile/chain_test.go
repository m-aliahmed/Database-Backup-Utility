package backupfile

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestChains(t *testing.T) {
	var objects []Object
	for _, name := range []string{
		"shop_20260101T000000Z.full.tar.zst",
		"shop_20260102T000000Z.incr-20260101T000000Z.tar.zst",
		"shop_20260103T000000Z.incr-20260102T000000Z.tar.zst",
		"shop_20260104T000000Z.diff-20260101T000000Z.tar.zst",
		"shop_20260105T000000Z.dump",
		"shop_20260108T000000Z.full.tar.zst",
		"shop_20260109T000000Z.incr-20260108T000000Z.tar.zst",
		// Its parent is gone.
		"shop_20260110T000000Z.incr-20251225T000000Z.tar.zst",
		"shop_old_20260101T000000Z.full.tar.zst",
		"shop_20260111T000000Z.full.tar.zst.123.partial",
	} {
		objects = append(objects, Object{Name: name})
	}
	backups := Select(objects, "shop", []string{".dump", ChainSuffix})
	if len(backups) != 8 {
		t.Fatalf("selected %d backups: %v", len(backups), backups)
	}

	days := func(list []Backup) string {
		var out []string
		for _, b := range list {
			out = append(out, b.Taken.Format("02"))
		}
		return strings.Join(out, " ")
	}
	for name, want := range map[string]string{
		"shop_20260103T000000Z.incr-20260102T000000Z.tar.zst": "01 02 03",
		"shop_20260104T000000Z.diff-20260101T000000Z.tar.zst": "01 04",
		"shop_20260108T000000Z.full.tar.zst":                  "08",
	} {
		chain, err := Chain(backups, name)
		if err != nil || days(chain) != want {
			t.Errorf("chain of %s: %s %v, want %s", name, days(chain), err, want)
		}
	}
	if _, err := Chain(backups, "shop_20260110T000000Z.incr-20251225T000000Z.tar.zst"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("a chain without its parent: %v", err)
	}
	if got := backups[0]; got.Type != Incremental || got.Parent.Format("0102") != "1225" {
		t.Errorf("read %s %v from %s", got.Type, got.Parent, got.Path)
	}

	// Newest first: 10, 09, 08, 05, 04, 03, 02, 01.
	now := time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		last, days int
		want       string
	}{
		{last: 1, want: "09 08 05 04 03 02 01"},
		// Keeping 09 keeps the full under it.
		{last: 2, want: "05 04 03 02 01"},
		// Keeping one of the first chain keeps all of it.
		{last: 5, want: ""},
		{days: 8, want: ""},
		{days: 7, want: "04 03 02 01"},
		{days: 4, want: "05 04 03 02 01"},
	} {
		got := days(Expired(backups, test.last, test.days, "", now))
		if got != test.want {
			t.Errorf("last %d days %d: expired %q, want %q", test.last, test.days, got, test.want)
		}
	}

	if got := ChainExtension(Differential, now); got != ".diff-20260112T000000Z.tar.zst" || !InChain("x"+got) {
		t.Errorf("extension %q", got)
	}
	if !slices.IsSortedFunc(backups, func(a, b Backup) int { return b.Taken.Compare(a.Taken) }) {
		t.Error("not newest first")
	}
}
