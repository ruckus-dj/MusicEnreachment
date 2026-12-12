//go:build integration

package persistence

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

func TestOrdinaryPublicationInstallSettlesExactReceiptAfterLaterLyricsEdit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, repository, input, observation := prepareManualLyricsCommitFixture(t)
	guard := f.guard
	receipt := ordinaryPublicationInstallFixture(input, observation)
	stale := receipt
	stale.PreviousTarget = &OrdinaryPublicationFileMeasurement{
		RelativePath: receipt.PreviousTarget.RelativePath, Witness: receipt.PreviousTarget.Witness,
		Identity: PublicationFileIdentity{SizeBytes: publicationFixtureInt64(11), MTime: input.Rewrite.Ownership.MTime, SHA256: input.Rewrite.Ownership.SHA256},
	}
	if _, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, stale); !errors.Is(err, ErrPublicationAdmissionConflict) ||
		!errors.Is(err, ErrOrdinaryPublicationInstallNotAdmitted) {
		t.Fatalf("admitted a different predecessor: %v", err)
	}
	admitted, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
	if err != nil || admitted == nil || admitted.Token == uuid.Nil {
		t.Fatalf("begin = %#v, %v", admitted, err)
	}
	if _, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt); !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("second begin = %v; want pending", err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET candidate_generation=? WHERE operation_id=?`, uuid.New(), guard.OperationID); err == nil {
		t.Fatal("changed the admitted attempt")
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE publication_ordinary_install_permit SET receipt='{}' WHERE operation_id=?`, guard.OperationID); err == nil {
		t.Fatal("changed the admitted receipt")
	}
	if ok, err := repository.CommitPublicationResult(ctx, guard, receipt.Result); ok || !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("unpermitted commit = %v, %v", ok, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, guard.ExpectedPositionID); err != nil {
		t.Fatalf("later desired edit blocked: %v", err)
	}

	successor := guard
	successor.ClaimUUID, successor.BootUUID, successor.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
	if outcome, err := repository.ClaimPublicationDelivery(ctx, successor); outcome != PublicationDeliveryBlocked || !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("claim without exact lease = %s, %v", outcome, err)
	}
	pending, err := repository.PendingOrdinaryPublicationInstall(ctx, successor)
	if err != nil || pending == nil || pending.Token != admitted.Token || pending.ParentIdentity != receipt.ParentIdentity ||
		pending.StagingLease != receipt.StagingLease || !samePublicationPreparedResult(pending.Result, receipt.Result) {
		t.Fatalf("pending receipt = %#v, %v", pending, err)
	}
	successor.OrdinaryInstallLeaseToken = pending.Token
	if outcome, err := repository.ClaimPublicationDelivery(ctx, successor); outcome != PublicationDeliveryInterrupted || err != nil {
		t.Fatalf("claim with exact lease = %s, %v", outcome, err)
	}
	guard.OrdinaryInstallLeaseToken = admitted.Token
	if ok, err := repository.FinishOrdinaryPublicationInstall(ctx, guard, admitted.Token); ok || !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("stale claim finish = %v, %v", ok, err)
	}
	if ok, err := repository.FinishOrdinaryPublicationInstall(ctx, successor, admitted.Token); err != nil || !ok {
		t.Fatalf("exact receipt finish = %v, %v", ok, err)
	}
	var generation uuid.UUID
	var latestLyricsClaimed bool
	err = f.db.NewRaw(`SELECT p.generation, EXISTS (SELECT 1 FROM publication_manual_lyrics_receipt r WHERE r.position_id=p.position_id)
		FROM track_publication p WHERE p.position_id=?`, guard.ExpectedPositionID).Scan(ctx, &generation, &latestLyricsClaimed)
	if err != nil || generation != guard.CandidateGeneration || latestLyricsClaimed {
		t.Fatalf("installed generation = %s, latest lyrics claimed = %v, err = %v", generation, latestLyricsClaimed, err)
	}
	if pending, err := repository.PendingOrdinaryPublicationInstall(ctx, successor); pending != nil || err != nil {
		t.Fatalf("permit remained after finish: %#v, %v", pending, err)
	}
}

