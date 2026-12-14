// Package config loads and validates the YAML configuration file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Database Database `yaml:"database"`
	Storage  Storage  `yaml:"storage"`
	Log      Log      `yaml:"log"`
}

type Database struct {
	Type string `yaml:"type"`
	Path string `yaml:"path"`
}

type Storage struct {
	Path string `yaml:"path"`
}

type Log struct {
	File string `yaml:"file"`
}

// Load reads the file at path. Relative paths inside it are resolved against
// the file's directory, so that cron and an interactive shell behave the same.
func Load(path string) (Config, error) {
	var c Config

	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return c, fmt.Errorf("%s: %w", path, err)
	}

	switch {
	case c.Database.Type == "":
		return c, fmt.Errorf("%s: database.type is required", path)
	case c.Database.Type != "sqlite":
		return c, fmt.Errorf("%s: database.type %q is not supported (supported: sqlite)", path, c.Database.Type)
	case c.Database.Path == "":
		return c, fmt.Errorf("%s: database.path is required", path)
	case c.Storage.Path == "":
		return c, fmt.Errorf("%s: storage.path is required", path)
	}

	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return c, err
	}
	for _, p := range []*string{&c.Database.Path, &c.Storage.Path, &c.Log.File} {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	return c, nil
}
