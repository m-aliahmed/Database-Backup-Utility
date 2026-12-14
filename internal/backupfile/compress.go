package backupfile

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
)

// CompressedSuffix ends the name of a backup that this tool compressed.
const CompressedSuffix = ".zst"

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// Compress returns a writer that compresses into w. Close it to finish the
// stream; a write error may only be reported then.
func Compress(w io.Writer) (io.WriteCloser, error) {
	return zstd.NewWriter(w)
}

// CompressFile writes the compressed contents of src into the file dst.
func CompressFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	z, err := Compress(out)
	if err != nil {
		return errors.Join(err, out.Close())
	}
	_, err = io.Copy(z, WithContext(ctx, in))
	return errors.Join(err, z.Close(), out.Close())
}

// Compressed reports whether the file at path is zstd data. It looks at the
// contents, so backups made before compression was added still work.
func Compressed(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	start := make([]byte, len(zstdMagic))
	_, err = io.ReadFull(f, start)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil
	}
	return bytes.Equal(start, zstdMagic), err
}

type reader struct {
	io.Reader
	close func() error
}

func (r reader) Close() error { return r.close() }

// Open returns the contents of the file at path, decompressed if needed.
// Reading fails if the compressed data is truncated or damaged.
func Open(path string) (io.ReadCloser, error) {
	compressed, err := Compressed(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil || !compressed {
		return f, err
	}
	z, err := zstd.NewReader(f)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return reader{z, func() error { z.Close(); return f.Close() }}, nil
}

// Unpack writes the contents of src, decompressed if needed, into the file dst.
func Unpack(ctx context.Context, src, dst string) error {
	in, err := Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, WithContext(ctx, in))
	return errors.Join(err, out.Close())
}

// WithContext stops reading r once ctx is cancelled, so that a signal
// interrupts the work on a large file.
func WithContext(ctx context.Context, r io.Reader) io.Reader {
	return contextReader{ctx, r}
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
