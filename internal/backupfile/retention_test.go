package backupfile

import (
	"slices"
	"testing"
	"time"
)

func TestExpired(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var backups []Backup
	// Newest first, taken 0, 1, 2, 10 and 40 days ago.
	for i, age := range []int{0, 1, 2, 10, 40} {
		backups = append(backups, Backup{Path: "dir/" + string(rune('a'+i)), Taken: now.AddDate(0, 0, -age)})
	}
	for _, test := range []struct {
		name       string
		last, days int
		protect    string
		want       []string
	}{
		{name: "by count", last: 2, want: []string{"dir/c", "dir/d", "dir/e"}},
		{name: "by age", days: 10, want: []string{"dir/e"}},
		{name: "either rule keeps", last: 4, days: 1, want: []string{"dir/e"}},
		{name: "age keeps more than count", last: 1, days: 2, want: []string{"dir/d", "dir/e"}},
		{name: "more than there are", last: 9},
		{name: "protected", last: 1, protect: "d", want: []string{"dir/b", "dir/c", "dir/e"}},
	} {
		var got []string
		for _, b := range Expired(backups, test.last, test.days, test.protect, now) {
			got = append(got, b.Path)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: expired %v, want %v", test.name, got, test.want)
		}
	}
	// The newest stays even when it is too old.
	if got := Expired(backups[4:], 0, 1, "", now); len(got) != 0 {
		t.Errorf("the only backup expired: %v", got)
	}
}
