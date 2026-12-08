//go:build integration

package persistence

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestListDueMatchingLocalRechecksSkipsActiveHandoffsPostgreSQL(t *testing.T) {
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
	addDelivery := func(kind string, recheckID uuid.UUID, due time.Time, identity string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO river_job (kind,args)
			VALUES (?,jsonb_build_object('recheck_id',?::text,'due',?::text,'configuration_identity',?::text))`,
			kind, recheckID.String(), due.Format(time.RFC3339Nano), identity); err != nil {
			t.Fatal(err)
		}
	}

	fetching := addRecheck(firstDue)
	addDelivery(MatchingLocalRecheckFetchJobKind, fetching, firstDue, configuration)
	settlementDue := firstDue.Add(time.Second)
	settling := addRecheck(settlementDue)
	addDelivery(MatchingLocalRecheckSettlementJobKind, settling, settlementDue, configuration)
	staleDue := firstDue.Add(2 * time.Second)
	stale := addRecheck(staleDue)
	addDelivery(MatchingLocalRecheckFetchJobKind, stale, staleDue, uuid.NewString())

	requireFirst := func(want uuid.UUID) {
		t.Helper()
		ids, err := repository.ListDueMatchingLocalRechecks(ctx, 1)
		if err != nil || len(ids) != 1 || ids[0] != want {
			t.Fatalf("first dispatchable recheck = %v, %v; want %s", ids, err, want)
		}
	}
	requireFirst(stale)
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now()
		WHERE args->>'recheck_id'=?`, fetching.String()); err != nil {
		t.Fatal(err)
	}
	requireFirst(fetching)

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
