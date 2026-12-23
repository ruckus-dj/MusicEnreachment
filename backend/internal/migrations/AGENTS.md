# Migrations

Keep one embedded Bun baseline pair for a fresh development database.
Edit the current definitions in `20261214001400_baseline.tx.up.sql` and
the ownership and rollback guards in `20261214001400_baseline.tx.down.sql`
together with callers and tests. Do not append incremental migrations,
backfill old data, or maintain readers for superseded formats.

Test installation on an empty synthetic database, idempotent startup, clean
rollback and atomic refusal with retained data or recovery obligations.
Preserve River's schema and data. A schema change never authorizes a stand
reset. Keep settings, downloads and the control inputs required for M14 safe.
