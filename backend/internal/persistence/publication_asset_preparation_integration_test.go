//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPublicationAssetPreparationCommitPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicationExecutionFixture(t)
	pubSourceProtectionHoldWithFixture(t, f)
	firstStart := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET kind=?,queue=?,state='running',attempt=1,attempted_at=?,args=jsonb_build_object('operation_id',?::text) WHERE id=?`,
		(publication.AssetsArgs{}).Kind(), publication.AssetsQueue, firstStart, f.guard.OperationID, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	var hold PublicationSourceHold
	if err := f.db.NewSelect().Model(&hold).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	var attempt TrackPublicationAttempt
	if err := f.db.NewSelect().Model(&attempt).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil || input.Audio == nil || input.InitialLyrics == nil {
		t.Fatalf("decode fixture audio inputs = %+v, %v", input, err)
	}
	input.Audio.RootID = hold.SourceRootID
	input.Audio.LocationID = hold.SourceLocationID
	input.Audio.WorkID = hold.WorkID
	input.Audio.MediaVariantID = hold.MediaVariantID
	input.Audio.ConfiguredRootPath = hold.ConfiguredPath
	input.Audio.InventoryRootPath = hold.InventoryPath
	input.Audio.RelativePath = hold.RelativePath
	input.Audio.SizeBytes = hold.SizeBytes
	input.Audio.MTime = hold.Mtime.UTC()
	// Deliberately keep the admitted lyrics revision stale.
	frozen, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt
		SET frozen_inputs=?::jsonb,prepared_lyrics=NULL WHERE operation_id=?`,
		string(frozen), f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	repository := NewSetupManagerRepository(f.db)
	firstStamp := deliverydiagnostic.ExecutionStamp{JobID: f.guard.RiverJobID, Attempt: 1, AttemptedAt: firstStart}
	firstCtx := deliverydiagnostic.WithExecutionStamp(ctx, firstStamp)
	capture, err := repository.ReadPublicationAssetPreparation(firstCtx, f.guard.OperationID, f.guard.RiverJobID, 1)
	if err != nil || capture == nil {
		t.Fatalf("read publication asset preparation = %+v, %v", capture, err)
	}
	if capture.Guard.OperationID != f.guard.OperationID || capture.Guard.ApplicationAttempt != 1 ||
		capture.Guard.RiverJobID != f.guard.RiverJobID || capture.Guard.RiverAttempt != 1 ||
		capture.Guard.Epoch != f.guard.Epoch || capture.Guard.CandidateGeneration != f.guard.CandidateGeneration ||
		capture.Guard.ExpectedPositionID != f.guard.ExpectedPositionID || capture.Input.InitialLyrics == nil {
		t.Fatalf("unexpected asset preparation capture: %+v", capture)
	}
	lyrics := "[00:01.00]hello\n[00:02.00]world\n"
	digest := sha256.Sum256([]byte(lyrics))
	prepared := PublicationPreparedLyrics{
		Source: "lrclib", Lyrics: lyrics, SHA256: hex.EncodeToString(digest[:]),
	}
	// River can snooze a job and pick it up again at the same integer attempt.
	// The old callback must not read the new execution or hand off its result.
	secondStamp := firstStamp
	secondStamp.AttemptedAt = firstStart.Add(time.Second)
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET attempted_at=? WHERE id=?`, secondStamp.AttemptedAt, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if stale, err := repository.ReadPublicationAssetPreparation(firstCtx, f.guard.OperationID, f.guard.RiverJobID, 1); err != nil || stale != nil {
		t.Fatalf("read equal-attempt stale asset execution = %+v, %v; want nil, nil", stale, err)
	}
	inserter := new(publicationAdmissionInserter)
	if changed, err := repository.CommitPublicationAssetPreparation(firstCtx, inserter, capture.Guard, capture.Current, prepared); err != nil || changed || inserter.args != nil {
		t.Fatalf("commit equal-attempt stale asset execution = %t, %v; inserted args = %+v", changed, err, inserter.args)
	}
	secondCtx := deliverydiagnostic.WithExecutionStamp(ctx, secondStamp)
	capture, err = repository.ReadPublicationAssetPreparation(secondCtx, f.guard.OperationID, f.guard.RiverJobID, 1)
	if err != nil || capture == nil {
		t.Fatalf("read replacement asset execution = %+v, %v", capture, err)
	}
	// A position reader/author must not block this delivery-specific handoff.
	positionTx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = positionTx.Rollback() }()
	if _, err := positionTx.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR NO KEY UPDATE`, f.guard.ExpectedPositionID); err != nil {
		t.Fatal(err)
	}
	handoffCtx, cancel := context.WithTimeout(secondCtx, 5*time.Second)
	defer cancel()
	changed, err := repository.CommitPublicationAssetPreparation(handoffCtx, inserter, capture.Guard, capture.Current, prepared)
	if err != nil || !changed {
		t.Fatalf("commit publication asset preparation = %t, %v", changed, err)
	}
	if err := positionTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if inserter.args == nil || inserter.args.Kind() != (publication.TrackArgs{}).Kind() {
		t.Fatalf("handoff River args = %#v, want track installation", inserter.args)
	}
	var operationState, operationStage string
	var operationAttempt int
	var operationRiverJobID int64
	if err := f.db.NewRaw(`SELECT state,stage,attempt,river_job_id FROM operation WHERE id=?`, f.guard.OperationID).
		Scan(ctx, &operationState, &operationStage, &operationAttempt, &operationRiverJobID); err != nil {
		t.Fatal(err)
	}
	if operationState != "queued" || operationStage != "queued" || operationAttempt != 1 || operationRiverJobID != inserter.id {
		t.Fatalf("handed-off operation = %s/%s attempt=%d job=%d, want queued/queued attempt=1 job=%d",
			operationState, operationStage, operationAttempt, operationRiverJobID, inserter.id)
	}
	var preparedRaw []byte
	if err := f.db.NewRaw(`SELECT prepared_lyrics FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).
		Scan(ctx, &preparedRaw); err != nil {
		t.Fatal(err)
	}
	var stored PublicationPreparedLyrics
	expected := prepared
	expected.InputDigest = PublicationFirstLyricsInputDigest(capture.Current)
	if err := json.Unmarshal(preparedRaw, &stored); err != nil || stored != expected {
		t.Fatalf("stored prepared lyrics = %+v, %v; want %+v", stored, err, expected)
	}
	var holdJobID int64
	if err := f.db.NewRaw(`SELECT river_job_id FROM publication_source_hold WHERE operation_id=?`, f.guard.OperationID).
		Scan(ctx, &holdJobID); err != nil || holdJobID != inserter.id {
		t.Fatalf("source hold job = %d, %v; want %d", holdJobID, err, inserter.id)
	}
	// A replay of the old asset guard is a stale no-op.
	changed, err = repository.CommitPublicationAssetPreparation(ctx, inserter, capture.Guard, capture.Current, prepared)
	if err != nil || changed {
		t.Fatalf("replayed asset commit = %t, %v; want false, nil", changed, err)
	}
	var trackJobs int
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?`,
		(publication.TrackArgs{}).Kind(), f.guard.OperationID.String()).Scan(ctx, &trackJobs); err != nil || trackJobs != 1 {
		t.Fatalf("track jobs = %d, %v; want one", trackJobs, err)
	}
}

