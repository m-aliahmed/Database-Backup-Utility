package s3store

import "testing"

func TestParse(t *testing.T) {
	bucket, key, err := parse("s3://b/dir/file.dump")
	if err != nil || bucket != "b" || key != "dir/file.dump" {
		t.Errorf("got %q %q %v", bucket, key, err)
	}
	for _, bad := range []string{"b/key", "s3://", "s3://b", "s3://b/", "s3:///key", "s3://b/dir/"} {
		if _, _, err := parse(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
