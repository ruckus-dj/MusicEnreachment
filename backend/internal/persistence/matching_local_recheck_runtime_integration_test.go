//go:build integration

package persistence

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCatchUpMatchingLocalRecheckDueJobsSkipsActiveHandoffsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	repository := NewIncomingMatchCandidateRepository(db).WithRiverInserter(client)
	operations := NewSetupManagerRepository(db)
	configuration := uuid.NewString()
	if err := NewSettingsRepository(db).Set(ctx, "musicbrainz_config_identity", configuration); err != nil {
		t.Fatal(err)
	}

	firstDue := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	addRecheck := func(due time.Time) uuid.UUID {
		t.Helper()
		id := uuid.New()
		operation := &Operation{
			ID: uuid.New(), Kind: "matching_evaluation_v1", State: "queued", Stage: "queued",
			InputSnapshot: json.RawMessage(`{}`), Attempt: 1,
		}
		if err := operations.CreateOperation(ctx, operation); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO matching_local_recheck
			(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot)
			VALUES (?,?,'waiting',?,'{"version":1}')`, id, operation.ID, due); err != nil {
			t.Fatal(err)
		}
		return id
	}
	addDelivery := func(args river.JobArgs) {
		t.Helper()
		payload, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO river_job (kind,args) VALUES (?,?::jsonb)`,
			args.Kind(), string(payload)); err != nil {
			t.Fatal(err)
		}
	}
	addHandoff := func(recheckID uuid.UUID, due time.Time, config string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO matching_local_recheck_handoff
			(recheck_id,id,due_at,provider_source_id,provider_id,endpoint,configuration_identity,threshold,local_digest,failure)
			VALUES (?,?,?,?,?,'endpoint',?,'0.5','digest','incomplete')`,
			recheckID, id, due, uuid.New(), uuid.New(), config); err != nil {
			t.Fatal(err)
		}
		return id
	}

	fetching := addRecheck(firstDue)
	addDelivery(MatchingLocalRecheckFetchArgs{RecheckID: fetching, Due: firstDue})
	// More than one full page of active current-format deliveries precede the
	// actionable rows. They must be filtered before LIMIT.
	for i := 1; i <= 18; i++ {
		due := firstDue.Add(time.Duration(i) * time.Second)
		id := addRecheck(due)
		if i%2 == 0 {
			addDelivery(MatchingLocalRecheckFetchArgs{RecheckID: id, Due: due})
		} else {
			handoffID := addHandoff(id, due, configuration)
			addDelivery(MatchingLocalRecheckSettlementArgs{RecheckID: id, Due: due, HandoffID: handoffID})
		}
	}
	staleDue := firstDue.Add(20 * time.Second)
	stale := addRecheck(staleDue)
	addDelivery(MatchingLocalRecheckFetchArgs{RecheckID: stale, Due: staleDue.Add(-time.Second)})
	unownedDue := staleDue.Add(time.Second)
	unowned := addRecheck(unownedDue)
	addHandoff(unowned, unownedDue, configuration)
	addDelivery(MatchingLocalRecheckSettlementArgs{RecheckID: unowned, Due: unownedDue, HandoffID: uuid.New()})
	obsoleteDue := staleDue.Add(2 * time.Second)
	obsolete := addRecheck(obsoleteDue)
	obsoleteHandoff := addHandoff(obsolete, obsoleteDue, uuid.NewString())
	addDelivery(MatchingLocalRecheckSettlementArgs{RecheckID: obsolete, Due: obsoleteDue, HandoffID: obsoleteHandoff})
	missing := addRecheck(staleDue.Add(3 * time.Second))

	checkCatchUp := func(added int, want ...uuid.UUID) {
		t.Helper()
		count, err := repository.CatchUpMatchingLocalRecheckDueJobs(ctx, 16)
		if err != nil || count != added {
			t.Fatalf("catch up dispatchable rechecks = %d, %v; want %d", count, err, added)
		}
		var ids []uuid.UUID
		err = db.NewRaw(`SELECT (args->>'recheck_id')::uuid FROM river_job WHERE kind=? ORDER BY id`, MatchingLocalRecheckDueJobKind).Scan(ctx, &ids)
		if err != nil || !slices.Equal(ids, want) {
			t.Fatalf("enqueued rechecks = %v, %v; want %v", ids, err, want)
		}
	}
	checkCatchUp(4, stale, unowned, obsolete, missing)
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now()
		WHERE args->>'recheck_id'=?`, fetching.String()); err != nil {
		t.Fatal(err)
	}
	checkCatchUp(1, stale, unowned, obsolete, missing, fetching)

	target := MatchingLocalRecheckTarget{ID: stale, Next: staleDue, ProviderConfigurationIdentity: uuid.NewString()}
	postponedUntil := firstDue.Add(2 * time.Hour)
	checkPostpone := func(want time.Time) {
		t.Helper()
		if err := repository.PostponeMatchingLocalRecheck(ctx, target, postponedUntil); err != nil {
			t.Fatal(err)
		}
		var due time.Time
		err := db.NewRaw(`SELECT next_recheck_at FROM matching_local_recheck WHERE id=?`, stale).Scan(ctx, &due)
		if err != nil || !due.Equal(want) {
			t.Fatalf("recheck due after postponement = %s, %v; want %s", due, err, want)
		}
	}
	checkPostpone(staleDue)
	target.ProviderConfigurationIdentity = configuration
	checkPostpone(postponedUntil)
}
