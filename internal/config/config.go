// Package config loads and validates the YAML configuration file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Database Database `yaml:"database"`
	Storage  Storage  `yaml:"storage"`
	Log      Log      `yaml:"log"`
}

type Database struct {
	Type string `yaml:"type"`
	// Path is used by SQLite only.
	Path string `yaml:"path"`

	// The rest is used by PostgreSQL and MySQL.
	Host         string `yaml:"host"`
	Port         int    `yaml:"port"`
	User         string `yaml:"user"`
	Name         string `yaml:"name"`
	PasswordEnv  string `yaml:"password_env"`
	PasswordFile string `yaml:"password_file"`

	// Password is read from PasswordEnv or PasswordFile by Load.
	Password string `yaml:"-"`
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

	if err := c.validate(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}

	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return c, err
	}
	for _, p := range []*string{&c.Database.Path, &c.Database.PasswordFile, &c.Storage.Path, &c.Log.File} {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}

	c.Database.Password, err = c.Database.readPassword()
	if err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c Config) validate() error {
	db := c.Database
	switch db.Type {
	case "":
		return errors.New("database.type is required")
	case "sqlite":
		if db.Path == "" {
			return errors.New("database.path is required")
		}
		if db.Host != "" || db.Port != 0 || db.User != "" || db.Name != "" || db.PasswordEnv != "" || db.PasswordFile != "" {
			return errors.New("sqlite uses only database.type and database.path")
		}
	case "postgres", "mysql":
		if db.Path != "" {
			return fmt.Errorf("database.path is for sqlite, not %s", db.Type)
		}
		if err := CheckName(db.Name); err != nil {
			return fmt.Errorf("database.name %w", err)
		}
		if db.Port < 0 || db.Port > 65535 {
			return fmt.Errorf("database.port %d is out of range", db.Port)
		}
		if db.PasswordEnv != "" && db.PasswordFile != "" {
			return errors.New("set database.password_env or database.password_file, not both")
		}
	default:
		return fmt.Errorf("database.type %q is not supported (supported: sqlite, postgres, mysql)", db.Type)
	}
	if c.Storage.Path == "" {
		return errors.New("storage.path is required")
	}
	return nil
}

// CheckName rejects database names that the client programs would read as an
// option or a connection string, or that cannot be part of a file name.
func CheckName(name string) error {
	switch {
	case name == "":
		return errors.New("is required")
	case strings.HasPrefix(name, "-") || strings.ContainsAny(name, `=/\`):
		return fmt.Errorf("%q must not start with \"-\" or contain \"=\" or a slash", name)
	}
	return nil
}

func (db Database) readPassword() (string, error) {
	switch {
	case db.PasswordEnv != "":
		value := os.Getenv(db.PasswordEnv)
		if value == "" {
			return "", fmt.Errorf("environment variable %s is not set", db.PasswordEnv)
		}
		return value, nil
	case db.PasswordFile != "":
		data, err := os.ReadFile(db.PasswordFile)
		if err != nil {
			return "", fmt.Errorf("password file: %w", err)
		}
		value := strings.TrimRight(string(data), "\r\n")
		if value == "" || strings.ContainsAny(value, "\r\n") {
			return "", fmt.Errorf("password file %s must contain one line", db.PasswordFile)
		}
		return value, nil
	}
	return "", nil
}
