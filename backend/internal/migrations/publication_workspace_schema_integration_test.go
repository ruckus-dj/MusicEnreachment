//go:build integration

package migrations_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestPublicationWorkspaceMigrationWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	applyMigrationsThrough(t, db, sourceAnalysisArtifactVersionMigration)
	if relationName(t, db, "publication_workspace") != nil {
		t.Fatal("publication workspace table already present in prior migrations")
	}
	applyMigrationsThrough(t, db, publicationWorkspaceMigration)

	leaf := "analysis/.publication-staging/" + uuid.NewString()
	insert := func(root string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO publication_workspace
			(id,root_path,relative_path,kind,operation_id,application_attempt,river_job_id,river_attempt,claim_uuid,epoch,position_id,candidate_generation)
			VALUES (?,?,?,'prepared',?,1,1,1,?,?,?,?)`, uuid.New(), root, leaf, uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New())
		return err
	}
	if err := insert("/media"); err != nil {
		t.Fatal(err)
	}
	if err := insert("/media"); err == nil {
		t.Fatal("migration allowed duplicate root and relative path with a different epoch")
	}
	if err := insert("/old-media"); err != nil {
		t.Fatalf("registration path under a distinct root was rejected: %v", err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard live publication workspace registrations") {
		t.Fatalf("rollback with live registrations = %v; want refusal", err)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM publication_workspace`).Scan(ctx, &count); err != nil || count != 2 {
		t.Fatalf("rollback refusal did not retain registrations: %d, %v", count, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM publication_workspace`); err != nil {
		t.Fatal(err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{publicationWorkspaceMigration}, "rolled back")
	if relationName(t, db, "publication_workspace") != nil {
		t.Fatal("publication workspace table still present after rollback")
	}
	if relationName(t, db, "source_analysis_artifact") == nil {
		t.Fatal("previous migration's source analysis artifact table was removed")
	}
}