func TestPublicationAssetPreparationRequiresFrozenSourceHoldPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicationExecutionFixture(t)
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET kind=?,queue=?,state='running',attempt=1,args=jsonb_build_object('operation_id',?::text) WHERE id=?`,
		(publication.AssetsArgs{}).Kind(), publication.AssetsQueue, f.guard.OperationID, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt
		SET prepared_lyrics=NULL WHERE operation_id=?`, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	repository := NewSetupManagerRepository(f.db)
	capture, err := repository.ReadPublicationAssetPreparation(ctx, f.guard.OperationID, f.guard.RiverJobID, 1)
	if err != nil || capture == nil {
		t.Fatalf("read publication asset preparation = %+v, %v", capture, err)
	}
	inserter := new(publicationAdmissionInserter)
	changed, err := repository.CommitPublicationAssetPreparation(ctx, inserter, capture.Guard, capture.Current,
		PublicationPreparedLyrics{Source: "none"})
	if !errors.Is(err, ErrPublicationAssetPreparationConflict) || changed || inserter.args != nil {
		t.Fatalf("missing source hold commit = %t, %v, args=%#v; want conflict before insert", changed, err, inserter.args)
	}
	var operationJobID int64
	if err := f.db.NewRaw(`SELECT river_job_id FROM operation WHERE id=?`, f.guard.OperationID).Scan(ctx, &operationJobID); err != nil || operationJobID != f.guard.RiverJobID {
		t.Fatalf("operation job = %d, %v; want unchanged %d", operationJobID, err, f.guard.RiverJobID)
	}
	var trackJobs int
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?`,
		(publication.TrackArgs{}).Kind(), f.guard.OperationID.String()).Scan(ctx, &trackJobs); err != nil || trackJobs != 0 {
		t.Fatalf("track jobs after failed commit = %d, %v; want none", trackJobs, err)
	}
}

func TestPublicationDeliveryRejectsAssetAndUnpreparedLyricsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicationExecutionFixture(t)
	repository := NewSetupManagerRepository(f.db)
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET kind=?,queue=? WHERE id=?`,
		(publication.AssetsArgs{}).Kind(), publication.AssetsQueue, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET prepared_lyrics=NULL WHERE operation_id=?`,
		f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	outcome, err := repository.ClaimPublicationDelivery(ctx, f.guard)
	if err != nil || outcome != PublicationDeliveryBlocked {
		t.Fatalf("asset delivery claim = %q, %v; want blocked", outcome, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET kind=?,queue=? WHERE id=?`,
		(publication.TrackArgs{}).Kind(), publication.Queue, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO river_job(kind,args,state,attempt,finalized_at) VALUES (?,jsonb_build_object('operation_id',?::text),'completed',1,now())`,
		(publication.AssetsArgs{}).Kind(), f.guard.OperationID.String()); err != nil {
		t.Fatal(err)
	}
	outcome, err = repository.ClaimPublicationDelivery(ctx, f.guard)
	if err != nil || outcome != PublicationDeliveryBlocked {
		t.Fatalf("unprepared lyrics claim = %q, %v; want blocked", outcome, err)
	}
	prepared := `{"source":"none","lyrics":"","sha256":"","warning_code":""}`
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET prepared_lyrics=?::jsonb WHERE operation_id=?`,
		prepared, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	outcome, err = repository.ClaimPublicationDelivery(ctx, f.guard)
	if err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("prepared lyrics claim = %q, %v; want acquired", outcome, err)
	}
	var claimCount int
	if err := f.db.NewRaw(`SELECT count(*) FROM publication_execution_claim WHERE operation_id=?`, f.guard.OperationID).
		Scan(ctx, &claimCount); err != nil || claimCount != 1 {
		t.Fatalf("execution claims = %d, %v; want one", claimCount, err)
	}
}