func TestOrdinaryPublicationInstallRetainsReceiptOnFinishFailureAndAllowsExactAbort(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, repository, input, observation := prepareManualLyricsCommitFixture(t)
	guard := f.guard
	receipt := ordinaryPublicationInstallFixture(input, observation)
	admitted, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
	if err != nil || admitted == nil {
		t.Fatalf("begin = %#v, %v", admitted, err)
	}
	guard.OrdinaryInstallLeaseToken = admitted.Token
	if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION fail_ordinary_finish() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'injected ordinary finish failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `CREATE TRIGGER fail_ordinary_finish BEFORE DELETE ON track_publication_attempt
		FOR EACH ROW EXECUTE FUNCTION fail_ordinary_finish()`); err != nil {
		t.Fatal(err)
	}
	if ok, err := repository.FinishOrdinaryPublicationInstall(ctx, guard, admitted.Token); ok ||
		!errors.Is(err, ErrOrdinaryPublicationInstallPending) || !strings.Contains(err.Error(), "injected ordinary finish failure") {
		t.Fatalf("finish failure = %v, %v", ok, err)
	}
	if pending, err := repository.PendingOrdinaryPublicationInstall(ctx, guard); err != nil || pending == nil || pending.Token != admitted.Token {
		t.Fatalf("failed finish consumed receipt: %#v, %v", pending, err)
	}
	if err := repository.AbortUnstartedOrdinaryPublicationInstall(ctx, guard, uuid.New()); !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("unrelated abort = %v", err)
	}
	if err := repository.AbortUnstartedOrdinaryPublicationInstall(ctx, guard, admitted.Token); err != nil {
		t.Fatalf("abort = %v", err)
	}
	if pending, err := repository.PendingOrdinaryPublicationInstall(ctx, guard); pending != nil || err != nil {
		t.Fatalf("permit remained after abort: %#v, %v", pending, err)
	}
	var generation uuid.UUID
	if err := f.db.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, guard.ExpectedPositionID).Scan(ctx, &generation); err != nil ||
		generation != input.Rewrite.CurrentGeneration {
		t.Fatalf("failed finish or abort changed CURRENT: %s, %v", generation, err)
	}
}

func ordinaryPublicationInstallFixture(input PublicationInputs, observation PublicationStageObservation) OrdinaryPublicationInstallReceipt {
	witness := func(id uint64) sourcefs.StagedFileWitness {
		return sourcefs.StagedFileWitness{Platform: "darwin", Volume: 1, FileID: id, BornSec: 1}
	}
	return OrdinaryPublicationInstallReceipt{
		Result: PublicationResult{Observation: observation, InstalledOwnership: PublicationCurrentOwnership{
			Version: PublicationCurrentOwnershipVersion,
			Identity: PublicationFileIdentity{SizeBytes: observation.Ownership.ExpectedSize,
				MTime: observation.Ownership.ExpectedMTime, SHA256: observation.PayloadSHA256},
		}},
		StagingName:     uuid.NewString(),
		StagedFile:      witness(1),
		StagingLease:    witness(2),
		RootIdentity:    sourcefs.DirectoryIdentity{Platform: "unix", Volume: "1", FileID: "1"},
		ParentIdentity:  sourcefs.DirectoryIdentity{Platform: "unix", Volume: "1", FileID: "2"},
		StagingIdentity: sourcefs.DirectoryIdentity{Platform: "unix", Volume: "1", FileID: "3"},
		PreviousTarget: &OrdinaryPublicationFileMeasurement{
			RelativePath: input.Rewrite.RelativePath, Identity: input.Rewrite.Ownership, Witness: witness(3),
		},
	}
}
