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
	// Nothing is deleted unless Retention says so.
	Retention     Retention     `yaml:"retention"`
	Notifications Notifications `yaml:"notifications"`
	// Backups are written as they are unless Encryption is set.
	Encryption *Encryption `yaml:"encryption"`
}

// Encryption turns on age encryption of every backup. Use either a recipient
// (a public key, so that this machine can write backups it cannot read) or a
// passphrase. Keys are read like passwords.
type Encryption struct {
	// Recipient is a public key from age-keygen, starting with age1.
	Recipient string `yaml:"recipient"`
	// The private key, to read backups. It is not needed to write them, except
	// for incremental backups, which read their parent.
	IdentityEnv  string `yaml:"identity_env"`
	IdentityFile string `yaml:"identity_file"`

	PassphraseEnv  string `yaml:"passphrase_env"`
	PassphraseFile string `yaml:"passphrase_file"`
}

// Retention has separate rules for storage.path and for the bucket.
type Retention struct {
	Local *Keep `yaml:"local"`
	S3    *Keep `yaml:"s3"`
}

// Keep says which backups to keep: those that either rule covers.
type Keep struct {
	Last int `yaml:"keep_last"`
	Days int `yaml:"keep_days"`
}

type Notifications struct {
	Slack *Slack `yaml:"slack"`
}

// Slack reads the webhook address like a password, because anyone who has it
// can post.
type Slack struct {
	WebhookEnv  string `yaml:"webhook_env"`
	WebhookFile string `yaml:"webhook_file"`
	// On is "failure", the default, or "always".
	On string `yaml:"on"`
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

	// Incremental makes PostgreSQL and MySQL backups chainable, so that they
	// can also be incremental or differential.
	Incremental bool `yaml:"incremental"`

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
	paths := []*string{&c.Database.Path, &c.Database.PasswordFile, &c.Storage.Path, &c.Log.File}
	if e := c.Encryption; e != nil {
		paths = append(paths, &e.IdentityFile, &e.PassphraseFile)
	}
	if e := c.Encryption; e != nil {
		paths = append(paths, &e.IdentityFile, &e.PassphraseFile)
	}
	if slack := c.Notifications.Slack; slack != nil {
		paths = append(paths, &slack.WebhookFile)
	}
	for _, p := range paths {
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
	if db.Incremental && db.Type != "postgres" && db.Type != "mysql" {
		return fmt.Errorf("database.incremental is for postgres and mysql only, not %s", db.Type)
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
	if c.Retention.S3 != nil && c.Storage.S3 == nil {
		return errors.New("retention.s3 needs storage.s3")
	}
	for name, keep := range map[string]*Keep{"retention.local": c.Retention.Local, "retention.s3": c.Retention.S3} {
		if keep != nil && (keep.Last < 0 || keep.Days < 0 || keep.Last == 0 && keep.Days == 0) {
			return fmt.Errorf("%s needs keep_last or keep_days of 1 or more", name)
		}
	}
	if e := c.Encryption; e != nil {
		if err := e.validate(); err != nil {
			return fmt.Errorf("encryption: %w", err)
		}
		if e.Recipient != "" && !e.hasIdentity() && db.Incremental {
			return errors.New("encryption: incremental backups read their parent backup, so with a recipient they need identity_file or identity_env (or use a passphrase)")
		}
	}
	if slack := c.Notifications.Slack; slack != nil {
		if (slack.WebhookEnv == "") == (slack.WebhookFile == "") {
			return errors.New("notifications.slack needs webhook_env or webhook_file, one of them")
		}
		if slack.On != "" && slack.On != "failure" && slack.On != "always" {
			return fmt.Errorf("notifications.slack.on %q must be failure or always", slack.On)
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

func (e Encryption) hasIdentity() bool { return e.IdentityEnv != "" || e.IdentityFile != "" }

func (e Encryption) validate() error {
	passphrase := e.PassphraseEnv != "" || e.PassphraseFile != ""
	switch {
	case e.PassphraseEnv != "" && e.PassphraseFile != "":
		return errors.New("set passphrase_env or passphrase_file, not both")
	case e.IdentityEnv != "" && e.IdentityFile != "":
		return errors.New("set identity_env or identity_file, not both")
	case (e.Recipient != "") == passphrase:
		return errors.New("set recipient, or passphrase_env or passphrase_file, one of them")
	case passphrase && e.hasIdentity():
		return errors.New("identity_env and identity_file go with recipient, not with a passphrase")
	}
	return nil
}

// Passphrase reads the passphrase.
func (e Encryption) Passphrase() (string, error) {
	return readSecret("passphrase", e.PassphraseEnv, e.PassphraseFile)
}

// Identity reads the private key. A key file made by age-keygen has comment
// lines, so it is returned whole.
func (e Encryption) Identity() (string, error) {
	switch {
	case e.IdentityEnv != "":
		value := os.Getenv(e.IdentityEnv)
		if value == "" {
			return "", fmt.Errorf("environment variable %s is not set", e.IdentityEnv)
		}
		return value, nil
	case e.IdentityFile != "":
		data, err := os.ReadFile(e.IdentityFile)
		if err != nil {
			return "", fmt.Errorf("identity file: %w", err)
		}
		return string(data), nil
	}
	return "", nil
}

// LoadPassword reads the password. It is separate from Load because commands
// that do not connect to a server work without it.
func (db *Database) LoadPassword() error {
	password, err := readSecret("password", db.PasswordEnv, db.PasswordFile)
	db.Password = password
	return err
}

// Webhook reads the webhook address.
func (s Slack) Webhook() (string, error) {
	return readSecret("webhook", s.WebhookEnv, s.WebhookFile)
}

// readSecret reads from the environment variable or the file, whichever is
// named, and returns nothing if neither is.
func readSecret(what, env, file string) (string, error) {
	switch {
	case env != "":
		value := os.Getenv(env)
		if value == "" {
			return "", fmt.Errorf("environment variable %s is not set", env)
		}
		return value, nil
	case file != "":
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("%s file: %w", what, err)
		}
		value := strings.TrimRight(string(data), "\r\n")
		if value == "" || strings.ContainsAny(value, "\r\n") {
			return "", fmt.Errorf("%s file %s must contain one line", what, file)
		}
		return value, nil
	}
	return "", nil
}
