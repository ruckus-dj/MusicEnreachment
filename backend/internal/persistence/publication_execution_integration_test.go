//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type publicationExecutionFixture struct {
	db             *bun.DB
	guard          PublicationDeliveryGuard
	namespaceScope string
}

func newPublicationExecutionFixture(t *testing.T) publicationExecutionFixture {
	t.Helper()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	initializeRiver(t, ctx, db)
	return newPublicationExecutionFixtureWithDatabase(t, db, "")
}

// newPublicationExecutionFixtureWithDatabase reuses a migrated database and
// initialized River schema. A non-empty scope prefixes the fixture's namespace.
func newPublicationExecutionFixtureWithDatabase(t *testing.T, db *bun.DB, scope string) publicationExecutionFixture {
	t.Helper()
	ctx := context.Background()
	positionID, operationID, candidateID := uuid.New(), uuid.New(), uuid.New()
	inputs := publicationInputsFixture(t, "audio")
	scopePublicationInputs(&inputs, scope)
	frozenInputs, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	releaseID, trackID := uuid.New(), uuid.New()
	var jobID int64
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'publication execution')`, releaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'publication execution')`, trackID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`, positionID, releaseID, trackID); err != nil {
		t.Fatal(err)
	}
	artistID := uuid.New()
	if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Publication execution artist')`, artistID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'Publication execution artist')`, releaseID, artistID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO river_job(kind,args,queue,state,attempt) VALUES ('publish_track_v1',jsonb_build_object('operation_id',?::text),'publication','running',1) RETURNING id`, operationID.String()).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	snapshot := `{"version":1,"position_id":"` + positionID.String() + `","output_epoch":"` + epoch.String() + `","intent_kind":"audio"}`
	if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id) VALUES (?,'publish_track_v1','queued','queued',?::jsonb,1,?)`, operationID, snapshot, jobID); err != nil {
		t.Fatal(err)
	}
	// Audio fixtures carry the preflight settled-absence receipt so executor
	// tests exercise the admitted track phase rather than an asset job.
	if _, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
		(operation_id,position_id,epoch,expected_generation,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest,prepared_lyrics)
		VALUES (?,?,?,NULL,?,'audio','queued',?::jsonb,'{}','{"source":"none","lyrics":"","sha256":"","warning_code":""}'::jsonb)`, operationID, positionID, epoch, candidateID, string(frozenInputs)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return publicationExecutionFixture{db: db, namespaceScope: scope, guard: PublicationDeliveryGuard{
		OperationID: operationID, ApplicationAttempt: 1, RiverJobID: jobID, RiverAttempt: 1,
		ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: uuid.NewString(), Epoch: epoch,
		CandidateGeneration: candidateID, ExpectedPositionID: positionID,
	}}
}

func TestPublicationDeliveryLifecyclePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	for _, scenario := range []struct {
		name string
		run  func(*testing.T, *bun.DB)
	}{
		{"claim and replay", runPublicationDeliveryClaimAcquiresAndPersistsTransition},
		{"claim shares namespace epoch", runPublicationDeliveryClaimSharesNamespaceEpoch},
		{"stale fences and replacement", runPublicationDeliveryClaimBlocksStaleFencesButReplacesSameAttemptIdentity},
		{"running River identity", runPublicationDeliveryReclaimsEqualRiverAttemptWithRunningJob},
		{"retry preparation", runPublicationDeliveryRetryReplacesExecutingClaimAndRestartsPreparation},
		{"concurrent claims", runPublicationDeliveryConcurrentEqualAttemptClaimsSerializeToOneLiveGuard},
	} {
		t.Run(scenario.name, func(t *testing.T) { scenario.run(t, db) })
	}
}

