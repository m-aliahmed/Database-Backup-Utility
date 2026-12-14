// Package s3store keeps backups in an S3 bucket, on AWS or a compatible server.
package s3store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/logging"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
)

// Scheme starts the address of an object, as in s3://bucket/key.
const Scheme = "s3://"

// Config says where backups go. Credentials are not part of it: they come from
// the environment, the AWS profile or the machine's IAM role.
type Config struct {
	Bucket string
	// Prefix is empty or ends in "/".
	Prefix string
	Region string
	// Endpoint is the address of a server other than AWS.
	Endpoint string
}

// Store is one bucket and prefix.
type Store struct {
	config Config
	client *s3.Client
}

// New reads the AWS credentials and settings. It does not contact the server.
func New(ctx context.Context, config Config) (*Store, error) {
	options := []func(*awsconfig.LoadOptions) error{
		// The library's own warnings would mix into the logs.
		awsconfig.WithLogger(logging.Nop{}),
	}
	if config.Region != "" {
		options = append(options, awsconfig.WithRegion(config.Region))
	}
	loaded, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return nil, fmt.Errorf("AWS settings: %w", err)
	}
	if loaded.Region == "" {
		if config.Endpoint == "" {
			return nil, errors.New("no AWS region: set storage.s3.region")
		}
		// Required to sign requests; other servers mostly ignore it.
		loaded.Region = "us-east-1"
	}
	client := s3.NewFromConfig(loaded, func(o *s3.Options) {
		if config.Endpoint != "" {
			o.BaseEndpoint = aws.String(config.Endpoint)
			o.UsePathStyle = true
		}
	})
	return &Store{config, client}, nil
}

// URL is where the configured backups are.
func (s *Store) URL() string { return Scheme + s.config.Bucket + "/" + s.config.Prefix }

// Check lists one object, which fails for wrong credentials, a missing bucket
// or an unreachable server.
func (s *Store) Check(ctx context.Context) error {
	_, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.config.Bucket), Prefix: aws.String(s.config.Prefix), MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return fmt.Errorf("bucket %s: %w", s.config.Bucket, err)
	}
	return nil
}

// Upload stores the backup at file and its checksum file, and returns the
// backup's address. The checksum goes first, so that a backup in the bucket
// always has one. Existing objects are never replaced.
func (s *Store) Upload(ctx context.Context, file string) (string, error) {
	key := s.config.Prefix + filepath.Base(file)
	sumKey := key + backupfile.ChecksumSuffix

	if err := s.put(ctx, file+backupfile.ChecksumSuffix, sumKey); err != nil {
		return "", err
	}
	err := s.put(ctx, file, key)
	stored := err == nil
	if stored {
		err = s.confirm(ctx, file, key)
	}
	if err != nil {
		// Also after a signal, which has cancelled ctx.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if stored {
			s.remove(cleanup, key)
		}
		s.remove(cleanup, sumKey)
		return "", err
	}
	return Scheme + s.config.Bucket + "/" + key, nil
}

// put uploads a file, in parts if it is large. The parts are aborted if the
// upload fails, and the server checks a CRC of each.
func (s *Store) put(ctx context.Context, file, key string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	uploader := transfermanager.New(s.client, func(o *transfermanager.Options) {
		// Without this the library aborts the parts with ctx, which a signal
		// has already cancelled, and they stay in the bucket.
		o.FailTimeout = 30 * time.Second
	})
	_, err = uploader.UploadObject(ctx, &transfermanager.UploadObjectInput{
		Bucket: aws.String(s.config.Bucket),
		Key:    aws.String(key),
		Body:   f,
		// Fails if the object already exists.
		IfNoneMatch: aws.String("*"),
	})
	if err != nil {
		return fmt.Errorf("uploading to %s%s/%s: %w", Scheme, s.config.Bucket, key, err)
	}
	return nil
}

// confirm asks the server for the stored object and compares its size.
func (s *Store) confirm(ctx context.Context, file, key string) error {
	info, err := os.Stat(file)
	if err != nil {
		return err
	}
	head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.config.Bucket), Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("confirming the upload: %w", err)
	}
	if size := aws.ToInt64(head.ContentLength); size != info.Size() {
		return fmt.Errorf("the server holds %d bytes of %s, not %d", size, key, info.Size())
	}
	return nil
}

// remove is best effort: the user may not be allowed to delete.
func (s *Store) remove(ctx context.Context, key string) {
	_, _ = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.config.Bucket), Key: aws.String(key)})
}

// Open reads the backup at url without storing it. Close it to stop.
func (s *Store) Open(ctx context.Context, url string) (io.ReadCloser, error) {
	bucket, key, err := parse(url)
	if err != nil {
		return nil, err
	}
	object, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", url, err)
	}
	return object.Body, nil
}

// Delete removes the backup at url and then its checksum file. In a bucket
// with versioning, the old versions stay.
func (s *Store) Delete(ctx context.Context, url string) error {
	bucket, key, err := parse(url)
	if err != nil {
		return err
	}
	for _, k := range []string{key, key + backupfile.ChecksumSuffix} {
		if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)}); err != nil {
			return err
		}
	}
	return nil
}

// Download fetches the backup at url, with its checksum file if there is one,
// into a temporary directory inside dir. The returned function removes it.
func (s *Store) Download(ctx context.Context, url, dir string) (file string, cleanup func(), err error) {
	bucket, key, err := parse(url)
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	name := path.Base(key)
	temp, err := os.MkdirTemp(dir, name+".*.partial")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { os.RemoveAll(temp) }

	file = filepath.Join(temp, name)
	err = s.get(ctx, bucket, key, file)
	if err == nil {
		err = s.get(ctx, bucket, key+backupfile.ChecksumSuffix, file+backupfile.ChecksumSuffix)
		if missing(err) {
			err = nil
		}
	}
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	return file, cleanup, nil
}

func (s *Store) get(ctx context.Context, bucket, key, file string) error {
	object, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return err
	}
	defer object.Body.Close()
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, object.Body)
	return errors.Join(err, f.Close())
}

func missing(err error) bool {
	var noKey *types.NoSuchKey
	var api smithy.APIError
	return errors.As(err, &noKey) || errors.As(err, &api) && api.ErrorCode() == "NotFound"
}

func parse(url string) (bucket, key string, err error) {
	rest, ok := strings.CutPrefix(url, Scheme)
	bucket, key, _ = strings.Cut(rest, "/")
	if !ok || bucket == "" || key == "" || strings.HasSuffix(key, "/") {
		return "", "", fmt.Errorf("%q is not of the form s3://bucket/key", url)
	}
	return bucket, key, nil
}

// List returns the backups under the prefix of the database called base with
// one of the extensions, newest first. Path holds each backup's address.
func (s *Store) List(ctx context.Context, base string, extensions []string) ([]backupfile.Backup, error) {
	var objects []backupfile.Object
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.config.Bucket),
		Prefix: aws.String(s.config.Prefix + base + "_"),
		// Not the "directories" below the prefix.
		Delimiter: aws.String("/"),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("bucket %s: %w", s.config.Bucket, err)
		}
		for _, o := range page.Contents {
			objects = append(objects, backupfile.Object{
				Name: strings.TrimPrefix(aws.ToString(o.Key), s.config.Prefix),
				Size: aws.ToInt64(o.Size),
			})
		}
	}
	backups := backupfile.Select(objects, base, extensions)
	for i := range backups {
		backups[i].Path = s.URL() + backups[i].Path
	}
	return backups, nil
}
