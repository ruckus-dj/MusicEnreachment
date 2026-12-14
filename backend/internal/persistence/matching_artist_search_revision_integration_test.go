//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestArtistSearchRevisionExplicitGenerationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(statement, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DROP FUNCTION IF EXISTS invalidate_artist_search() CASCADE`)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_base_url','https://provider.invalid')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	providerID, sourceID := uuid.New(), uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES (?,?)`, providerID, "artist-search-revision-test")
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,?,'https://provider.invalid','artist-search-test')`, sourceID, providerID, "artist-search-revision-test")

	newRun := func() uuid.UUID {
		t.Helper()
		runID := uuid.New()
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,'matching_evaluation_v1','queued','waiting_provider','{}')`, runID)
		exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
				grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state)
			VALUES (?,?,?,?,'{}',1,1,?,'artist-search-test','matching-rapidfuzz-v1','queued')`,
			runID, runID, runID.String(), make([]byte, 32), sourceID)
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return createArtistSearchRevision(ctx, tx, runID)
		}); err != nil {
			t.Fatal(err)
		}
		return runID
	}
	runID, unrelatedID, groupID := newRun(), newRun(), uuid.New()
	exec(`INSERT INTO incoming_matching_generation(group_id,current_run_id,requested_generation,high_water) VALUES (?,?,1,1)`, groupID, runID)
	revision := func(id uuid.UUID) int64 {
		t.Helper()
		var revision int64
		if err := db.NewRaw(`SELECT revision FROM artist_search_revision WHERE run_id=?`, id).Scan(ctx, &revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	observed, unrelated := revision(runID), revision(unrelatedID)
	update := func(ctx context.Context, tx bun.IDB, from, to int64) (int64, error) {
		result, err := artistSearchWrite(tx, artistSearchGenerationMutation,
			`UPDATE incoming_matching_generation SET requested_generation=? WHERE group_id=? AND requested_generation=?`,
			to, groupID, from).Exec(ctx)
		if err != nil {
			return 0, err
		}
		return result.RowsAffected()
	}
	if n, err := update(ctx, db, 0, 5); n != 0 || err != nil || revision(runID) != observed {
		t.Fatalf("guard miss: changed=%d err=%v revision=%d", n, err, revision(runID))
	}

	stale := mandatoryArtistSearchScope{RunID: runID, Revision: observed}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{groupID}); err != nil {
			return err
		}
		_, err := update(ctx, tx, 2, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if revision(runID) != observed+2 || revision(unrelatedID) != unrelated {
		t.Fatalf("ABA change: selected=%d (was %d) unrelated=%d (was %d)", revision(runID), observed, revision(unrelatedID), unrelated)
	}
	if err := db.RunInTx(ctx, nil, stale.confirm); !errors.Is(err, ErrMandatoryArtistSearchStale) {
		t.Fatalf("confirm pre-ABA observation: %v", err)
	}

	fresh := mandatoryArtistSearchScope{RunID: runID, Revision: revision(runID)}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := update(ctx, tx, 1, 2); err != nil {
			return err
		}
		return fresh.confirm(ctx, tx)
	}); err != nil {
		t.Fatalf("confirm after own provisional write: %v", err)
	}

	beforeParentChange := revision(runID)
	repo := NewSetupManagerRepository(db)
	if err := repo.TransitionOperation(ctx, runID, func(operation *Operation) error {
		operation.Attempt++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := revision(runID); got != beforeParentChange+1 || revision(unrelatedID) != unrelated {
		t.Fatalf("parent update: selected=%d (was %d) unrelated=%d (was %d)", got, beforeParentChange, revision(unrelatedID), unrelated)
	}

	beforeSettingChange := revision(runID)
	for _, value := range []string{"https://provider.invalid", "https://different.invalid"} {
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return writeMusicBrainzAwareSetting(ctx, tx, "musicbrainz_base_url", value)
		}); err != nil {
			t.Fatal(err)
		}
		want := beforeSettingChange
		if value == "https://different.invalid" {
			want++
		}
		if got := revision(runID); got != want {
			t.Fatalf("write setting %s: revision=%d, want %d", value, got, want)
		}
	}
	if got := revision(unrelatedID); got != unrelated+1 {
		t.Fatalf("shared configuration invalidation: revision=%d, want %d", got, unrelated+1)
	}
}
