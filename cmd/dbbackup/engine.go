package main

import (
	"context"
	"log/slog"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/config"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/mongodb"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/mysql"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/postgres"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/sqlite"
)

type restoreOptions struct {
	force   bool
	noOwner bool
	// tables, if set, restores only these tables or collections.
	tables []string
}

// engine is what each database type provides. A target is a file path for
// SQLite and a database name for the servers.
type engine interface {
	Test(ctx context.Context) (string, error)
	Backup(ctx context.Context, dir string) (string, error)
	Restore(ctx context.Context, file, target string, opts restoreOptions) error
	Verify(ctx context.Context, file string) error
}

// backupNames is what the backup files of the configured database are called:
// their first part and the endings they can have.
func backupNames(db config.Database) (string, []string) {
	switch db.Type {
	case "postgres":
		return db.Name, []string{".dump", backupfile.ChainSuffix}
	case "mysql":
		return db.Name, []string{".sql" + backupfile.CompressedSuffix, ".sql", backupfile.ChainSuffix}
	case "mongodb":
		return db.Name, []string{".archive.gz"}
	default:
		return sqlite.Name(db.Path), []string{".db" + backupfile.CompressedSuffix, ".db"}
	}
}

// newEngine returns the engine for the configured database and the target a
// restore uses by default.
func newEngine(db config.Database, log *slog.Logger) (engine, string) {
	switch db.Type {
	case "postgres":
		return postgresEngine{postgres.DB{
			Host: db.Host, Port: db.Port, User: db.User, Name: db.Name, Password: db.Password, Incremental: db.Incremental, Log: log,
		}}, db.Name
	case "mysql":
		return mysqlEngine{mysql.DB{
			Host: db.Host, Port: db.Port, User: db.User, Name: db.Name, Password: db.Password, Incremental: db.Incremental, Log: log,
		}}, db.Name
	case "mongodb":
		return mongoEngine{mongodb.DB{
			Host: db.Host, Port: db.Port, User: db.User, Name: db.Name, Password: db.Password, AuthDatabase: db.AuthDatabase, Log: log,
		}}, db.Name
	default:
		return sqliteEngine{db.Path}, db.Path
	}
}

type sqliteEngine struct{ path string }

func (e sqliteEngine) Test(ctx context.Context) (string, error) {
	return sqlite.Test(ctx, e.path)
}

func (e sqliteEngine) Backup(ctx context.Context, dir string) (string, error) {
	return sqlite.Backup(ctx, e.path, dir)
}

func (e sqliteEngine) Restore(ctx context.Context, file, target string, opts restoreOptions) error {
	if len(opts.tables) > 0 {
		return sqlite.RestoreTables(ctx, file, target, opts.tables, opts.force)
	}
	return sqlite.Restore(ctx, file, target, opts.force)
}

func (e sqliteEngine) Verify(ctx context.Context, file string) error {
	return sqlite.Verify(ctx, file)
}

type postgresEngine struct{ postgres.DB }

func (e postgresEngine) Restore(ctx context.Context, file, target string, opts restoreOptions) error {
	return e.DB.Restore(ctx, file, target, postgres.RestoreOptions{Force: opts.force, NoOwner: opts.noOwner, Tables: opts.tables})
}

type mysqlEngine struct{ mysql.DB }

func (e mysqlEngine) Restore(ctx context.Context, file, target string, opts restoreOptions) error {
	return e.DB.Restore(ctx, file, target, opts.tables, opts.force)
}

type mongoEngine struct{ mongodb.DB }

func (e mongoEngine) Restore(ctx context.Context, file, target string, opts restoreOptions) error {
	return e.DB.Restore(ctx, file, target, opts.tables, opts.force)
}
