//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingLocalRecheckDueRecoveryPostgreSQL(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	repo := NewIncomingMatchCandidateRepository(db).WithRiverInserter(client)
	config := uuid.NewString()
	if err := NewSettingsRepository(db).Set(ctx, "musicbrainz_config_identity", config); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	addObligation := func() uuid.UUID {
		t.Helper()
		id := uuid.New()
		op := &Operation{ID: uuid.New(), Kind: "matching_evaluation_v1", State: "queued", Stage: "queued",
			InputSnapshot: json.RawMessage(`{}`), Attempt: 1}
		if err := NewSetupManagerRepository(db).CreateOperation(ctx, op); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO matching_local_recheck
			(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot)
			VALUES (?,?,'waiting',?,'{"version":1}')`, id, op.ID, due); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := addObligation()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return enqueueMatchingLocalRecheckDueTx(ctx, tx, client, id, due)
	}); err != nil {
		t.Fatal(err)
	}
	var scheduled time.Time
	if err := db.NewRaw(`SELECT scheduled_at FROM river_job WHERE kind=? AND args->>'recheck_id'=?`,
		MatchingLocalRecheckDueJobKind, id.String()).Scan(ctx, &scheduled); err != nil || !scheduled.Equal(due) {
		t.Fatalf("initial scheduled_at = %v, %v; want %v", scheduled, err, due)
	}
	next := due.Add(2 * time.Hour)
	target := MatchingLocalRecheckTarget{ID: id, Next: due, ProviderConfigurationIdentity: config}
	if err := repo.PostponeMatchingLocalRecheck(ctx, target, next); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT scheduled_at FROM river_job WHERE kind=? AND args->>'recheck_id'=?
		AND (args->>'due_at')::timestamptz=?`, MatchingLocalRecheckDueJobKind, id.String(), next).Scan(ctx, &scheduled); err != nil || !scheduled.Equal(next) {
		t.Fatalf("postponed scheduled_at = %v, %v; want %v", scheduled, err, next)
	}
	if err := repo.PostponeMatchingLocalRecheck(ctx, target, next.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var jobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'recheck_id'=?`, MatchingLocalRecheckDueJobKind, id.String()).Scan(ctx, &jobs); err != nil || jobs != 2 {
		t.Fatalf("stale postponement created jobs: %d, %v", jobs, err)
	}

	missing := addObligation()
	count, err := repo.CatchUpMatchingLocalRecheckDueJobs(ctx, 10)
	if err != nil || count != 1 {
		t.Fatalf("catch-up = %d, %v; want 1", count, err)
	}
	if err := db.NewRaw(`SELECT scheduled_at FROM river_job WHERE kind=? AND args->>'recheck_id'=?`,
		MatchingLocalRecheckDueJobKind, missing.String()).Scan(ctx, &scheduled); err != nil || !scheduled.Equal(due) {
		t.Fatalf("catch-up scheduled_at = %v, %v", scheduled, err)
	}

	for _, kind := range []string{MatchingLocalRecheckFetchJobKind, MatchingLocalRecheckSettlementJobKind} {
		t.Run(kind, func(t *testing.T) {
			obligation := addObligation()
			var jobID int64
			if err := db.NewRaw(`INSERT INTO river_job (kind,state,finalized_at,args)
				VALUES (?,'discarded',now(),jsonb_build_object('recheck_id',?::text,'due',?::text,'configuration_identity',?::text))
				RETURNING id`, kind, obligation.String(), due.Format(time.RFC3339Nano), config).Scan(ctx, &jobID); err != nil {
				t.Fatal(err)
			}
			created, err := repo.RecoverMatchingLocalRecheckForTerminalJob(ctx, jobID)
			if err != nil || created {
				t.Fatalf("unchanged poison recovery = %v, %v", created, err)
			}
			count, err := repo.CatchUpMatchingLocalRecheckDueJobs(ctx, 10)
			if err != nil || count != 0 {
				t.Fatalf("poison catch-up = %d, %v", count, err)
			}
			newConfig := uuid.NewString()
			if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, newConfig); err != nil {
				t.Fatal(err)
			}
			created, err = repo.RecoverMatchingLocalRecheckForTerminalJob(ctx, jobID)
			if err != nil || !created {
				t.Fatalf("stale recovery = %v, %v", created, err)
			}
			created, err = repo.RecoverMatchingLocalRecheckForTerminalJob(ctx, jobID)
			if err != nil || created {
				t.Fatalf("duplicate recovery = %v, %v", created, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now()
				WHERE kind=? AND args->>'recheck_id'=?`, MatchingLocalRecheckDueJobKind, obligation.String()); err != nil {
				t.Fatal(err)
			}
			created, err = repo.RecoverMatchingLocalRecheckForTerminalJob(ctx, jobID)
			if err != nil || created {
				t.Fatalf("completed successor recovery = %v, %v", created, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, config); err != nil {
				t.Fatal(err)
			}
		})
	}
	stale := addObligation()
	var terminalID int64
	if err := db.NewRaw(`INSERT INTO river_job (kind,state,finalized_at,args)
		VALUES (?,'completed',now(),jsonb_build_object('recheck_id',?::text,'due',?::text,'configuration_identity',?::text))
		RETURNING id`, MatchingLocalRecheckFetchJobKind, stale.String(), due.Format(time.RFC3339Nano), uuid.NewString()).Scan(ctx, &terminalID); err != nil {
		t.Fatal(err)
	}
	count, err = repo.RecoverMatchingLocalRecheckTerminals(ctx, 10)
	if err != nil || count != 1 {
		t.Fatalf("terminal catch-up = %d, %v; want 1", count, err)
	}
	count, err = repo.RecoverMatchingLocalRecheckTerminals(ctx, 10)
	if err != nil || count != 0 {
		t.Fatalf("repeated terminal catch-up = %d, %v", count, err)
	}
}
