//go:build integration

package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestRecoverTerminalPublicationJobPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicationExecutionFixture(t)
	db := testpostgres.CheckOptimisticSQL(t, f.db)
	repo := NewSetupManagerRepository(db)
	assertState := func(want string) {
		t.Helper()
		op, err := repo.GetOperation(ctx, f.guard.OperationID)
		if err != nil || op.State != want {
			t.Fatalf("operation = %+v, %v; want state %s", op, err, want)
		}
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertState("queued")
	var replacement int64
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt)
		VALUES (?,?,jsonb_build_object('operation_id',?::text),'running',1) RETURNING id`,
		(publication.AssetsArgs{}).Kind(), publication.AssetsQueue, f.guard.OperationID.String()).Scan(ctx, &replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE operation SET river_job_id=? WHERE id=?`, replacement, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertState("queued")
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, replacement); err != nil {
		t.Fatal(err)
	}
	// A later execution can also finish discarded. The state and job ID
	// alone cannot justify settling it from the first observation.
	barrier := &publicationInstallWriteBarrier{match: "UPDATE operation SET state='failed'", before: func() {
		writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if _, err := f.db.ExecContext(writeCtx, `UPDATE river_job SET attempted_at=clock_timestamp() WHERE id=?`, replacement); err != nil {
			t.Fatal(err)
		}
	}}
	if err := NewSetupManagerRepository(db.WithQueryHook(barrier)).RecoverTerminalPublicationJob(ctx, replacement); err != nil || !barrier.hit {
		t.Fatalf("terminal settlement race: hit=%v err=%v", barrier.hit, err)
	}
	assertState("queued")
	if err := repo.RecoverTerminalPublicationJob(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	assertState("failed")
	if err := repo.RecoverTerminalPublicationJob(ctx, replacement); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverTerminalPublicationIgnoresMismatchedRiverDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, scenario := range []struct {
		name   string
		change func(*testing.T, publicationExecutionFixture)
	}{
		{name: "kind on wrong route", change: func(t *testing.T, f publicationExecutionFixture) {
			execTerminalPublicationFixture(t, f, `UPDATE river_job SET kind=? WHERE id=?`,
				(publication.AssetsArgs{}).Kind(), f.guard.RiverJobID)
		}},
		{name: "queue on wrong route", change: func(t *testing.T, f publicationExecutionFixture) {
			execTerminalPublicationFixture(t, f, `UPDATE river_job SET queue=? WHERE id=?`, publication.AssetsQueue, f.guard.RiverJobID)
		}},
		{name: "wrong operation argument", change: func(t *testing.T, f publicationExecutionFixture) {
			execTerminalPublicationFixture(t, f, `UPDATE river_job SET args=jsonb_build_object('operation_id',?::text) WHERE id=?`,
				uuid.NewString(), f.guard.RiverJobID)
		}},
		{name: "extra argument", change: func(t *testing.T, f publicationExecutionFixture) {
			execTerminalPublicationFixture(t, f, `UPDATE river_job SET args=args || '{"unexpected":true}'::jsonb WHERE id=?`, f.guard.RiverJobID)
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
			repo := NewSetupManagerRepository(f.db)
			parent := uuid.New()
			execTerminalPublicationFixture(t, f, `INSERT INTO publication_reconciliation_request
				(output_epoch,position_id,requested_generation) VALUES (?,?,1)`, f.guard.Epoch, f.guard.ExpectedPositionID)
			execTerminalPublicationFixture(t, f, `INSERT INTO scan_pipeline_publication_request
				(parent_operation_id,output_epoch,position_id,generation) VALUES (?,?,?,1)`, parent, f.guard.Epoch, f.guard.ExpectedPositionID)
			setPublicationJobTerminal(t, f, "discarded")
			candidates, err := repo.ListTerminalPublicationCandidates(ctx, 10)
			if err != nil || len(candidates) != 1 {
				t.Fatalf("capture matching candidate: %+v, %v", candidates, err)
			}
			scenario.change(t, f)
			if changed, err := repo.FailTerminalPublication(ctx, candidates[0]); changed || err != nil {
				t.Fatalf("settled owner of a mismatched job: %t, %v", changed, err)
			}
			if candidates, err := repo.ListTerminalPublicationCandidates(ctx, 10); err != nil || len(candidates) != 0 {
				t.Fatalf("listed mismatched job: %+v, %v", candidates, err)
			}
			if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
				t.Fatal(err)
			}
			if err := repo.RecoverTerminalPublications(ctx); err != nil {
				t.Fatal(err)
			}
			assertTerminalPublicationOwner(t, repo, f, "queued", "queued", f.guard.RiverJobID)
			var untouched bool
			if err := f.db.NewRaw(`SELECT settled_at IS NULL AND NOT manual FROM scan_pipeline_publication_request
				WHERE parent_operation_id=? AND output_epoch=? AND position_id=? AND generation=1`,
				parent, f.guard.Epoch, f.guard.ExpectedPositionID).Scan(ctx, &untouched); err != nil || !untouched {
				t.Fatalf("scan request remained pending = %t, %v", untouched, err)
			}
		})
	}
}

func TestRecoverTerminalPublicationsCatchupPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first := newPublicationExecutionFixture(t)
	repo := NewSetupManagerRepository(first.db)
	// Cross the 100-row page boundary with distinct positions, attempts and
	// deliveries. Recovery does not need a different catalog or audio probe
	// for each position.
	var ids []uuid.UUID
	if err := first.db.NewRaw(`WITH positions AS (
		INSERT INTO release_track(release_id,track_id,position)
		SELECT release_id,track_id,n FROM release_track CROSS JOIN generate_series(1,101) n
		WHERE id=? RETURNING id
	), owners AS (
		SELECT id AS position_id,gen_random_uuid() AS operation_id FROM positions
	), jobs AS (
		INSERT INTO river_job(kind,args,queue,state,attempt,finalized_at)
		SELECT 'publish_track_v1',jsonb_build_object('operation_id',operation_id),
			'publication','cancelled',1,now() FROM owners RETURNING id,args
	), operations AS (
		INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id)
		SELECT operation_id,'publish_track_v1','queued','queued',
			jsonb_set(input_snapshot,'{position_id}',to_jsonb(position_id)),1,j.id
		FROM owners JOIN jobs j ON j.args->>'operation_id'=operation_id::text
		CROSS JOIN operation o WHERE o.id=? RETURNING id
	)
	INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,
		intent_kind,phase,frozen_inputs,namespace_manifest,prepared_lyrics)
	SELECT o.id,p.position_id,a.epoch,gen_random_uuid(),a.intent_kind,a.phase,
		a.frozen_inputs,a.namespace_manifest,a.prepared_lyrics
	FROM operations o JOIN owners p ON p.operation_id=o.id
	CROSS JOIN track_publication_attempt a WHERE a.operation_id=? RETURNING operation_id`,
		first.guard.ExpectedPositionID, first.guard.OperationID, first.guard.OperationID).Scan(ctx, &ids); err != nil || len(ids) != 101 {
		t.Fatalf("seed catchup page: %d attempts, %v", len(ids), err)
	}
	setPublicationJobTerminal(t, first, "cancelled")
	ids = append(ids, first.guard.OperationID)
	if err := repo.RecoverTerminalPublications(ctx); err != nil {
		t.Fatal(err)
	}
	var failed int
	if err := first.db.NewRaw(`SELECT count(*) FROM operation WHERE id IN (?) AND state='failed'`,
		bun.In(ids)).Scan(ctx, &failed); err != nil || failed != len(ids) {
		t.Fatalf("catchup failed %d of %d operations: %v", failed, len(ids), err)
	}
}

type failAfterRestoringPublicationJob struct {
	RiverInserter
	err error
}

func (inserter failAfterRestoringPublicationJob) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	job, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	return job, errors.Join(err, inserter.err)
}

