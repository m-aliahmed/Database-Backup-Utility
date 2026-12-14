package main

// Tests against the S3 server in compose.test.yaml, with keys that exist only
// there. The endpoint is always on this machine.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	s3Endpoint = "http://127.0.0.1:58333"
	bucket     = "dbbackup-test"
)

// needS3 replaces every AWS setting of the machine, so that no test can reach a
// real account, and returns a client for looking into the test server.
func needS3(t *testing.T) *s3.Client {
	t.Helper()
	needServers(t)
	for name, value := range map[string]string{
		"AWS_ACCESS_KEY_ID":           "testkey",
		"AWS_SECRET_ACCESS_KEY":       "testsecret",
		"AWS_SESSION_TOKEN":           "",
		"AWS_PROFILE":                 "",
		"AWS_REGION":                  "",
		"AWS_CONFIG_FILE":             os.DevNull,
		"AWS_SHARED_CREDENTIALS_FILE": os.DevNull,
		"AWS_EC2_METADATA_DISABLED":   "true",
	} {
		t.Setenv(name, value)
	}
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(s3Endpoint), UsePathStyle: true, Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("testkey", "testsecret", ""),
	})
	// It fails if the bucket exists, which is fine.
	_, _ = client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	emptyBucket(t, client)
	abortUploads(t, client)
	return client
}

