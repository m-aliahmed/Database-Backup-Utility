// Package mongodb backs up and restores MongoDB databases with mongodump and
// mongorestore.
package mongodb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.yaml.in/yaml/v3"

	"github.com/m-aliahmed/Database-Backup-Utility/internal/backupfile"
	"github.com/m-aliahmed/Database-Backup-Utility/internal/tool"
)

// DB is one database on a MongoDB server. User and Password are both empty for
// a server without access control.
type DB struct {
	Host         string // default localhost
	Port         int    // default 27017
	User         string
	Password     string
	AuthDatabase string // default admin
	Name         string
	Log          *slog.Logger
}

const timeout = 10 * time.Second

// Test connects to the database and returns the server version. It fails for a
// database without collections, because MongoDB does not report a misspelled
// name: a backup of it would succeed and hold nothing.
func (db DB) Test(ctx context.Context) (string, error) {
	var version string
	err := db.connect(ctx, db.Name, func(database *mongo.Database) error {
		names, err := collections(ctx, database)
		if err != nil {
			return err
		}
		if len(names) == 0 {
			return fmt.Errorf("database %s has no collections (is the name right?)", db.Name)
		}
		// mongodump needs more than read access for these, and can crash
		// without saying why.
		for _, name := range names {
			if name != "system.js" && !strings.HasPrefix(name, "system.buckets.") {
				continue
			}
			if err := database.RunCommand(ctx, bson.D{{Key: "count", Value: name}}).Err(); err != nil {
				return fmt.Errorf("the user cannot back up %s (grant the backup role): %w", name, err)
			}
		}
		var info struct {
			Version string `bson:"version"`
		}
		if err := database.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil {
			return err
		}
		version = "MongoDB " + info.Version
		return nil
	})
	return version, err
}

// Backup writes a gzipped archive into dir and returns its path. Collections
// are read one after another, so writes made during the backup can leave them
// out of step with each other.
func (db DB) Backup(ctx context.Context, dir string) (string, error) {
	dst, err := backupfile.Name(dir, db.Name, ".archive.gz")
	if err != nil {
		return "", err
	}
	err = backupfile.CreateBackup(ctx, dst, func(partial string) error {
		err := db.run(ctx, "mongodump", "--db="+db.Name, "--archive="+partial, "--gzip")
		if err != nil {
			if strings.Contains(err.Error(), "Unauthorized") {
				err = fmt.Errorf("%w (grant the user the backup role)", err)
			}
			return err
		}
		_, err = readArchive(partial)
		return err
	})
	if err != nil {
		return "", err
	}
	return dst, nil
}

// Verify reads the whole archive, which fails if it is truncated or damaged.
func (db DB) Verify(_ context.Context, file string) error {
	_, err := readArchive(file)
	return err
}

