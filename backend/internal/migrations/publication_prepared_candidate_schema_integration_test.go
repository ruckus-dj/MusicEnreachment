//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationPreparedCandidateSchemaPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.Open(t)
	testpostgres.Reset(t, database)
	ctx := context.Background()
	if err := migrations.Apply(ctx, database); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	var columns int
	if err := database.NewRaw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name='track_publication_attempt'
		AND column_name='prepared_candidate' AND data_type='jsonb' AND is_nullable='YES'`).Scan(ctx, &columns); err != nil || columns != 1 {
		t.Fatalf("nullable prepared_candidate JSONB column count = %d, %v; want one", columns, err)
	}
	var constraints int
	if err := database.NewRaw(`SELECT count(*) FROM pg_constraint
		WHERE conrelid='public.track_publication_attempt'::regclass
		AND conname='track_publication_attempt_prepared_candidate_object'`).Scan(ctx, &constraints); err != nil || constraints != 1 {
		t.Fatalf("prepared_candidate object constraint count = %d, %v; want one", constraints, err)
	}
	if _, err := database.ExecContext(ctx, `CREATE TABLE current_first_shape
		(LIKE track_publication_attempt INCLUDING DEFAULTS INCLUDING CONSTRAINTS)`); err != nil {
		t.Fatal(err)
	}
	candidate := `{"output_path":"/media","directory_name":"` + uuid.NewString() + `","file_name":"candidate.m4a",
		"result":{},"inputs_digest":"` + strings.Repeat("a", 64) + `"}`
	for _, test := range []struct {
		name                             string
		kind                             string
		expected, scope, start, prepared any
		constraint                       string
	}{
		{name: "legacy receipt", kind: "audio", prepared: candidate},
		{name: "ready for claim", kind: "audio", scope: "{}"},
		{name: "prepared from start", kind: "audio", scope: "{}", start: "{}", prepared: candidate},
		{name: "start without scope", kind: "audio", start: "{}", constraint: "track_publication_attempt_current_first_start_check"},
		{name: "prepared without start", kind: "audio", scope: "{}", prepared: candidate, constraint: "track_publication_attempt_current_first_start_check"},
		{name: "scope on overwrite", kind: "audio", expected: uuid.New(), scope: "{}", constraint: "track_publication_attempt_current_first_scope_check"},
		{name: "scope on rewrite", kind: "rewrite", scope: "{}", constraint: "track_publication_attempt_current_first_scope_check"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := database.ExecContext(ctx, `INSERT INTO current_first_shape
				(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest,
				 expected_generation,current_first_scope,current_first_start,prepared_candidate)
				VALUES (?,?,?,?,?,'queued','{}','{}',?,?::jsonb,?::jsonb,?::jsonb)`,
				uuid.New(), uuid.New(), uuid.New(), uuid.New(), test.kind, test.expected, test.scope, test.start, test.prepared)
			if test.constraint == "" && err != nil || test.constraint != "" && (err == nil || !strings.Contains(err.Error(), test.constraint)) {
				t.Fatalf("constraint = %q; error = %v", test.constraint, err)
			}
		})
	}
}

func TestPublicationPreparedCandidateRollbackRefusesRetainedAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.Open(t)
	testpostgres.Reset(t, database)
	ctx := context.Background()
	if err := migrations.Apply(ctx, database); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	releaseID, trackID, positionID, operationID, epoch, artistID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id) VALUES (?)`, artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'prepared candidate rollback')`, releaseID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, releaseID, artistID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'prepared candidate rollback')`, trackID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`, positionID, releaseID, trackID); err != nil {
		t.Fatal(err)
	}
	if err := database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,'publish_track_v1','queued','queued',jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'))`,
			operationID, positionID, epoch); err != nil {
			return err
		}
		candidate := `{"output_path":"/media","directory_name":"` + uuid.NewString() + `","file_name":"candidate.m4a",
			"result":{},"inputs_digest":"` + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + `"}`
		_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
			(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest,prepared_candidate)
			VALUES (?,?,?,?,'audio','queued','{}','{}',?::jsonb)`,
			operationID, positionID, epoch, uuid.New(), candidate)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `UPDATE track_publication_attempt
		SET prepared_candidate=prepared_candidate || '{"file_identity":{"volume":"36","file_id":"154"}}'::jsonb
		WHERE operation_id=?`, operationID); err == nil {
		t.Fatal("prepared candidate accepted a native filesystem identifier")
	}
	if _, err := migrations.RollbackLastGroup(ctx, database); err == nil {
		t.Fatal("rollback discarded retained prepared candidate authority")
	}
	var retained bool
	if err := database.NewRaw(`SELECT to_regclass('public.track_publication_attempt') IS NOT NULL`).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("attempt table after refused rollback = %t, %v", retained, err)
	}
	var file string
	if err := database.NewRaw(`SELECT prepared_candidate->>'file_name' FROM track_publication_attempt WHERE operation_id=?`, operationID).Scan(ctx, &file); err != nil || file != "candidate.m4a" {
		t.Fatalf("prepared candidate after refused rollback = %q, %v; want retained", file, err)
	}
}