func runPublicationDeliveryClaimSharesNamespaceEpoch(t *testing.T, db *bun.DB) {
	f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`); err != nil {
		t.Fatal(err)
	}

	repository := NewSetupManagerRepository(f.db)
	if outcome, err := repository.ClaimPublicationDelivery(ctx, f.guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim with a shared epoch holder = %q, %v", outcome, err)
	}
	if live, err := repository.CheckPublicationDelivery(ctx, f.guard); err != nil || !live {
		t.Fatalf("check with a shared epoch holder = %t, %v", live, err)
	}
}

func runPublicationDeliveryClaimAcquiresAndPersistsTransition(t *testing.T, db *bun.DB) {
	f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
	repo := NewSetupManagerRepository(f.db)
	outcome, err := repo.ClaimPublicationDelivery(context.Background(), f.guard)
	if err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim outcome = %q, %v", outcome, err)
	}
	var operationState, phase, claimState string
	if err := f.db.NewRaw(`SELECT state FROM operation WHERE id=?`, f.guard.OperationID).Scan(context.Background(), &operationState); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT phase FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).Scan(context.Background(), &phase); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT state FROM publication_execution_claim WHERE operation_id=?`, f.guard.OperationID).Scan(context.Background(), &claimState); err != nil {
		t.Fatal(err)
	}
	if operationState != "running" || phase != "preparing" || claimState != "executing" {
		t.Fatalf("transition = operation:%s attempt:%s claim:%s", operationState, phase, claimState)
	}
	attempt, err := repo.ReadPublicationAttempt(context.Background(), f.guard.OperationID)
	if err != nil || attempt == nil || len(attempt.FrozenInputs) == 0 || string(attempt.FrozenInputs) == "{}" {
		t.Fatalf("read persisted attempt = %+v, %v", attempt, err)
	}
	if got, err := repo.ClaimPublicationDelivery(context.Background(), f.guard); err != nil || got != PublicationDeliveryAlreadyOwned {
		t.Fatalf("repeat claim = %q, %v", got, err)
	}
}

func runPublicationDeliveryClaimBlocksStaleFencesButReplacesSameAttemptIdentity(t *testing.T, db *bun.DB) {
	f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
	ctx := context.Background()
	repo := NewSetupManagerRepository(f.db)
	if got, err := repo.ClaimPublicationDelivery(ctx, f.guard); err != nil || got != PublicationDeliveryAcquired {
		t.Fatalf("initial claim = %q, %v", got, err)
	}
	stale := []struct {
		name   string
		change func(*PublicationDeliveryGuard)
	}{
		{"job attempt", func(g *PublicationDeliveryGuard) { g.RiverAttempt++ }},
		{"application attempt", func(g *PublicationDeliveryGuard) { g.ApplicationAttempt++ }},
		{"epoch", func(g *PublicationDeliveryGuard) { g.Epoch = uuid.New() }},
		{"candidate", func(g *PublicationDeliveryGuard) { g.CandidateGeneration = uuid.New() }},
		{"position", func(g *PublicationDeliveryGuard) { g.ExpectedPositionID = uuid.New() }},
	}
	for _, variant := range stale {
		t.Run(variant.name, func(t *testing.T) {
			guard := f.guard
			variant.change(&guard)
			outcome, err := repo.ClaimPublicationDelivery(ctx, guard)
			if err != nil || outcome != PublicationDeliveryBlocked {
				t.Fatalf("stale claim = %q, %v", outcome, err)
			}
		})
	}
	// A fresh identity from the same boot replaces an executing claim without
	// treating the prior delivery as interrupted.
	fresh := f.guard
	fresh.ClaimUUID, fresh.DeliveryToken = uuid.New(), uuid.NewString()
	if outcome, err := repo.ClaimPublicationDelivery(ctx, fresh); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("same-attempt replacement = %q, %v", outcome, err)
	}
	var claim PublicationExecutionClaim
	if err := f.db.NewSelect().Model(&claim).Where("operation_id=?", f.guard.OperationID).Scan(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	if claim.ClaimUUID != fresh.ClaimUUID || claim.BootUUID != fresh.BootUUID || claim.DeliveryToken != fresh.DeliveryToken || claim.State != "executing" {
		t.Fatalf("replacement claim = %+v", claim)
	}
	if ok, err := repo.CheckPublicationDelivery(ctx, f.guard); err != nil || ok {
		t.Fatalf("stale guard delivery check = %t, %v", ok, err)
	}
	if ok, err := repo.CheckPublicationDelivery(ctx, fresh); err != nil || !ok {
		t.Fatalf("replacement guard delivery check = %t, %v", ok, err)
	}
}