func TestRecoverTerminalPublicationsIsolatesRestoreFailurePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	first := newPublicationExecutionFixture(t)
	owners := []publicationExecutionFixture{
		first,
		newPublicationExecutionFixtureWithDatabase(t, first.db, "terminal-second"),
		newPublicationExecutionFixtureWithDatabase(t, first.db, "terminal-third"),
	}
	slices.SortFunc(owners, func(left, right publicationExecutionFixture) int {
		return bytes.Compare(left.guard.OperationID[:], right.guard.OperationID[:])
	})
	missing, discarded, completed := owners[0], owners[1], owners[2]
	originalHold := prepareTerminalPublicationAssetOwner(t, missing)
	execTerminalPublicationFixture(t, missing, `DELETE FROM river_job WHERE id=?`, missing.guard.RiverJobID)
	setPublicationJobTerminal(t, discarded, "discarded")
	setPublicationJobTerminal(t, completed, "completed")

	repo := NewSetupManagerRepository(first.db)
	client := openPublicationRiver(t, first.db)
	transient := errors.New("injected insert failure")
	repo.SetRiverInserter(failAfterRestoringPublicationJob{RiverInserter: client, err: transient})
	if err := repo.RecoverTerminalPublications(ctx); !errors.Is(err, transient) {
		t.Fatalf("catchup = %v; want restore error", err)
	}
	for _, owner := range []publicationExecutionFixture{discarded, completed} {
		assertTerminalPublicationOwner(t, repo, owner, "failed", "failed", owner.guard.RiverJobID)
	}
	assertTerminalPublicationOwner(t, repo, missing, "queued", "queued", missing.guard.RiverJobID)
	var count int
	if err := first.db.NewRaw(`SELECT count(*) FROM river_job WHERE args->>'operation_id'=?`,
		missing.guard.OperationID.String()).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("restore failure committed %d jobs: %v", count, err)
	}

	repo.SetRiverInserter(client)
	if err := repo.RecoverTerminalPublications(ctx); err != nil {
		t.Fatal(err)
	}
	var hold PublicationSourceHold
	if err := first.db.NewSelect().Model(&hold).Where("operation_id=?", missing.guard.OperationID).Scan(ctx); err != nil ||
		hold.HoldUUID != originalHold.HoldUUID || hold.RiverJobID == missing.guard.RiverJobID || hold.ApplicationAttempt != missing.guard.ApplicationAttempt {
		t.Fatalf("restored hold = %+v, %v; want same hold bound to replacement", hold, err)
	}
	var kind string
	if err := first.db.NewRaw(`SELECT kind FROM river_job WHERE id=?`, hold.RiverJobID).Scan(ctx, &kind); err != nil ||
		kind != (publication.AssetsArgs{}).Kind() {
		t.Fatalf("restored job kind = %q, %v", kind, err)
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, missing.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertTerminalPublicationOwner(t, repo, missing, "queued", "queued", hold.RiverJobID)
}

func TestRecoverCompletedPublicationKeepsBusinessOutcomePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	completed := preparePublicationResultFixture(t)
	repo := NewSetupManagerRepository(completed.db)
	client := openPublicationRiver(t, completed.db)
	repo.SetRiverInserter(client)
	if ok, err := repo.CommitPublicationResult(ctx, completed.guard, publicationResultForFixture(completed)); err != nil || !ok {
		t.Fatalf("commit publication = %t, %v", ok, err)
	}

	handoff := newPublicationExecutionFixtureWithDatabase(t, completed.db, "terminal-handoff")
	prepareTerminalPublicationAssetOwner(t, handoff)
	capture, err := repo.ReadPublicationAssetPreparation(ctx, handoff.guard.OperationID, handoff.guard.RiverJobID, handoff.guard.RiverAttempt)
	if err != nil || capture == nil {
		t.Fatalf("read handoff owner = %+v, %v", capture, err)
	}
	if ok, err := repo.CommitPublicationAssetPreparation(ctx, client, capture.Guard, capture.Current,
		PublicationPreparedLyrics{Source: "none"}); err != nil || !ok {
		t.Fatalf("commit asset handoff = %t, %v", ok, err)
	}
	successor, err := repo.GetOperation(ctx, handoff.guard.OperationID)
	if err != nil || successor == nil || successor.RiverJobID == nil || *successor.RiverJobID == handoff.guard.RiverJobID {
		t.Fatalf("handoff did not register a successor: %+v, %v", successor, err)
	}

	unsettled := newPublicationExecutionFixtureWithDatabase(t, completed.db, "terminal-incomplete")
	pubSourceProtectionHoldWithFixture(t, unsettled)
	if outcome, err := repo.ClaimPublicationDelivery(ctx, unsettled.guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim incomplete publication = %s, %v", outcome, err)
	}
	for _, owner := range []publicationExecutionFixture{completed, handoff, unsettled} {
		setPublicationJobTerminal(t, owner, "completed")
		for i := 0; i < 2; i++ {
			if err := repo.RecoverTerminalPublicationJob(ctx, owner.guard.RiverJobID); err != nil {
				t.Fatal(err)
			}
		}
	}
	staleHandoff := TerminalPublicationCandidate{
		OperationID: handoff.guard.OperationID, ApplicationAttempt: handoff.guard.ApplicationAttempt,
		RiverJobID: handoff.guard.RiverJobID, RiverState: "completed",
	}
	if changed, err := repo.FailTerminalPublication(ctx, staleHandoff); err != nil || changed {
		t.Fatalf("completed stale handoff settled its successor: %t, %v", changed, err)
	}
	assertTerminalPublicationOwner(t, repo, completed, "succeeded", "succeeded", completed.guard.RiverJobID)
	assertTerminalPublicationOwner(t, repo, handoff, "queued", "queued", *successor.RiverJobID)
	assertTerminalPublicationOwner(t, repo, unsettled, "failed", "failed", unsettled.guard.RiverJobID)
	assertTerminalPublicationCustody(t, unsettled, "executing")
}

