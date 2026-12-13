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

func TestPublicationWorkspaceBootstrapMigrationWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	applyMigrationsThrough(t, db, publicationWorkspaceMigration)

	insert := func() uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO publication_workspace
			(id,root_path,relative_path,kind,operation_id,application_attempt,river_job_id,river_attempt,claim_uuid,epoch,position_id,candidate_generation)
			VALUES (?,'/media',?,'prepared',?,1,1,1,?,?,?,?)`, id, "analysis/.publication-staging/"+id.String(),
			uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldID := insert()
	applyMigrationsThrough(t, db, publicationWorkspaceBootstrapMigration)

	var unconfirmed bool
	if err := db.NewRaw(`SELECT NOT directory_created AND marker_size_bytes IS NULL AND marker_mtime IS NULL
		FROM publication_workspace WHERE id=?`, oldID).Scan(ctx, &unconfirmed); err != nil || !unconfirmed {
		t.Fatalf("existing row unconfirmed = %t, %v", unconfirmed, err)
	}
	id := insert()
	for _, update := range []string{
		`marker_size_bytes=0, marker_mtime=now()`,
		`directory_created=true, marker_size_bytes=0`,
		`directory_created=true, marker_mtime=now()`,
		`directory_created=true, marker_size_bytes=-1, marker_mtime=now()`,
	} {
		if _, err := db.ExecContext(ctx, `UPDATE publication_workspace SET `+update+` WHERE id=?`, id); err == nil {
			t.Errorf("accepted invalid checkpoint update: %s", update)
		}
	}
	for _, update := range []string{`directory_created=true`, `marker_size_bytes=0, marker_mtime=now()`} {
		if _, err := db.ExecContext(ctx, `UPDATE publication_workspace SET `+update+` WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := migrations.RollbackLastGroup(ctx, db); err == nil ||
			!strings.Contains(err.Error(), "cannot discard live publication workspace bootstrap checkpoints") {
			t.Fatalf("rollback after %s = %v; want refusal", update, err)
		}
	}
	var retained bool
	if err := db.NewRaw(`SELECT directory_created AND marker_size_bytes=0 AND marker_mtime IS NOT NULL
		FROM publication_workspace WHERE id=?`, id).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("checkpoint retained = %t, %v", retained, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM publication_workspace WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{publicationWorkspaceBootstrapMigration}, "rolled back")
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM publication_workspace WHERE id=?`, oldID).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("unconfirmed registration retained = %d, %v", count, err)
	}
}
