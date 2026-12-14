# Test server only: allow the replication connections that pg_basebackup makes.
echo "host replication all all scram-sha-256" >> "$PGDATA/pg_hba.conf"