func TestRecoverTerminalPublicationRearmsEachNativePermitAtMostOncePostgreSQL(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name     string
		prepared bool
	}{
		{name: "ordinary"},
		{name: "prepared", prepared: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			f := newPublicationExecutionFixture(t)
			pubSourceProtectionHoldWithFixture(t, f)
			repo := NewSetupManagerRepository(f.db)
			repo.SetRiverInserter(openPublicationRiver(t, f.db))
			if outcome, err := repo.ClaimPublicationDelivery(ctx, f.guard); err != nil || outcome != PublicationDeliveryAcquired {
				t.Fatalf("claim = %s, %v", outcome, err)
			}
			release, _ := seedDestructiveConsumerPermit(t, f.db, f.guard, scenario.prepared, publicationInstallScope{
				Root:   t.TempDir(),
				Target: publicationInstallEndpoint{PositionID: f.guard.ExpectedPositionID, CanonicalKey: "track.flac", RelativePath: "track.flac"},
			})
			defer release()
			setPublicationJobTerminal(t, f, "completed")
			if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
				t.Fatal(err)
			}
			var state string
			var attempt int
			if err := f.db.NewRaw(`SELECT state,attempt FROM river_job WHERE id=?`, f.guard.RiverJobID).
				Scan(ctx, &state, &attempt); err != nil || state != "available" || attempt != f.guard.RiverAttempt {
				t.Fatalf("inspection not rearmed at same attempt: %s/%d, %v", state, attempt, err)
			}
			assertTerminalPublicationOwner(t, repo, f, "running", "preparing", f.guard.RiverJobID)
			// Cancellation before another worker claim leaves the original
			// River attempt counter unchanged.
			setPublicationJobTerminal(t, f, "cancelled")
			for i := 0; i < 2; i++ {
				if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
					t.Fatal(err)
				}
			}
			assertTerminalPublicationOwner(t, repo, f, "failed", "native_install_recovery_required", f.guard.RiverJobID)
			assertTerminalPublicationCustody(t, f, "executing")
			if err := f.db.NewRaw(`SELECT state FROM river_job WHERE id=?`, f.guard.RiverJobID).
				Scan(ctx, &state); err != nil || state != "cancelled" {
				t.Fatalf("consumed budget rearmed job: %s, %v", state, err)
			}
			var retained bool
			if err := f.db.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM publication_ordinary_install_permit WHERE operation_id=? AND automatic_recovery_rearmed
				UNION ALL SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=? AND automatic_recovery_rearmed
			)`, f.guard.OperationID, f.guard.OperationID).Scan(ctx, &retained); err != nil || !retained {
				t.Fatalf("permit with consumed budget = %t, %v", retained, err)
			}
		})
	}
}

func TestRecoverMissingRefusedPublicationDoesNotRearmPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newPublicationExecutionFixture(t)
	prepareTerminalPublicationAssetOwner(t, f)
	execTerminalPublicationFixture(t, f, `UPDATE river_job SET kind=?,queue=? WHERE id=?`,
		(publication.TrackArgs{}).Kind(), publication.Queue, f.guard.RiverJobID)
	execTerminalPublicationFixture(t, f, `UPDATE track_publication_attempt SET prepared_lyrics=?::jsonb WHERE operation_id=?`,
		string(mustPublicationJSON(PublicationPreparedLyrics{Source: "none"})), f.guard.OperationID)
	repo := NewSetupManagerRepository(f.db)
	repo.SetRiverInserter(openPublicationRiver(t, f.db))
	if outcome, err := repo.ClaimPublicationDelivery(ctx, f.guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim = %s, %v", outcome, err)
	}
	if err := repo.MarkPublicationDeliveryReturned(ctx, f.guard); err != nil {
		t.Fatal(err)
	}
	setPublicationJobTerminal(t, f, "cancelled")
	execTerminalPublicationFixture(t, f, `DELETE FROM river_job WHERE id=?`, f.guard.RiverJobID)
	if err := repo.RecoverTerminalPublications(ctx); err != nil {
		t.Fatal(err)
	}
	assertTerminalPublicationOwner(t, repo, f, "failed", "failed", f.guard.RiverJobID)
	assertTerminalPublicationCustody(t, f, "quiescent")
	var count int
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE args->>'operation_id'=?`, f.guard.OperationID.String()).
		Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("refusal created %d replacement jobs: %v", count, err)
	}
}