// Restore loads the archive, or only the named collections of it, into the
// database called target. MongoDB cannot roll this back, so a failure part way
// leaves the database half restored.
func (db DB) Restore(ctx context.Context, file, target string, only []string, force bool) error {
	archive, err := readArchive(file)
	if err != nil {
		return fmt.Errorf("backup file: %w", err)
	}

	args := []string{
		"--archive=" + file, "--gzip", "--stopOnError",
		"--nsFrom=" + archive.database + ".*", "--nsTo=" + target + ".*",
	}
	special := archive.special
	if len(only) > 0 {
		special = false
		for _, name := range only {
			needsRole, ok := archive.selectable[name]
			if !ok {
				return fmt.Errorf("the backup has no collection %q; it has: %s", name, strings.Join(slices.Sorted(maps.Keys(archive.selectable)), ", "))
			}
			special = special || needsRole
			// "*" is a wildcard in this option unless escaped.
			args = append(args, "--nsInclude="+archive.database+"."+strings.NewReplacer(`\`, `\\`, `*`, `\*`).Replace(name))
		}
	}

	err = db.connect(ctx, target, func(database *mongo.Database) error {
		names, err := collections(ctx, database)
		if err != nil {
			return err
		}
		// Whether this restore replaces anything.
		replacing := len(names) > 0
		if len(only) > 0 {
			replacing = false
			for _, name := range only {
				if slices.Contains(names, name) {
					if !force {
						return fmt.Errorf("collection %s already exists in %s; use --force to replace it", name, target)
					}
					replacing = true
				}
			}
		} else if replacing && !force {
			return fmt.Errorf("database %s is not empty; use --force to replace the collections that are in the backup", target)
		}

		privileged, err := db.hasRestoreRole(ctx, database)
		if err != nil {
			return err
		}
		if privileged {
			// Documents older than a validation rule must come back too.
			args = append(args, "--bypassDocumentValidation")
		} else if special {
			return errors.New("the backup has stored JavaScript, time series or validation rules: " +
				"restore with a user that has the restore role. Nothing was changed")
		}

		if replacing {
			args = append(args, "--drop")
			// --drop skips stored JavaScript, which then fails as duplicates.
			if len(only) == 0 && archive.has("system.js") && slices.Contains(names, "system.js") {
				if err := database.Collection("system.js").Drop(ctx); err != nil {
					return fmt.Errorf("dropping system.js: %w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	if err := db.run(ctx, "mongorestore", args...); err != nil {
		return fmt.Errorf("%w (the database %s may be partly restored)", err, target)
	}
	return nil
}

// collections lists what is in the database. MongoDB keeps an empty
// system.views after the last view is removed, so it does not count.
func collections(ctx context.Context, database *mongo.Database) ([]string, error) {
	names, err := database.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		return nil, fmt.Errorf("listing collections of %s: %w", database.Name(), err)
	}
	return slices.DeleteFunc(names, func(n string) bool { return n == "system.views" }), nil
}

func (db DB) hasRestoreRole(ctx context.Context, database *mongo.Database) (bool, error) {
	if db.User == "" {
		return true, nil
	}
	var status struct {
		AuthInfo struct {
			Roles []struct {
				Role     string `bson:"role"`
				Database string `bson:"db"`
			} `bson:"authenticatedUserRoles"`
		} `bson:"authInfo"`
	}
	if err := database.RunCommand(ctx, bson.D{{Key: "connectionStatus", Value: 1}}).Decode(&status); err != nil {
		return false, fmt.Errorf("reading the user's roles: %w", err)
	}
	for _, r := range status.AuthInfo.Roles {
		if r.Database == "admin" && slices.Contains([]string{"restore", "root", "__system"}, r.Role) {
			return true, nil
		}
	}
	return false, nil
}

func (db DB) address() (host string, port int) {
	host, port = db.Host, db.Port
	if host == "" {
		host = "localhost"
	}
	if port == 0 {
		port = 27017
	}
	return host, port
}

func (db DB) authDatabase() string {
	if db.AuthDatabase == "" {
		return "admin"
	}
	return db.AuthDatabase
}

func (db DB) connect(ctx context.Context, name string, fn func(*mongo.Database) error) error {
	host, port := db.address()
	opts := options.Client().
		SetHosts([]string{net.JoinHostPort(host, strconv.Itoa(port))}).
		SetDirect(true).
		SetConnectTimeout(timeout).
		SetServerSelectionTimeout(timeout)
	if db.User != "" {
		opts.SetAuth(options.Credential{Username: db.User, Password: db.Password, AuthSource: db.authDatabase()})
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return err
	}
	defer client.Disconnect(context.WithoutCancel(ctx))
	return fn(client.Database(name))
}

// run starts mongodump or mongorestore. The password goes in a temporary
// config file, readable only by this user, because arguments are visible to
// everyone in the process list.
func (db DB) run(ctx context.Context, program string, args ...string) error {
	host, port := db.address()
	connection := []string{"--host=" + host, "--port=" + strconv.Itoa(port)}
	if db.User != "" {
		f, err := os.CreateTemp("", "dbbackup-*.yaml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		data, err := yaml.Marshal(map[string]string{"password": db.Password})
		if err == nil {
			_, err = f.Write(data)
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		connection = append(connection, "--config="+f.Name(), "--username="+db.User, "--authenticationDatabase="+db.authDatabase())
	}
	// These tools log their progress to stderr, and --quiet would also hide the
	// reason for a failure.
	_, err := tool.Command{Name: program, Args: append(connection, args...), Quiet: true, Summarize: failures}.Output(ctx, db.Log)
	return err
}

// failures picks the lines that explain an error out of the progress log.
func failures(stderr string) string {
	var lines []string
	for line := range strings.Lines(stderr) {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "failed") || strings.Contains(lower, "error") || strings.Contains(lower, "panic") {
			// Each log line starts with a timestamp and a tab.
			if _, message, ok := strings.Cut(line, "\t"); ok {
				line = message
			}
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return stderr
	}
	return strings.Join(lines, "")
}
