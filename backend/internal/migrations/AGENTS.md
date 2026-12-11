# Migrations

Embedded Bun migrations apply at server startup. The application baseline is
for fresh databases; it does not upgrade a superseded migration history. Use
paired `.tx.up.sql` and `.tx.down.sql` files. Rollbacks are atomic, preserve
River's schema, and refuse to discard retained recovery authority.