func runPublicationDeliveryReclaimsEqualRiverAttemptWithRunningJob(t *testing.T, db *bun.DB) {
	f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
	ctx := context.Background()
	repo := NewSetupManagerRepository(f.db)
	if outcome, err := repo.ClaimPublicationDelivery(ctx, f.guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("initial claim = %q, %v", outcome, err)
	}
	redelivery := f.guard
	redelivery.ClaimUUID, redelivery.BootUUID, redelivery.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
	// The equal attempt is only valid while the River row itself is running.
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='available' WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if outcome, err := repo.ClaimPublicationDelivery(ctx, redelivery); err != nil || outcome != PublicationDeliveryBlocked {
		t.Fatalf("claim with returned River job = %q, %v", outcome, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='running' WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if outcome, err := repo.ClaimPublicationDelivery(ctx, redelivery); err != nil || outcome != PublicationDeliveryInterrupted {
		t.Fatalf("same-attempt reclaim = %q, %v", outcome, err)
	}
	var claim PublicationExecutionClaim
	if err := f.db.NewSelect().Model(&claim).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if claim.ClaimUUID != redelivery.ClaimUUID || claim.BootUUID != redelivery.BootUUID || claim.DeliveryToken != redelivery.DeliveryToken ||
		claim.RiverAttempt != redelivery.RiverAttempt || claim.State != "executing" {
		t.Fatalf("reclaimed claim = %+v", claim)
	}
	var operationState, stage, phase string
	if err := f.db.NewRaw(`SELECT state, stage FROM operation WHERE id=?`, f.guard.OperationID).Scan(ctx, &operationState, &stage); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT phase FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).Scan(ctx, &phase); err != nil {
		t.Fatal(err)
	}
	if operationState != "running" || stage != "preparing" || phase != "preparing" {
		t.Fatalf("reclaimed state = operation:%s/%s attempt:%s", operationState, stage, phase)
	}
	// The prior delivery identity no longer authorizes live mutations.
	if ok, err := repo.CheckPublicationDelivery(ctx, f.guard); err != nil || ok {
		t.Fatalf("superseded delivery check = %t, %v", ok, err)
	}
	if ok, err := repo.CheckPublicationDelivery(ctx, redelivery); err != nil || !ok {
		t.Fatalf("reclaimed delivery check = %t, %v", ok, err)
	}
}

func runPublicationDeliveryRetryReplacesExecutingClaimAndRestartsPreparation(t *testing.T, db *bun.DB) {
	f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
	ctx := context.Background()
	repo := NewSetupManagerRepository(f.db)
	if outcome, err := repo.ClaimPublicationDelivery(ctx, f.guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("initial claim = %q, %v", outcome, err)
	}
	var previousClaimState string
	if err := f.db.NewRaw(`SELECT state FROM publication_execution_claim WHERE operation_id=?`, f.guard.OperationID).Scan(ctx, &previousClaimState); err != nil {
		t.Fatal(err)
	}
	if previousClaimState != "executing" {
		t.Fatalf("prior claim state = %q, want executing", previousClaimState)
	}
	var frozenInputs, manifest string
	if err := f.db.NewRaw(`SELECT frozen_inputs, namespace_manifest FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).
		Scan(ctx, &frozenInputs, &manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE operation SET stage='validated' WHERE id=?`, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET phase='validated' WHERE operation_id=?`, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET attempt=2, state='running' WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	retry := f.guard
	retry.RiverAttempt = 2
	retry.ClaimUUID, retry.BootUUID, retry.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
	fabricated := retry
	fabricated.RiverAttempt = 3
	fabricated.ClaimUUID, fabricated.BootUUID, fabricated.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
	if outcome, err := repo.ClaimPublicationDelivery(ctx, fabricated); err != nil || outcome != PublicationDeliveryBlocked {
		t.Fatalf("fabricated future River attempt = %q, %v", outcome, err)
	}
	if outcome, err := repo.ClaimPublicationDelivery(ctx, retry); err != nil || outcome != PublicationDeliveryInterrupted {
		t.Fatalf("retry claim = %q, %v", outcome, err)
	}
	if outcome, err := repo.ClaimPublicationDelivery(ctx, f.guard); err != nil || outcome != PublicationDeliveryBlocked {
		t.Fatalf("old River delivery after replacement = %q, %v", outcome, err)
	}
	var operationState, stage, phase, claimState string
	var riverAttempt int
	if err := f.db.NewRaw(`SELECT state, stage FROM operation WHERE id=?`, retry.OperationID).Scan(ctx, &operationState, &stage); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT phase FROM track_publication_attempt WHERE operation_id=?`, retry.OperationID).Scan(ctx, &phase); err != nil {
		t.Fatal(err)
	}
	var claim PublicationExecutionClaim
	if err := f.db.NewSelect().Model(&claim).Where("operation_id=?", retry.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT attempt FROM river_job WHERE id=?`, retry.RiverJobID).Scan(ctx, &riverAttempt); err != nil {
		t.Fatal(err)
	}
	claimState = claim.State
	if operationState != "running" || stage != "preparing" || phase != "preparing" || claimState != "executing" ||
		claim.RiverAttempt != retry.RiverAttempt || claim.ClaimUUID != retry.ClaimUUID || riverAttempt != retry.RiverAttempt {
		t.Fatalf("retry state = operation:%s/%s attempt:%s claim:%+v river-attempt:%d", operationState, stage, phase, claim, riverAttempt)
	}
	var afterInputs, afterManifest string
	if err := f.db.NewRaw(`SELECT frozen_inputs, namespace_manifest FROM track_publication_attempt WHERE operation_id=?`, retry.OperationID).
		Scan(ctx, &afterInputs, &afterManifest); err != nil {
		t.Fatal(err)
	}
	if afterInputs != frozenInputs || afterManifest != manifest {
		t.Fatal("retry changed frozen inputs or namespace manifest")
	}
	if err := repo.MarkPublicationDeliveryReturned(ctx, retry); err != nil {
		t.Fatalf("mark retry delivery returned: %v", err)
	}
	quiescentRedelivery := retry
	quiescentRedelivery.ClaimUUID, quiescentRedelivery.DeliveryToken = uuid.New(), uuid.NewString()
	if outcome, err := repo.ClaimPublicationDelivery(ctx, quiescentRedelivery); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("quiescent same-boot redelivery = %q, %v", outcome, err)
	}
}

func runPublicationDeliveryConcurrentEqualAttemptClaimsSerializeToOneLiveGuard(t *testing.T, db *bun.DB) {
	f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
	ctx := context.Background()
	repo := NewSetupManagerRepository(f.db)
	guards := []PublicationDeliveryGuard{f.guard, f.guard}
	guards[1].ClaimUUID, guards[1].BootUUID, guards[1].DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
	results := make([]PublicationDeliveryClaimOutcome, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range guards {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = repo.ClaimPublicationDelivery(ctx, guards[i])
		}(i)
	}
	close(start)
	wg.Wait()
	// The first claim acquires; the competing identity replaces its executing
	// claim and reports interruption because it belongs to another boot.
	var claims []PublicationExecutionClaim
	if err := f.db.NewSelect().Model(&claims).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if len(claims) != 1 {
		t.Fatalf("claims = %d, want exactly one row", len(claims))
	}
	live := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("concurrent claim %d: %v", i, errs[i])
		}
		if results[i] != PublicationDeliveryAcquired && results[i] != PublicationDeliveryInterrupted {
			t.Fatalf("concurrent claim %d outcome = %q, want acquired or interrupted", i, results[i])
		}
		mutable, err := repo.CheckPublicationDelivery(ctx, guards[i])
		if err != nil {
			t.Fatalf("delivery check for claim %d: %v", i, err)
		}
		if mutable {
			live++
			if claims[0].ClaimUUID != guards[i].ClaimUUID || claims[0].BootUUID != guards[i].BootUUID || claims[0].DeliveryToken != guards[i].DeliveryToken {
				t.Fatalf("mutable guard %d does not match the durable claim %+v", i, claims[0])
			}
		}
	}
	if live != 1 {
		t.Fatalf("live guards = %d, want exactly one of %+v", live, results)
	}
	acquired, interrupted := 0, 0
	for _, outcome := range results {
		if outcome == PublicationDeliveryAcquired {
			acquired++
		} else if outcome == PublicationDeliveryInterrupted {
			interrupted++
		}
	}
	if acquired != 1 || interrupted != 1 {
		t.Fatalf("concurrent outcomes = %+v, want one acquired and one interrupted", results)
	}
}
