package backupfile

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/klauspost/compress/zstd"
)

// WriteArchive puts the directory dir into the compressed tar file dst, which
// must exist. The files called first are written first, so that they can be read
// without reading the rest.
func WriteArchive(ctx context.Context, dst, dir string, first ...string) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	z, err := Compress(out)
	if err != nil {
		return errors.Join(err, out.Close())
	}
	w := tar.NewWriter(z)

	add := func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		full := filepath.Join(dir, name)
		info, err := os.Lstat(full)
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a file or directory", name)
		}
		header := &tar.Header{Name: filepath.ToSlash(name), Mode: int64(info.Mode().Perm()), ModTime: info.ModTime()}
		if info.IsDir() {
			header.Typeflag, header.Name = tar.TypeDir, header.Name+"/"
			return w.WriteHeader(header)
		}
		header.Typeflag, header.Size = tar.TypeReg, info.Size()
		if err := w.WriteHeader(header); err != nil {
			return err
		}
		f, err := os.Open(full)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, WithContext(ctx, f))
		return err
	}

	for _, name := range first {
		if err == nil {
			err = add(name)
		}
	}
	if err == nil {
		err = filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name, err := filepath.Rel(dir, path)
			if err != nil || name == "." || slices.Contains(first, name) {
				return err
			}
			return add(name)
		})
	}
	return errors.Join(err, w.Close(), z.Close(), out.Close())
}

// ReadFirst returns the leading files of an archive made by WriteArchive, which
// must be called names, in that order.
func ReadFirst(r io.Reader, names ...string) ([][]byte, error) {
	z, err := zstd.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	t := tar.NewReader(z)
	var contents [][]byte
	for _, name := range names {
		header, err := t.Next()
		if err != nil {
			return nil, err
		}
		if header.Name != name {
			return nil, fmt.Errorf("the archive holds %s where %s is expected", header.Name, name)
		}
		data, err := io.ReadAll(t)
		if err != nil {
			return nil, err
		}
		contents = append(contents, data)
	}
	return contents, nil
}

// ReadArchive unpacks the archive at src into dir. With dir empty it only reads
// the whole of it, which fails if it is truncated or damaged.
func ReadArchive(ctx context.Context, src, dir string) error {
	in, err := Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	r := WithContext(ctx, in)
	t := tar.NewReader(r)
	files := 0
	for {
		header, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		files++
		// A name such as "../x" would write outside dir.
		name := filepath.FromSlash(header.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("the archive holds an unsafe name %q", header.Name)
		}
		var dst string
		if dir != "" {
			dst = filepath.Join(dir, name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if dst != "" {
				err = os.MkdirAll(dst, 0o700)
			}
		case tar.TypeReg:
			err = extract(t, dst, fs.FileMode(header.Mode).Perm())
		default:
			err = fmt.Errorf("the archive holds %q, which is not a file or directory", header.Name)
		}
		if err != nil {
			return err
		}
	}
	if files == 0 {
		return errors.New("the archive is empty")
	}
	// The compressed data is only checked at its end.
	_, err = io.Copy(io.Discard, r)
	return err
}

func extract(r io.Reader, dst string, mode fs.FileMode) error {
	if dst == "" {
		_, err := io.Copy(io.Discard, r)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode|0o200)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, r)
	return errors.Join(err, out.Close())
}
