//go:build integration

package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMandatoryArtistSearchBudgetMigrationBackfillsOnlyFrozenOwner(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, publicationNativeRecoveryRearmMigration)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}

	provider, source, run := uuid.New(), uuid.New(), uuid.New()
	owner, interactive := uuid.New(), uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'test','https://musicbrainz.example/ws/2','test')`, source, provider)
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'matching_evaluation_v1','queued','queued','{}')`, run)
	for _, id := range []uuid.UUID{owner, interactive} {
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,provider_cache_key)
			VALUES (?,'provider_artist_search','queued','queued','{}',?,'test','artist-search:0:1:Example')`, id, source)
	}
	exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state)
		VALUES (?,?,?,?,'{"intent":"automatic_artist_acquisition","mode":"automatic"}',0,0,?,'test','test','queued')`,
		run, run, run.String(), make([]byte, 32), source)
	// No dependency remains to prove liveness. The migration must still mark
	// the initial operation so it cannot fall back to interactive dispatch.
	exec(`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase)
		VALUES (?,2,jsonb_build_object('initial_provider_inputs',jsonb_build_array(jsonb_build_object('operation_id',?::text))),?,'admitted')`,
		run, owner, make([]byte, 32))
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{owner, interactive} {
		var mandatory bool
		if err := db.NewRaw(`SELECT mandatory_artist_search FROM operation WHERE id=?`, id).Scan(ctx, &mandatory); err != nil || mandatory != (id == owner) {
			t.Fatalf("backfilled %s: mandatory=%v, err=%v; want %v", id, mandatory, err, id == owner)
		}
	}
}