func prepareTerminalPublicationAssetOwner(t *testing.T, f publicationExecutionFixture) PublicationSourceHold {
	t.Helper()
	ctx := t.Context()
	pubSourceProtectionHoldWithFixture(t, f)
	var hold PublicationSourceHold
	if err := f.db.NewSelect().Model(&hold).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	var attempt TrackPublicationAttempt
	if err := f.db.NewSelect().Model(&attempt).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil || input.Audio == nil {
		t.Fatalf("decode fixture audio: %v", err)
	}
	input.Audio.RootID, input.Audio.LocationID, input.Audio.WorkID, input.Audio.MediaVariantID =
		hold.SourceRootID, hold.SourceLocationID, hold.WorkID, hold.MediaVariantID
	input.Audio.ConfiguredRootPath, input.Audio.InventoryRootPath, input.Audio.RelativePath =
		hold.ConfiguredPath, hold.InventoryPath, hold.RelativePath
	input.Audio.SizeBytes, input.Audio.MTime = hold.SizeBytes, hold.Mtime.UTC()
	execTerminalPublicationFixture(t, f, `UPDATE track_publication_attempt SET frozen_inputs=?::jsonb,prepared_lyrics=NULL WHERE operation_id=?`,
		string(mustPublicationJSON(input)), f.guard.OperationID)
	execTerminalPublicationFixture(t, f, `UPDATE river_job SET kind=?,queue=? WHERE id=?`,
		(publication.AssetsArgs{}).Kind(), publication.AssetsQueue, f.guard.RiverJobID)
	return hold
}

func assertTerminalPublicationOwner(t *testing.T, repo *SetupManagerRepository, owner publicationExecutionFixture, state, stage string, jobID int64) {
	t.Helper()
	op, err := repo.GetOperation(t.Context(), owner.guard.OperationID)
	if err != nil || op == nil || op.State != state || op.Stage != stage || op.Attempt != owner.guard.ApplicationAttempt ||
		op.RiverJobID == nil || *op.RiverJobID != jobID {
		t.Fatalf("operation = %+v, %v; want %s/%s with job %d", op, err, state, stage, jobID)
	}
}

func assertTerminalPublicationCustody(t *testing.T, owner publicationExecutionFixture, wantClaim string) {
	t.Helper()
	var claim string
	var held bool
	if err := owner.db.NewRaw(`SELECT claim.state, EXISTS (SELECT 1 FROM publication_source_hold h
		WHERE h.operation_id=claim.operation_id AND h.application_attempt=claim.application_attempt AND h.river_job_id=claim.river_job_id)
		FROM publication_execution_claim claim WHERE claim.operation_id=?`, owner.guard.OperationID).
		Scan(t.Context(), &claim, &held); err != nil || claim != wantClaim || !held {
		t.Fatalf("publication custody = %s, source held %t, %v; want %s and held", claim, held, err, wantClaim)
	}
}

