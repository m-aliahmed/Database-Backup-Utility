# Database Backup Utility

`dbbackup` is a command-line tool that backs up and restores databases. SQLite is the only database supported so far.

## Build

Requires Go 1.27.

    go build -o dbbackup ./cmd/dbbackup

## Configuration

    database:
      type: sqlite
      path: ./app.db
    storage:
      path: ./backups
    log:
      file: ./dbbackup.log   # optional

Relative paths are resolved against the directory of the config file. Unknown keys are rejected.

## Usage

    dbbackup backup  --config dbbackup.yaml
    dbbackup restore --config dbbackup.yaml --file backups/app_20261214T120600Z.db [--target copy.db] [--force]
    dbbackup version
    dbbackup help

`backup` prints the path of the new file on stdout. Logs go to stderr and to `log.file` if set.

`--file` and `--target` are relative to the current directory. Without `--target`, `restore` writes to `database.path`. An existing database is only overwritten with `--force`.

## How backups are made

`backup` takes a snapshot with `VACUUM INTO`, so the application can keep running. The snapshot is written to a `.partial` file, checked with `PRAGMA integrity_check`, flushed to disk and then renamed. Backup files are created with mode `0600`.

The database directory must be writable by the user running the backup, because SQLite may need to create `-wal` and `-shm` files there.

## Restoring

Stop the application first. Anything it wrote after the backup was taken is lost.

Overwriting goes through SQLite's backup API, so the database's locks are respected. It fails, leaving the target unchanged, if:

- another process holds a lock on the target for more than 10 seconds
- the target is in WAL mode and its page size differs from the backup's

It can also fail if the target is damaged. In these cases restore to a new path with `--target`.

A database restored to a new path:

- has mode `0600` and belongs to the user who ran the restore
- is in `delete` journal mode, even if the source used WAL. Run `PRAGMA journal_mode=WAL` if the application does not set it itself.

## Exit codes

| Code | Meaning |
|------|---------|
| 0 | Success |
| 1 | Backup or restore failed |
| 2 | Invalid command line or configuration |
| 130 | Stopped by SIGINT |
| 143 | Stopped by SIGTERM |

## Limitations

- The integrity check finds structural damage, not changed values. There are no checksums yet.
- If the process is killed with SIGKILL or the machine loses power, files with `.partial` in their name can remain in the backup directory. They are safe to delete when no backup is running.
- Backup names have one-second resolution. A second backup of the same database within the same second fails with "already exists".
- Only tested on Linux.

## Tests

    go test ./...
