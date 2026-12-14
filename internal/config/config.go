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

	// The rest is used by the database servers.
	Host         string `yaml:"host"`
	Port         int    `yaml:"port"`
	User         string `yaml:"user"`
	Name         string `yaml:"name"`
	PasswordEnv  string `yaml:"password_env"`
	PasswordFile string `yaml:"password_file"`
	// AuthDatabase is where a MongoDB user is defined.
	AuthDatabase string `yaml:"auth_database"`

	// Password is filled by LoadPassword.
	Password string `yaml:"-"`
}

type Storage struct {
	// Path is where backups are written. With S3 set, they are uploaded from here.
	Path string `yaml:"path"`
	S3   *S3    `yaml:"s3"`
}

// S3 has no credentials: they come from the usual AWS places.
type S3 struct {
	Bucket   string `yaml:"bucket"`
	Prefix   string `yaml:"prefix"`
	Region   string `yaml:"region"`
	Endpoint string `yaml:"endpoint"`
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
	if s3 := c.Storage.S3; s3 != nil {
		// "a", "/a" and "a/" all mean the directory a.
		if s3.Prefix = strings.Trim(s3.Prefix, "/"); s3.Prefix != "" {
			s3.Prefix += "/"
		}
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
		if db.Host != "" || db.Port != 0 || db.User != "" || db.Name != "" || db.PasswordEnv != "" || db.PasswordFile != "" || db.AuthDatabase != "" {
			return errors.New("sqlite uses only database.type and database.path")
		}
	case "postgres", "mysql", "mongodb":
		if db.Path != "" {
			return fmt.Errorf("database.path is for sqlite, not %s", db.Type)
		}
		if err := CheckName(db.Type, db.Name); err != nil {
			return fmt.Errorf("database.name %w", err)
		}
		if db.Port < 0 || db.Port > 65535 {
			return fmt.Errorf("database.port %d is out of range", db.Port)
		}
		if db.PasswordEnv != "" && db.PasswordFile != "" {
			return errors.New("set database.password_env or database.password_file, not both")
		}
		password := db.PasswordEnv != "" || db.PasswordFile != ""
		switch {
		case db.Type != "mongodb" && db.AuthDatabase != "":
			return errors.New("database.auth_database is for mongodb only")
		case db.Type == "mongodb" && password != (db.User != ""):
			return errors.New("mongodb needs both database.user and a password, or neither")
		}
	default:
		return fmt.Errorf("database.type %q is not supported (supported: sqlite, postgres, mysql, mongodb)", db.Type)
	}
	if c.Storage.Path == "" {
		return errors.New("storage.path is required")
	}
	if s3 := c.Storage.S3; s3 != nil {
		if s3.Bucket == "" || strings.Contains(s3.Bucket, "/") {
			return errors.New("storage.s3.bucket must be a bucket name")
		}
		if s3.Endpoint != "" && !strings.HasPrefix(s3.Endpoint, "http://") && !strings.HasPrefix(s3.Endpoint, "https://") {
			return errors.New("storage.s3.endpoint must start with http:// or https://")
		}
	}
	return nil
}

// CheckName rejects database names that the client programs would read as an
// option or a connection string, or that cannot be part of a file name.
func CheckName(kind, name string) error {
	if kind == "mongodb" {
		if strings.ContainsAny(name, `.*$" `) {
			return fmt.Errorf("%q must not contain a space or any of . * $ \"", name)
		}
		if name == "admin" || name == "local" || name == "config" {
			return fmt.Errorf("%q is a MongoDB system database", name)
		}
	}
	switch {
	case name == "":
		return errors.New("is required")
	case strings.HasPrefix(name, "-") || strings.ContainsAny(name, `=/\`):
		return fmt.Errorf("%q must not start with \"-\" or contain \"=\" or a slash", name)
	}
	return nil
}

// LoadPassword reads the password. It is separate from Load because commands
// that do not connect to a server work without it.
func (db *Database) LoadPassword() error {
	password, err := db.readPassword()
	db.Password = password
	return err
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