func setPublicationJobTerminal(t *testing.T, f publicationExecutionFixture, state string) {
	t.Helper()
	execTerminalPublicationFixture(t, f, `UPDATE river_job SET state=?,finalized_at=now() WHERE id=?`, state, f.guard.RiverJobID)
}

func execTerminalPublicationFixture(t *testing.T, f publicationExecutionFixture, query string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverTerminalPublicationSnapshotsExactRiverDiagnosticPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name        string
		staleOutput bool
	}{
		{name: "exact diagnostic"},
		{name: "same attempt older execution", staleOutput: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newPublicationExecutionFixture(t)
			ctx := t.Context()
			stamp := deliverydiagnostic.ExecutionStamp{JobID: f.guard.RiverJobID, Attempt: 2, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond)}
			output := deliverydiagnostic.DeliveryOutput{
				Facts: deliverydiagnostic.Facts{Reason: "http_status", HTTPStatus: 503, Stage: deliverydiagnostic.StageReadingState},
			}.SafeFor(stamp)
			if scenario.staleOutput {
				output.AttemptedAt = output.AttemptedAt.Add(-time.Minute)
			}
			raw, err := json.Marshal(output)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now(),
				attempt=?,attempted_at=?,metadata=jsonb_build_object('output',
					?::jsonb || '{"delivery_os_code":{"unexpected":"value"}}'::jsonb) WHERE id=?`,
				stamp.Attempt, stamp.AttemptedAt, string(raw), stamp.JobID); err != nil {
				t.Fatal(err)
			}
			repo := NewSetupManagerRepository(f.db)
			if changed, err := repo.FailTerminalPublication(ctx, TerminalPublicationCandidate{
				OperationID: f.guard.OperationID, ApplicationAttempt: f.guard.ApplicationAttempt,
				RiverJobID: stamp.JobID, RiverState: "cancelled",
			}); err != nil || changed {
				t.Fatalf("stale cancelled candidate changed the discarded delivery: %t, %v", changed, err)
			}
			if err := repo.RecoverTerminalPublicationJob(ctx, stamp.JobID); err != nil {
				t.Fatal(err)
			}
			if op, err := repo.GetOperation(ctx, f.guard.OperationID); err != nil || op.State != "failed" {
				t.Fatalf("operation = %+v, %v; want failed", op, err)
			}
			if scenario.staleOutput {
				var count int
				if err := f.db.NewRaw(`SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=?`,
					f.guard.OperationID).Scan(ctx, &count); err != nil || count != 0 {
					t.Fatalf("stale output produced %d diagnostics, %v", count, err)
				}
				return
			}
			var saved bool
			if err := f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM operation_delivery_diagnostic
				WHERE operation_id=? AND operation_attempt=? AND river_job_id=? AND river_attempt=? AND river_attempted_at=?
					AND business_failed AND terminal_failure AND facts->>'delivery_reason'='http_status'
					AND facts->>'delivery_stage'='reading_state' AND NOT jsonb_exists(facts,'delivery_os_code'))`,
				f.guard.OperationID, f.guard.ApplicationAttempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &saved); err != nil || !saved {
				t.Fatalf("terminal diagnostic saved = %t, %v", saved, err)
			}
			if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, stamp.JobID); err != nil {
				t.Fatal(err)
			}
			rows, _, _, err := repo.ListCurrentOperationsWithIssueCount(ctx, CurrentOperationsFilter{Status: "all"})
			if err != nil || len(rows) != 1 {
				t.Fatalf("current operations = %d rows, %v", len(rows), err)
			}
			row := rows[0]
			if row.DisplayState != "failed" || row.DeliveryReason == nil || *row.DeliveryReason != "http_status" ||
				row.DeliveryHTTPStatus == nil || *row.DeliveryHTTPStatus != 503 {
				t.Fatalf("terminal diagnostic not projected after River pruning: %+v", row)
			}
		})
	}
}
