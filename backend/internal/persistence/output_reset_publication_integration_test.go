//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestOutputResetClearsOnlyPublicationNamespaceStatePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	initializeRiver(t, ctx, db)
	oldRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	newRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeMatchingRecheckOutput(t, oldRoot, "track.flac", "preserve on reset")
	settings := NewSettingsRepository(db)
	if err := settings.Set(ctx, "output_directory", oldRoot); err != nil {
		t.Fatal(err)
	}
	repository := NewSetupManagerRepository(db)

	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	releaseID, trackID, position, generation, claimID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?, 'release')`, releaseID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?, 'track')`, trackID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,position,track_id) VALUES (?,?,0,?) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, position, releaseID, trackID); err != nil {
			return err
		}
		return seedRecordingCreditBaselineTx(ctx, tx, position, trackID, "track", "Output reset artist")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?, ?, ?, 'track.flac', '{}', '{}', '{}', '{}', 1, now())`, position, epoch, generation); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO position_source_authority(position_id,mode,revision,publication_epoch,publication_generation,source_location_id,media_variant_id) VALUES (?,'manual',?,?,?,?,?)`, position, uuid.New(), epoch, generation, uuid.New(), domain.MediaVariantID{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id) VALUES (?, ?, decode(repeat('ab',32),'hex'), 'track.flac', 'track.flac', 'file', ?)`, claimID, epoch, position); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?, ?, ?)`, claimID, position, generation); err != nil {
		t.Fatal(err)
	}
	obsoleteClaim, obsoleteGeneration := uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
		VALUES (?,?,decode(repeat('cd',32),'hex'),'obsolete.flac','obsolete.flac','file',?)`, obsoleteClaim, epoch, position).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewInsert().Model(&PublicationNamespaceReservation{NamespaceClaimID: obsoleteClaim, PositionID: position, Generation: obsoleteGeneration}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var cleanupOperation *Operation
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		cleanupOperation, err = repository.AdmitObsoletePublicationOutputCleanupTx(ctx, tx, ObsoletePublicationOutputCleanupAdmission{
			Epoch: epoch, PositionID: position, Generation: obsoleteGeneration, RelativePath: "obsolete.flac", NativePath: filepath.Join(oldRoot, "obsolete.flac"), NamespaceClaimID: obsoleteClaim,
			FileSize: 10, ModifiedAt: time.Now().UTC(),
		}, obsoleteCleanupTestInserter{}, func(id uuid.UUID) river.JobArgs { return ObsoletePublicationOutputCleanupJobArgs{OperationID: id} }, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	oldCleanup, err := repository.GetOperation(ctx, cleanupOperation.ID)
	if err != nil || oldCleanup.RiverJobID == nil {
		t.Fatalf("read obsolete cleanup operation: %+v, %v", oldCleanup, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *oldCleanup.RiverJobID); err != nil {
		t.Fatal(err)
	}
	client := newSourceRepublishRiverClient(t, ctx, db)
	repository.SetRiverInserter(client)
	if changed, err := repository.RestoreMissingMaintenanceDelivery(ctx, oldCleanup); err != nil || !changed {
		var retained, oldJob bool
		if queryErr := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM obsolete_publication_output_cleanup WHERE operation_id=? AND state='queued'),
			EXISTS(SELECT 1 FROM river_job WHERE id=?)`, oldCleanup.ID, *oldCleanup.RiverJobID).Scan(ctx, &retained, &oldJob); queryErr != nil {
			t.Fatal(queryErr)
		}
		t.Fatalf("restore obsolete cleanup delivery: changed=%t state=%s started=%t retained=%t oldJob=%t err=%v",
			changed, oldCleanup.State, oldCleanup.StartedAt != nil, retained, oldJob, err)
	}
	cleanupOperation, err = repository.GetOperation(ctx, oldCleanup.ID)
	if err != nil || cleanupOperation.RiverJobID == nil || *cleanupOperation.RiverJobID == *oldCleanup.RiverJobID ||
		cleanupOperation.Attempt != oldCleanup.Attempt+1 || string(cleanupOperation.InputSnapshot) != string(oldCleanup.InputSnapshot) {
		t.Fatalf("replacement obsolete cleanup operation = %+v, %v", cleanupOperation, err)
	}
	if changed, err := repository.RestoreMissingMaintenanceDelivery(ctx, oldCleanup); err != nil || changed {
		t.Fatalf("stale obsolete cleanup delivery restored: changed=%t err=%v", changed, err)
	}
	callsBeforeReset := 0
	remove := func(context.Context, ObsoletePublicationOutputCleanup) error { callsBeforeReset++; return nil }
	if acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, oldCleanup.ID, oldCleanup.Attempt, *oldCleanup.RiverJobID, remove); err != nil || acquired || callsBeforeReset != 0 {
		t.Fatalf("stale cleanup delivery: acquired=%t calls=%d err=%v", acquired, callsBeforeReset, err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(cancelCtx, cleanupOperation.ID, cleanupOperation.Attempt, *cleanupOperation.RiverJobID, func(_ context.Context, authority ObsoletePublicationOutputCleanup) error {
		callsBeforeReset++
		if authority.NamespaceClaimID != obsoleteClaim || authority.Generation != obsoleteGeneration {
			t.Errorf("replacement changed cleanup authority: %+v", authority)
		}
		cancel()
		return context.Canceled
	})
	cancel()
	if acquired || !errors.Is(err, context.Canceled) || callsBeforeReset != 1 {
		t.Fatalf("replacement cleanup delivery: acquired=%t calls=%d err=%v", acquired, callsBeforeReset, err)
	}
	recheck := seedMatchingRecheckBatch(t, db)
	publish, candidate := uuid.New(), uuid.New()
	prepared := validPreparedCandidateForTest(t)
	prepared.OutputPath = oldRoot
	preparedJSON, err := json.Marshal(prepared)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		job, err := newSourceRepublishRiverClient(t, ctx, db).InsertTx(ctx, tx.Tx, publication.TrackArgs{OperationID: publish}, nil)
		if err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO operation(id,kind,state,stage,river_job_id,input_snapshot)
			VALUES (?,'publish_track_v1','queued','queued',?,jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','rewrite'))`,
			publish, job.Job.ID, position, epoch).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO track_publication_attempt
			(operation_id,position_id,epoch,expected_generation,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest,prepared_candidate)
			VALUES (?,?,?,?,?,'rewrite','queued','{}','{}',?::jsonb)`, publish, position, epoch, generation, candidate, string(preparedJSON)).Exec(ctx); err != nil {
			return err
		}
		_, err = tx.NewRaw(`INSERT INTO matching_local_recheck_publication(operation_id,recheck_id,output_epoch,position_id,
			candidate_generation,predecessor_position_id,predecessor_generation,predecessor_claim_id,same_path,predecessor_snapshot)
			VALUES (?,?,?,?,?,?,?,?,true,jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,
				'generation',?::uuid,'namespace_claim_id',?::uuid,'relative_path','track.flac',
				'current',jsonb_build_object('relative_path','track.flac','generation',?::uuid)))`,
			publish, recheck, epoch, position, candidate, position, generation, claimID,
			position, epoch, generation, claimID, generation).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	token, err := repository.RunOutputResetRequest(ctx, OutputResetRequest{
		ExpectedOldRoot: oldRoot, NewRoot: newRoot,
		Prepare: func(context.Context, func(OutputResetDirectory) error) error { return nil },
		Finish:  func(context.Context, OutputResetJournal) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	staging, err := repository.ListRetiredPublicationStaging(ctx)
	if err != nil || len(staging) != 1 || staging[0].Token != token || staging[0].OldRoot != oldRoot || len(staging[0].Directories) != 1 {
		t.Fatalf("retired staging evidence = %+v, %v", staging, err)
	}
	entry := staging[0].Directories[0]
	identity := prepared.Result.InstalledOwnership.Identity
	if entry.OutputPath != oldRoot || entry.DirectoryName != prepared.DirectoryName || entry.FileName != prepared.FileName ||
		entry.MTime == nil || *entry.MTime != *identity.MTime || entry.SizeBytes == nil || *entry.SizeBytes != *identity.SizeBytes {
		t.Fatalf("retired staging file metadata = %+v", entry)
	}
	var fields int
	if err := db.NewRaw(`SELECT count(*) FROM output_reset_journal, jsonb_object_keys(cleanup_outcomes->'publication_staging'->0)
		WHERE token=?`, token).Scan(ctx, &fields); err != nil || fields != 5 {
		t.Fatalf("retired staging metadata fields = %d, %v", fields, err)
	}
	var retired bool
	if err := db.NewRaw(`SELECT NOT EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)
		AND NOT EXISTS(SELECT 1 FROM matching_local_recheck_publication WHERE operation_id=?)
		AND NOT EXISTS(SELECT 1 FROM track_publication_attempt WHERE operation_id=?)
		AND EXISTS(SELECT 1 FROM operation o JOIN river_job j ON j.id=o.river_job_id
			WHERE o.id=? AND o.state='failed' AND o.finished_at IS NOT NULL AND j.state='cancelled')`,
		recheck, publish, publish, publish).Scan(ctx, &retired); err != nil || !retired {
		t.Fatalf("reset did not retire matching republication: %v, %v", retired, err)
	}
	if data, err := os.ReadFile(filepath.Join(oldRoot, "track.flac")); err != nil || string(data) != "preserve on reset" {
		t.Fatalf("reset changed original output: %q, %v", data, err)
	}
	var got uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if got == epoch || got != token {
		t.Fatalf("output epoch = %s, want reset token %s distinct from %s", got, token, epoch)
	}
	var publications, claims, reservations, authorities int
	for query, target := range map[string]*int{"SELECT count(*) FROM track_publication": &publications, "SELECT count(*) FROM publication_namespace_claim": &claims, "SELECT count(*) FROM publication_namespace_reservation": &reservations, "SELECT count(*) FROM position_source_authority": &authorities} {
		if err := db.NewRaw(query).Scan(ctx, target); err != nil {
			t.Fatal(err)
		}
	}
	if publications != 0 || claims != 0 || reservations != 0 || authorities != 0 {
		t.Fatalf("publication state after reset: publications=%d claims=%d reservations=%d authority=%d", publications, claims, reservations, authorities)
	}
	if row, err := repository.ReadObsoletePublicationOutputCleanup(ctx, cleanupOperation.ID); err != nil || row != nil {
		t.Fatalf("reset retained obsolete cleanup authority: %+v %v", row, err)
	}
	var jobState string
	if err := db.NewRaw(`SELECT state FROM river_job WHERE id=?`, *cleanupOperation.RiverJobID).Scan(ctx, &jobState); err != nil || jobState != "cancelled" {
		t.Fatalf("obsolete cleanup job after reset=%q %v", jobState, err)
	}
	settled, err := repository.GetOperation(ctx, cleanupOperation.ID)
	if err != nil || settled.State != "failed" || settled.SafeError == nil || settled.FinishedAt == nil {
		t.Fatalf("obsolete cleanup operation after reset=%+v %v", settled, err)
	}
	calls := 0
	if acquired, err := repository.ExecuteObsoletePublicationOutputCleanup(ctx, cleanupOperation.ID, cleanupOperation.Attempt, *cleanupOperation.RiverJobID, func(context.Context, ObsoletePublicationOutputCleanup) error { calls++; return nil }); err != nil || acquired || calls != 0 {
		t.Fatalf("reset delivery invoked filesystem: acquired=%t calls=%d err=%v", acquired, calls, err)
	}
	var retainedPositions int
	if err := db.NewRaw(`SELECT count(*) FROM release_track WHERE id=? AND release_id=? AND track_id=?`, position, releaseID, trackID).Scan(ctx, &retainedPositions); err != nil || retainedPositions != 1 {
		t.Fatalf("retained local position = %d, %v", retainedPositions, err)
	}
	newGeneration := uuid.New()
	if _, err := db.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?, ?, ?, 'track.flac', '{}', '{}', '{}', '{}', 1, now())`, position, got, newGeneration); err != nil {
		t.Fatalf("republish after reset: %v", err)
	}
	var created bool
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		created, err = compareAndSetPositionSourceAuthorityTx(ctx, tx, nil, PositionSourceAuthority{PositionID: position, Mode: "automatic", Revision: uuid.New(), PublicationEpoch: got, PublicationGeneration: newGeneration, SourceLocationID: uuid.New(), MediaVariantID: domain.MediaVariantID{1}})
		return err
	}); err != nil || !created {
		t.Fatalf("establish authority after reset: created=%t err=%v", created, err)
	}
}
