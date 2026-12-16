package main

import (
	"context"
	"database/sql"
	"io"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

func runDatabase(dsn string, output io.Writer) int {
	var report totals
	readDatabase(dsn, &report)
	return report.write(output)
}

func readDatabase(dsn string, report *totals) {
	defer func() {
		if recover() != nil {
			// A driver or reader panic must not print connection or input data.
			*report = totals{DatabaseErrors: 1}
		}
	}()
	db := openReplayDatabase(dsn)
	defer func() { _ = db.Close() }()

	err := persistence.ReadMatchingDiagnosticSnapshot(context.Background(), db, func(saved persistence.MatchingDiagnosticDatabaseRow) {
		report.Rows++
		report.addRow(row{
			Kind: saved.Kind, Members: saved.Members, Evidence: saved.Evidence,
			databaseArtist: saved.Artist, historical: saved.Historical,
		})
	})
	if err != nil {
		*report = totals{DatabaseErrors: 1}
	}
}

func openReplayDatabase(dsn string) *bun.DB {
	sqldb := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn)))
	sqldb.SetMaxOpenConns(1)
	return bun.NewDB(sqldb, pgdialect.New())
}
