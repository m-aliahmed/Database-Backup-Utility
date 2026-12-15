# Database Backup Utility

Solution to the [Database Backup Utility](https://roadmap.sh/projects/database-backup-utility) project on roadmap.sh.

`dbbackup` is a command-line tool that backs up and restores SQLite, PostgreSQL, MySQL and MongoDB databases, with backups kept on disk or in S3. PostgreSQL and MySQL servers can also be backed up incrementally, and backups can be encrypted with age. It can delete old backups and report to Slack, and is scheduled with systemd or cron.

## Build

Requires Go 1.27.

    go build -o dbbackup ./cmd/dbbackup

PostgreSQL needs `psql`, `pg_dump` and `pg_restore` in `PATH`, and for incremental backups `pg_basebackup` and `pg_combinebackup` (also found in `/usr/lib/postgresql/<version>/bin`). MySQL needs `mysql` and `mysqldump`, and for incremental backups `mysqlbinlog` (package `mysql-server-core` on Debian and Ubuntu). MongoDB needs `mongodump` and `mongorestore` from the MongoDB Database Tools. SQLite needs no other program.

### Releases

Pushing a tag that starts with `v` runs `.github/workflows/release.yml`, which tests the code and publishes `dbbackup_<version>_<os>_<arch>.tar.gz` for Linux and macOS on amd64 and arm64, with a `SHA256SUMS` file. The same archives can be built with `scripts/build-release.sh <version> <outdir>`. Each holds the binary, the examples, this README and the license. Windows binaries are not published. The macOS binaries have not been run.

Tested with PostgreSQL 18, MySQL 8.4 and MongoDB 8.0 servers, and Database Tools 100.20.1. MariaDB is not supported.

## Configuration

    database:
      type: sqlite
      path: ./app.db
    storage:
      path: ./backups
    log:
      file: ./dbbackup.log   # optional

For PostgreSQL or MySQL:

    database:
      type: postgres            # or mysql
      host: localhost
      port: 5432                # 3306 for MySQL
      user: backup_user
      name: shop
      password_env: SHOP_DB_PASSWORD     # or password_file: ./shop.password
    storage:
      path: ./backups

The password cannot be written in the config file. Without `password_env` or `password_file`, the client tools use their own settings (`~/.pgpass`, `~/.my.cnf`). PostgreSQL receives the password in the environment of the tool; MySQL receives it in a temporary file with mode `0600`. That file then replaces all MySQL option files (`/etc/mysql/my.cnf`, `~/.my.cnf`), so TLS or socket settings in them are ignored when a password is configured.

For MongoDB:

    database:
      type: mongodb
      host: localhost           # default
      port: 27017               # default
      user: backup_user         # leave out, with the password, if the server has no access control
      name: shop
      password_env: SHOP_DB_PASSWORD
      auth_database: admin      # where the user is defined; default admin
    storage:
      path: ./backups

The MongoDB tools receive the password in a temporary config file with mode `0600`.

Each config file describes one database. Relative paths are resolved against the directory of the config file. Unknown keys are rejected.

## Usage

    dbbackup test-connection --config dbbackup.yaml
    dbbackup backup          --config dbbackup.yaml [--type full|incremental|differential]
    dbbackup restore         --config dbbackup.yaml --file backups/app_20261214T120600Z.db.zst [--target copy.db] [--force] [--no-owner] [--table name]...
    dbbackup verify          --config dbbackup.yaml --file <backup>
    dbbackup list            --config dbbackup.yaml
    dbbackup prune           --config dbbackup.yaml [--dry-run]
    dbbackup test-notification --config dbbackup.yaml
    dbbackup version
    dbbackup help

`backup` prints the path of the new file on stdout. Logs go to stderr and to `log.file` if set.

`--file` is relative to the current directory. `--target` is a file path for SQLite and a database name for the others; without it, `restore` writes to the configured database.

## How backups are made

| Database | Method | File | Checked before it gets its final name |
|----------|--------|------|---------------------------------------|
| SQLite | `VACUUM INTO`, then zstd | `.db.zst` | `PRAGMA integrity_check`, compressed file read back |
| PostgreSQL | `pg_dump --format=custom` (compressed by `pg_dump`) | `.dump` | `pg_restore` reads the whole file |
| MySQL | `mysqldump --single-transaction`, compressed with zstd as it arrives | `.sql.zst` | exit code and the closing `Dump completed` line |
| MongoDB | `mongodump --archive --gzip` | `.archive.gz` | the whole file is decompressed and its collection list read |

The application can keep running. A MongoDB backup is the exception in one respect: collections are copied one after another, so **writes made during the backup can leave collections out of step with each other**. Pause writes if they must match.

`test-connection` and `backup` refuse a MongoDB database without collections, because MongoDB does not report a misspelled name and the backup would be empty.

A backup is written to a `.partial` file, flushed to disk and then renamed. Backup files have mode `0600`.

`zstd -d <file>` unpacks a `.zst` file by hand. On a 12-core machine, a 275 MB MySQL dump became 95 MB and a 256 MB SQLite database 102 MB; the backups took about 6 and 4 seconds. Results depend on the data and the machine.

SQLite needs temporary space for an uncompressed copy: in the backup directory during `backup` and `verify`, and next to the target when overwriting with `restore`.

## Incremental and differential backups (PostgreSQL)

For MySQL see the next section. SQLite and MongoDB only have full backups.

With `incremental: true` under `database`, backups are made with `pg_basebackup`. They differ from the ordinary ones:

- They hold **the whole server**: every database, the roles and the settings in the data directory, not only `database.name`. Configuration files kept elsewhere, as Debian and Ubuntu do in `/etc/postgresql`, are not included.
- Restoring builds a new data directory. It does not load into a running server, and `--table` cannot be used.
- Every backup of this config is of this kind. For single-database dumps as well, use a second config with its own `storage.path`.

The server must be PostgreSQL 17 or later, with client tools of the same major version, and without tablespaces:

    ALTER SYSTEM SET summarize_wal = on;
    SELECT pg_reload_conf();
    ALTER ROLE backup_user REPLICATION;
    -- and in pg_hba.conf, with the address of the backup machine:
    -- host replication backup_user 10.0.0.5/32 scram-sha-256

`test-connection` checks all of this except the `pg_hba.conf` line. A role with `REPLICATION` can copy the whole server, so protect its password and the backup files accordingly.

    dbbackup backup --config dbbackup.yaml                        # full
    dbbackup backup --config dbbackup.yaml --type incremental     # changes since the last backup
    dbbackup backup --config dbbackup.yaml --type differential    # changes since the last full

A full backup and those that build on it are a chain. The file name records the type and the parent, and `list` shows both; do not rename the files.

If an incremental or differential backup is not possible, a full one is made instead, with a warning in the log and in Slack. This happens when there is no earlier full backup, part of the chain is missing, the server has discarded its record of the changes (kept for 10 days by default, `wal_summary_keep_time`), or **the server has been started since the parent backup was taken**. So the first backup after a restart is a full one.

The last rule protects against PostgreSQL accepting an incremental backup on a server that was restored from an earlier point: in a test without it, the backup succeeded and restored to a corrupt database.

### Restoring

    dbbackup restore --config dbbackup.yaml --file <last backup wanted> --target ./restored

`--file` is any backup in a chain; the ones before it are found beside it, on disk or in S3, and all checksums are checked first. `--target` must be a new or empty directory. Then stop PostgreSQL, move its data directory aside, put the restored one in its place, owned by the `postgres` user with mode `0700`, and start it. The next backup of it is a full one.

`verify` checks the checksums of the whole chain and reads every archive. It does not combine them.

### Space and size

A backup needs free space in `storage.path` for an uncompressed copy of what it holds, which for a full backup is the whole server. A restore needs about twice the server's size beside `--target`.

An incremental backup holds the changed pages and some transaction log. On a test server with a 307 MB database, a full backup was 127 MB and took 5 s; after changing 999 rows, the incremental was 1.2 MB and took under 1 s. In another test, without running `VACUUM (FREEZE)` after loading the data, the first incremental was almost as large as the full backup.

## Incremental and differential backups (MySQL)

With `incremental: true` under `database`, backups are `.tar.zst` archives that form chains, with the same `--type`, file names, `list`, retention and S3 behaviour as for PostgreSQL. What they hold is different:

- A full backup is a `mysqldump` of `database.name` and the place in the server's binary log where the dump was taken. `mysqldump --source-data=2 --single-transaction` reads the place in the same snapshot as the data, so no change falls between the two.
- An incremental backup is the changes to `database.name` from the end of its parent to now, and a differential one from the end of the last full backup, read from the binary log by `mysqlbinlog` as SQL. Changes to other databases are not stored.

The server must be MySQL 8.4 or later with binary logging on, `binlog_format = ROW` and `gtid_mode = OFF` (the defaults of 8.4), and `mysqlbinlog` must be in `PATH`. The user needs `RELOAD` (or `FLUSH_TABLES`), `REPLICATION CLIENT` and `REPLICATION SLAVE` on `*.*`, besides the privileges listed under Permissions. `test-connection` checks all of this.

A full backup is made instead, with a warning in the log and in Slack, when:

- there is no earlier full backup, or part of the chain is missing;
- the server no longer has the binary log the changes start in (`binlog_expire_logs_seconds` is 30 days by default, and `PURGE BINARY LOGS` removes logs sooner), or its logs were reset;
- the server is another one than that of the parent backup (its `server_uuid` differs);
- a statement names the database but would be left out. `mysqlbinlog --database` drops a statement such as `CREATE TABLE shop.t (...)` run from a session that has no default database, and keeps it after `USE shop`. After each copy of the changes, the same range is read once more without the filter and compared, and nothing from that second read is stored. The check looks for the database name in statements, so it can also trigger on a statement that does not matter, which costs one extra full backup. Row changes (`INSERT`, `UPDATE`, `DELETE`) are always kept. The second read passes the whole server's log through `dbbackup`, which takes time on a busy server.

### Restoring

    dbbackup restore --config dbbackup.yaml --file <last backup wanted>

`--file` is any backup in a chain; the ones before it are found beside it, on disk or in S3, and all checksums are checked first. The dump is loaded and the changes are replayed in order into the running server. The target database must be empty, or `--force` replaces the objects that are in the full backup.

- The changes carry the name of their database, so a chain can only be restored into the database it came from. `--target` with another name is refused, except for a full backup alone. `--table` does not work with chains.
- The user needs `SUPER` or `REPLICATION_APPLIER`, or `BINLOG_ADMIN` with `SESSION_VARIABLES_ADMIN`, because row changes are replayed with `BINLOG` statements. Procedures, functions and triggers defined by another user need `SET_ANY_DEFINER`, and `SYSTEM_USER` as well when that user has it. These are checked before anything is changed.
- MySQL cannot roll back, so an error part way leaves the database half restored. Restore again into an emptied database.
- The uncompressed dump is unpacked into the temporary directory (`TMPDIR`), and a backup needs the same space in `storage.path`.

`verify` checks the checksums of the whole chain and reads every archive. It does not replay them.

## Encryption

With `encryption` in the config, every backup is encrypted with [age](https://age-encryption.org) after it is made, and before it is uploaded or counted as done. There are two ways, and one of them is required:

    # A public key: this machine can write backups but not read them.
    encryption:
      recipient: age1pq1...           # from age-keygen
      identity_file: ./key.txt        # the private key; only where backups are read

    # Or a passphrase, which both encrypts and decrypts.
    encryption:
      passphrase_env: BACKUP_PASSPHRASE   # or passphrase_file

Make a key with `age-keygen -o key.txt`; it prints the public key. `age-keygen` 1.4 makes post-quantum keys by default, and classic `age1...` keys also work. `identity_file` (or `identity_env`, which holds the `AGE-SECRET-KEY-...` line) is needed for `restore`, and for `verify` to check the contents. Leave it out of the config on the backup machine, and keep the key somewhere else. The passphrase is read like a database password.

- The file names do not change. Encrypted backups are recognised by the `age-encryption.org/v1` line at the start, so `list`, retention, chains and S3 work as before, and backups made before encryption was turned on can still be restored.
- The checksum file covers the encrypted file and is checked before anything is decrypted. `verify` without a key checks the checksum only and says so.
- A backup can be decrypted by hand: `age -d -i key.txt <file> | zstd -d` for SQLite and MySQL dumps (tested with age 1.4.0 and a SQLite backup); PostgreSQL and MongoDB backups need no `zstd -d`.
- **The plain backup exists on disk until it is encrypted**, in `storage.path` with mode `0600`, because the dump tools write files. Restore and `verify` write a decrypted copy to the temporary directory (`TMPDIR`) and remove it afterwards. Encryption protects what is stored and uploaded, not the machine that runs `dbbackup`. If encrypting fails, the plain backup is deleted and the backup fails.
- Incremental backups read their parent backup to find where to continue. With a `recipient` they therefore need `identity_file` or `identity_env` on the backup machine, and the config is refused without one. With a passphrase nothing else is needed. In tests, encrypted PostgreSQL and MySQL chains were restored and compared.
- Without the private key or passphrase a backup cannot be recovered. Nothing here stores a copy.
- The config file, the S3 object names, sizes and times are not encrypted.

## Scheduling

`dbbackup` has no scheduler of its own: systemd or cron runs `dbbackup backup`. Neither gives it your shell's environment, so use `password_file` or an environment file, and absolute paths for `storage.path`.

### systemd

[examples/dbbackup@.service](examples/dbbackup@.service) and [examples/dbbackup@.timer](examples/dbbackup@.timer) run `/etc/dbbackup/<name>.yaml` daily at 02:00 as the user `dbbackup`, and read variables from `/etc/dbbackup/<name>.env` if it exists. For a config called `shop.yaml`:

    sudo useradd --system --create-home --home-dir /var/lib/dbbackup dbbackup
    sudo install -m 755 dbbackup /usr/local/bin/
    sudo install -d -m 750 -g dbbackup /etc/dbbackup
    # add shop.yaml, and a password file that only dbbackup can read
    sudo cp examples/dbbackup@.service examples/dbbackup@.timer /etc/systemd/system/
    sudo systemctl daemon-reload
    sudo systemctl start dbbackup@shop.service        # one run, to check the setup
    sudo systemctl enable --now dbbackup@shop.timer

`journalctl -u dbbackup@shop` shows the runs and `systemctl list-timers` the next one. A run missed while the machine was off is made at the next start. By systemd's rules, a service that is still running is not started a second time.

The units were tested as user units (`systemctl --user`) with the paths changed; the steps above, as system units, have not been run.

For incremental backups, also copy `dbbackup-incr@.service` and `dbbackup-incr@.timer`, enable `dbbackup-incr@shop.timer`, and move the full backup to Sundays with `sudo systemctl edit dbbackup@shop.timer`:

    [Timer]
    OnCalendar=
    OnCalendar=Sun *-*-* 02:00:00

These two files passed `systemd-analyze verify` but have not been run by a timer.

### cron

See [examples/crontab](examples/crontab). `flock` skips a run while the previous one is still going. The command line was tested with an empty environment, not from cron itself.

## Retention

Nothing is deleted unless the config says so:

    retention:
      local:                # files in storage.path
        keep_last: 3
      s3:                   # objects in the bucket
        keep_last: 7
        keep_days: 30

A backup is kept if either `keep_last` or `keep_days` covers it, so the example keeps at least 7 in the bucket, and more if more are under 30 days old. Age comes from the time in the file name.

- A chain is kept or deleted as a whole: if a rule keeps one backup of it, all of it stays. `keep_last: 1` with a weekly full backup keeps the whole current week.
- `backup` deletes old backups after the new one is stored. `prune` does it on its own, and `prune --dry-run` only prints what would go.
- The newest backup is never deleted, and a failed backup deletes nothing.
- With S3 configured, a local file is deleted only if the bucket holds a backup of the same name and size. A backup whose upload failed therefore stays, with a warning on every run. Keep at least as many in the bucket as on disk, or the extra local files are never deleted.
- Backups are matched by database name. Give two databases with the same name different `storage.path` directories and S3 prefixes.
- If deleting fails, `backup` exits 1 and says that the new backup is saved.
- In a bucket with versioning or Object Lock, deleting only hides a backup: the old version stays and still costs money, and Object Lock keeps it from being removed until the lock ends. Neither has been tested.

## Slack notifications

    notifications:
      slack:
        webhook_env: SLACK_WEBHOOK     # or webhook_file: ./slack.webhook
        on: failure                    # default; or always

The value is the address of a Slack [incoming webhook](https://api.slack.com/messaging/webhooks). Anyone who has it can post, so it cannot be written in the config file. `dbbackup test-notification` sends a test message.

Only `backup` sends messages. A failure message includes the error text, which can quote what the database reported. If Slack cannot be reached, or the webhook cannot be read, the error is logged and the exit code stays that of the backup. Nothing is sent if the config file itself is invalid, or if the job never runs.

Tested against a local stand-in server, **not against Slack itself**.

## Checksums, verify and list

Every backup gets a `<file>.sha256` file with its SHA-256, readable by `sha256sum -c` in the backup directory. Keep the two files together when copying or renaming.

`restore` and `verify` compare the checksum first, so a damaged file is rejected before anything is changed. Backups without a `.sha256` file, such as those from earlier versions, are accepted with a warning.

`verify` checks the checksum and then reads the backup (integrity check for SQLite, a full read of the dump or archive for the others). It needs no server or password. It does not restore into a database, so it does not prove that a restore will succeed.

A checksum detects accidental damage. Someone who can change a backup can also change its checksum.

`list` shows the backups of the configured database in `storage.path`, newest first, and counts unfinished `.partial` files.

## Permissions

SQLite: the database directory must be writable by the user running the backup, because SQLite may need to create `-wal` and `-shm` files there.

PostgreSQL:

    -- backup only
    GRANT pg_read_all_data TO backup_user;
    -- restore: make the user the owner of the target database
    ALTER DATABASE shop OWNER TO backup_user;

MySQL:

    -- backup
    GRANT SELECT, SHOW VIEW, TRIGGER, EVENT ON shop.* TO backup_user;
    GRANT SHOW_ROUTINE ON *.* TO backup_user;
    -- restore
    GRANT ALL ON shop.* TO backup_user;
    -- incremental backups: also, for backup
    GRANT RELOAD, REPLICATION CLIENT, REPLICATION SLAVE ON *.* TO backup_user;
    -- and for restoring them
    GRANT BINLOG_ADMIN, SESSION_VARIABLES_ADMIN ON *.* TO backup_user;

`mysqldump` exits successfully but leaves out triggers without `TRIGGER`, and procedures and functions without `SHOW_ROUTINE`, so `backup` refuses to run without them.

MongoDB, using built-in roles:

    db.createUser({user: "backup_user",  pwd: passwordPrompt(), roles: ["backup"]})
    db.createUser({user: "restore_user", pwd: passwordPrompt(), roles: ["restore"]})

`dbOwner` on the database is enough to restore plain collections, indexes and views. Stored JavaScript, time series collections and validation rules need the `restore` role, granted directly. `dbOwner` cannot back up time series collections.

## Restoring

Stop the application first. Anything it wrote after the backup was taken is lost. The target database must already exist for PostgreSQL and MySQL.

Without `--force`, `restore` refuses a SQLite file that exists or a server database that is not empty. With `--force`:

| Database | What is replaced | If it fails part way |
|----------|------------------|----------------------|
| SQLite | the whole database | unchanged |
| PostgreSQL | objects that are in the backup; others stay | unchanged (one transaction) |
| MySQL | objects that are in the backup; others stay | **half restored** |
| MongoDB | collections that are in the backup; others stay | **half restored** |

### SQLite

Overwriting goes through SQLite's backup API. It fails, leaving the target unchanged, if another process holds a lock for more than 10 seconds, or if the target is in WAL mode and its page size differs from the backup's. Restore to a new path with `--target` in those cases, or if the target is damaged.

A database restored to a new path has mode `0600` and is in `delete` journal mode, even if the source used WAL. Run `PRAGMA journal_mode=WAL` if the application does not set it itself.

### PostgreSQL

Ownership and grants are restored as they were, which requires those roles to exist and the restoring user to be a member of them. `--no-owner` gives every object to the restoring user and restores no grants.

A forced restore fails, and changes nothing, if an object outside the backup depends on one inside it. Extensions that only a superuser may create need a superuser.

A server older than 17 needs client tools of its own version. `pg_restore` 17 and later cannot restore into it, so `test-connection` and `backup` refuse the combination. On Debian and Ubuntu:

    PATH=/usr/lib/postgresql/16/bin:$PATH dbbackup backup --config dbbackup.yaml

### MySQL

Before changing anything, `restore` checks two permissions that would otherwise stop it half way:

- Triggers and functions need `SUPER` when binary logging is on (the default), unless the server has `log_bin_trust_function_creators=1`.
- Views, triggers, routines and events defined by another user need `SET_ANY_DEFINER`.

Other errors, such as a full disk, can still leave the database half restored. Restoring into a new, empty database and switching the application over avoids this.

### MongoDB

The target name can differ from the one in the backup. `restore` stops at the first document or index that fails. A user with the `restore` role also restores documents that a validation rule would now reject.

With `--force`, the `system.js` collection of the target is replaced as a whole if the backup has one.

## Restoring single tables

    dbbackup restore --config dbbackup.yaml --file <backup> --table users --table orders --force

`--table` restores only the named tables, or collections for MongoDB, each with its indexes and triggers. It can be repeated.

- A table that does not exist in the target is created. One that exists needs `--force` and is replaced, not merged.
- A name that is not in the backup stops the restore before anything changes; the error lists the names there are.
- PostgreSQL names are `table` (in schema `public`) or `schema.table`, with exact case and no quotes. A name containing a dot needs its schema.
- Views, functions and procedures cannot be selected. Neither can partitioned PostgreSQL tables, SQLite virtual tables (such as full-text search) or MongoDB stored JavaScript.
- The whole backup is read, and downloaded in full from S3.

| Database | Tables linked by foreign keys | If it fails part way |
|----------|-------------------------------|----------------------|
| SQLite | restore fails if a restored table would be left with broken links that the backup does not have | unchanged |
| PostgreSQL | other tables' keys are dropped, added again and checked; a row they cannot satisfy fails the restore | unchanged |
| MySQL | **not checked: other tables can be left pointing at rows that no longer exist.** A warning names them | **table half restored** |
| MongoDB | no foreign keys | **collection half restored** |

PostgreSQL:

- Views in the target that read a replaced table are created again from the backup. A view that is not in the backup stops the restore.
- Types, functions and sequences that the table uses but does not own must already exist in the target.
- `DROP TABLE ... CASCADE` also removes views and other tables' foreign keys. Restoring the table adds the keys back, but not the views.
- The table's SQL is written uncompressed next to the backup file while restoring, so there must be free space for it.

## S3 storage

    storage:
      path: ./backups           # backups are built here, then uploaded
      s3:
        bucket: my-backups
        prefix: shop            # optional
        region: ap-south-1      # or from your AWS settings
        endpoint: http://...    # only for S3-compatible servers, not AWS

Credentials cannot be written in the config file. They are found the way the `aws` command finds them: environment variables, `~/.aws` (with `AWS_PROFILE`), or the IAM role of the machine. The bucket must exist.

`backup` checks the bucket before dumping, builds and checks the file in `storage.path`, uploads it with its `.sha256` file, and compares the size the server reports. It prints the `s3://` address. The local copy is kept; see [Retention](#retention). If the upload fails, the command exits 1 and the local file is still there. Existing objects are not overwritten.

With S3 configured, `list` shows the bucket, not the local directory. `verify` and `restore` accept an address:

    dbbackup restore --config dbbackup.yaml --file s3://my-backups/shop/app_20261214T120600Z.db.zst --force

The file is downloaded into `storage.path`, used and removed, so there must be free space for it.

Permissions the tool needs:

    {
      "Version": "2012-10-17",
      "Statement": [
        {"Effect": "Allow", "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::my-backups"},
        {"Effect": "Allow", "Resource": "arn:aws:s3:::my-backups/*",
         "Action": ["s3:PutObject", "s3:GetObject", "s3:AbortMultipartUpload", "s3:DeleteObject"]}
      ]
    }

`s3:DeleteObject` is used by retention, and to remove the checksum file after a failed upload. This policy has not been tried against AWS.

Add a lifecycle rule to the bucket that aborts incomplete multipart uploads after a few days. A process that is killed with SIGKILL, or loses the network, cannot clean up its upload, and AWS charges for the stored parts.

Tested with SeaweedFS 4.57 using keys from environment variables and from a profile, **not with AWS itself**. IAM roles and SSO profiles are untested.

A backup whose upload failed is only on disk: `list` does not show it and no command uploads it later. Copy it and its `.sha256` file with `aws s3 cp`, or pass the local path to `verify` and `restore`.

## Exit codes

| Code | Meaning |
|------|---------|
| 0 | Success |
| 1 | The operation failed |
| 2 | Invalid command line or configuration |
| 130 | Stopped by SIGINT |
| 143 | Stopped by SIGTERM |

## Limitations

- Checksums are not signatures; deliberate changes to a backup are not detected. Encryption does not change that: someone who can replace both a backup and its `.sha256` file can replace it with their own.
- Incremental backups are for PostgreSQL and MySQL only. A restored PostgreSQL data directory has been started on a test server, not put in place of an installed one, and backups from a standby or across a timeline change have not been tried.
- Users, roles and server-wide settings are not part of a backup.
- MySQL incremental backups: only MySQL 8.4 was tried, and only a single server. Replicas, GTID mode, encrypted binary logs and MySQL 8.0 are untested or unsupported.
- MySQL backups are only consistent for InnoDB tables, and schema changes during a backup can make it fail or be inconsistent.
- MongoDB: single servers only (no sharded clusters), no connection strings such as `mongodb+srv://`, and no TLS settings.
- S3 storage has not been tested against AWS. Google Cloud Storage and Azure are not supported.
- An `http://` S3 endpoint sends backups unencrypted.
- TLS settings are left to the client tools' defaults.
- If `dbbackup` is killed with SIGKILL, the client tool keeps running, and a MySQL or MongoDB password file can remain in the temporary directory.
- If the process is killed with SIGKILL or the machine loses power, files or directories with `.partial` in their name (for incremental backups and restores these can hold a full copy of the server), or a `.sha256` file with no backup beside it, can remain in the backup directory. They are safe to delete when no backup is running.
- Backup names have one-second resolution. A second backup of the same database within the same second fails with "already exists".
- Only tested on Linux.

## Tests

    go test ./...

This skips the PostgreSQL, MySQL, MongoDB and S3 tests. The CI workflow (`.github/workflows/ci.yml`) runs only this, plus `gofmt`, `go vet` and a build for every release platform, so run the server tests by hand before a release. To run them:

    docker compose -f compose.test.yaml up -d --wait
    DBBACKUP_TEST_SERVERS=1 go test -count=1 ./...
    docker compose -f compose.test.yaml down
