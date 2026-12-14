package mongodb

import "testing"

func TestNeedsRestoreRole(t *testing.T) {
	cases := []struct {
		collection, metadata string
		want                 bool
	}{
		{"users", `{"indexes":[],"type":"collection"}`, false},
		{"v", `{"options":{"viewOn":"users"},"type":"view"}`, false},
		{"strict", `{"options":{"validator":{"n":{"$type":"number"}}}}`, true},
		{"ts", `{"type":"timeseries"}`, true},
		{"system.buckets.ts", ``, true},
		{"system.js", `{}`, true},
	}
	for _, c := range cases {
		if got := needsRestoreRole(c.collection, c.metadata); got != c.want {
			t.Errorf("needsRestoreRole(%q, %q) = %v", c.collection, c.metadata, got)
		}
	}
}