// abortUploads removes what an earlier, broken run may have left.
func abortUploads(t *testing.T, client *s3.Client) {
	t.Helper()
	out, err := client.ListMultipartUploads(context.Background(), &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range out.Uploads {
		_, err := client.AbortMultipartUpload(context.Background(), &s3.AbortMultipartUploadInput{Bucket: aws.String(bucket), Key: u.Key, UploadId: u.UploadId})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func emptyBucket(t *testing.T, client *s3.Client) {
	t.Helper()
	for _, key := range keys(t, client) {
		_, err := client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func keys(t *testing.T, client *s3.Client) []string {
	t.Helper()
	out, err := client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, o := range out.Contents {
		found = append(found, *o.Key)
	}
	return found
}

func unfinishedUploads(t *testing.T, client *s3.Client) int {
	t.Helper()
	out, err := client.ListMultipartUploads(context.Background(), &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatal(err)
	}
	return len(out.Uploads)
}

// s3Project is a SQLite database of about 40 MB that does not compress, so
// that its backup is uploaded in parts.
func s3Project(t *testing.T, endpoint, bucketName string) (project, string) {
	t.Helper()
	dir := t.TempDir()
	db := filepath.Join(dir, "shop.db")
	client(t, nil, "", "python3", "-I", "-c",
		"import sqlite3,os,sys; d=sqlite3.connect(sys.argv[1]); d.execute('create table t(x blob)'); d.executemany('insert into t values (?)', [(os.urandom(1000000),) for i in range(40)]); d.commit()", db)
	p := project{t, filepath.Join(dir, "c.yaml")}
	s3Config(p, endpoint, bucketName)
	return p, db
}

func s3Config(p project, endpoint, bucketName string) {
	content := "database: {type: sqlite, path: shop.db}\nstorage:\n  path: backups\n  s3: {bucket: " +
		bucketName + ", prefix: /nightly, endpoint: '" + endpoint + "'}\n"
	if err := os.WriteFile(p.config, []byte(content), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func tableContents(t *testing.T, db string) string {
	t.Helper()
	return client(t, nil, "", "python3", "-I", "-c",
		"import sqlite3,hashlib,sys; print(hashlib.sha256(b''.join(r[0] for r in sqlite3.connect(sys.argv[1]).execute('select x from t order by rowid'))).hexdigest())", db)
}

func TestS3(t *testing.T) {
	s3Client := needS3(t)
	p, db := s3Project(t, s3Endpoint, bucket)
	dir := filepath.Dir(db)

	if code, stdout, stderr := p.run("list"); code != exitOK || stdout != "" || !strings.Contains(stderr, "no backups") {
		t.Errorf("list of an empty bucket: %d %q %q", code, stdout, stderr)
	}
	p.succeed("test-connection")
	url := p.succeed("backup")
	if !strings.HasPrefix(url, "s3://"+bucket+"/nightly/shop_") {
		t.Fatalf("backup printed %q", url)
	}
	name := url[strings.LastIndex(url, "/")+1:]
	local := filepath.Join(dir, "backups", name)

	// The local copy stays, and the bucket holds the same bytes.
	want, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	object, err := s3Client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("nightly/" + name)})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(object.Body)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("object differs from the local file (%d and %d bytes), err %v", len(got), len(want), err)
	}
	if len(want) < 32<<20 {
		t.Errorf("backup of %d bytes is too small to test a multipart upload", len(want))
	}

	if listed := p.succeed("list"); !strings.Contains(listed, url) || !strings.Contains(listed, "yes") {
		t.Errorf("list:\n%s", listed)
	}

	// verify and restore work from the bucket alone.
	if err := os.RemoveAll(filepath.Join(dir, "backups")); err != nil {
		t.Fatal(err)
	}
	p.succeed("verify", "--file", url)
	restored := filepath.Join(dir, "restored.db")
	p.succeed("restore", "--file", url, "--target", restored)
	same(t, "restored data", tableContents(t, restored), tableContents(t, db))
	single := filepath.Join(dir, "single.db")
	p.succeed("restore", "--file", url, "--target", single, "--table", "t")
	same(t, "one table from S3", tableContents(t, single), tableContents(t, db))
	if left := p.backups(); len(left) != 0 {
		t.Errorf("downloads left behind: %v", left)
	}

	// A damaged object is caught by its checksum.
	_, err = s3Client.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("nightly/" + name), Body: strings.NewReader("damaged")})
	if err != nil {
		t.Fatal(err)
	}
	before := tableContents(t, restored)
	p.fail("checksum mismatch", "restore", "--file", url, "--target", restored, "--force")
	p.fail("checksum mismatch", "verify", "--file", url)
	same(t, "data after a damaged download", tableContents(t, restored), before)

	p.fail("downloading", "restore", "--file", "s3://"+bucket+"/nightly/nothing", "--target", restored, "--force")
	if left := p.backups(); len(left) != 0 {
		t.Errorf("downloads left behind: %v", left)
	}
}

func TestS3Refused(t *testing.T) {
	s3Client := needS3(t)
	cases := map[string]struct {
		endpoint, bucket, secret, want string
	}{
		"wrong key":      {s3Endpoint, bucket, "wrong", "SignatureDoesNotMatch"},
		"missing bucket": {s3Endpoint, "no-such-bucket", "testsecret", "NoSuchBucket"},
		"server down":    {"http://127.0.0.1:1", bucket, "testsecret", "connection refused"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AWS_SECRET_ACCESS_KEY", c.secret)
			p, _ := s3Project(t, c.endpoint, c.bucket)
			p.fail(c.want, "test-connection")
			p.fail("storage test", "backup")
			// Refused before the dump.
			if left := p.backups(); len(left) != 0 {
				t.Errorf("left %v", left)
			}
		})
	}
	if found := keys(t, s3Client); len(found) != 0 {
		t.Errorf("objects in the bucket: %v", found)
	}
}

// The credentials and region of an AWS profile are used.
func TestS3Profile(t *testing.T) {
	needS3(t)
	dir := t.TempDir()
	credentialsFile := filepath.Join(dir, "credentials")
	configFile := filepath.Join(dir, "config")
	if err := os.WriteFile(configFile, []byte("[profile dbbackup-test]\nregion = eu-west-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_PROFILE": "dbbackup-test",
		"AWS_SHARED_CREDENTIALS_FILE": credentialsFile, "AWS_CONFIG_FILE": configFile,
	} {
		t.Setenv(name, value)
	}
	secret := func(value string) {
		content := "[dbbackup-test]\naws_access_key_id = testkey\naws_secret_access_key = " + value + "\n"
		if err := os.WriteFile(credentialsFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := s3Project(t, s3Endpoint, bucket)

	secret("testsecret")
	p.succeed("test-connection")
	p.succeed("backup")

	// Fails only if the profile really is where the key comes from.
	secret("wrong")
	p.fail("SignatureDoesNotMatch", "test-connection")
}

// proxy forwards to the test server, except where intercept answers itself.
func proxy(t *testing.T, intercept func(http.ResponseWriter, *http.Request) bool) string {
	t.Helper()
	target, err := url.Parse(s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	forward := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !intercept(w, r) {
			forward.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestS3UploadFailsPartWay(t *testing.T) {
	s3Client := needS3(t)

	refuse := func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("partNumber") != "2" {
			return false
		}
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
		return true
	}
	p, _ := s3Project(t, proxy(t, refuse), bucket)
	p.fail("the backup is kept at", "backup")
	if found := keys(t, s3Client); len(found) != 0 {
		t.Errorf("after a failed upload the bucket holds %v", found)
	}
	if n := unfinishedUploads(t, s3Client); n != 0 {
		t.Errorf("%d unfinished uploads", n)
	}

	// The same when a signal cancels the run during the upload. A new project,
	// so that the file name cannot collide with the one kept above.
	p, _ = s3Project(t, s3Endpoint, bucket)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	interrupt := func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("partNumber") == "2" {
			cancel()
			// The server notices that the client gave up only once the body
			// is read.
			io.Copy(io.Discard, r.Body)
			return true
		}
		return false
	}
	s3Config(p, proxy(t, interrupt), bucket)
	var stderr bytes.Buffer
	code := run(ctx, []string{"backup", "--config", p.config}, io.Discard, &stderr)
	if code != exitFailed || ctx.Err() == nil || !strings.Contains(stderr.String(), "uploading to") {
		t.Errorf("exit %d, the upload was not interrupted\n%s", code, stderr.String())
	}
	if found := keys(t, s3Client); len(found) != 0 {
		t.Errorf("after an interrupted upload the bucket holds %v", found)
	}
	if n := unfinishedUploads(t, s3Client); n != 0 {
		t.Errorf("%d unfinished uploads", n)
	}
}
