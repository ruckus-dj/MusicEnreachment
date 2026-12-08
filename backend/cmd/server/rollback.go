package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/uptrace/bun/migrate"
)

// rollback requires the application to be stopped. River owns its own schema lifecycle.
func rollback(ctx context.Context, databaseURL string) error {
	if strings.TrimSpace(databaseURL) == "" {
		return errors.New("DATABASE_URL is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(databaseURL))), pgdialect.New())
	defer func() { _ = db.Close() }()
	collection, err := migrations.Collection()
	if err != nil {
		return err
	}
	migrator := migrate.NewMigrator(db, collection, migrate.WithMarkAppliedOnSuccess(true))
	if err := migrator.Init(ctx); err != nil {
		return err
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		return err
	}
	log.Printf("rolled back application migration group: %s", group)
	return nil
}
