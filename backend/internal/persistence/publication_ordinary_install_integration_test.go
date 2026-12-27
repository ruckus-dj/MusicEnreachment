//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"errors"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

func TestOrdinaryPublicationInstallSettlesExactReceiptAfterLaterLyricsEdit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, repository, input, observation := prepareManualLyricsCommitFixture(t)
	guard := f.guard
	source := sha256.Sum256([]byte("original audio"))
	probeID := uuid.New()
	if _, err := f.db.ExecContext(ctx, `INSERT INTO media_variant(size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm)
		VALUES (14,?,now(),'SHA-256'),(14,?,now(),'SHA-256')`, source[:], make([]byte, sha256.Size)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO media_probe_result(id,size_bytes,source_sha256,ffprobe_version,ffprobe_json,analysis_policy_version,observed_tags,inspected_at) VALUES (?,14,?,'7.1','{}',1,'{}',now())`, probeID, source[:]); err != nil {
		t.Fatal(err)
	}
	setSource := func(digest []byte, probe *uuid.UUID) error {
		_, err := f.db.ExecContext(ctx, `UPDATE track_publication SET source_sha256=?,source_probe_result_id=? WHERE position_id=?`,
			digest, probe, guard.ExpectedPositionID)
		return err
	}
	if err := setSource(make([]byte, sha256.Size), &probeID); deliverydiagnostic.SQLStateOf(err) != "23503" {
		t.Fatalf("CURRENT accepted a probe from another known digest: %v", err)
	}
	unknown := sha256.Sum256([]byte("unknown source"))
	if err := setSource(unknown[:], &probeID); deliverydiagnostic.SQLStateOf(err) != "23503" {
		t.Fatalf("CURRENT accepted an unknown variant digest: %v", err)
	}
	missing := uuid.New()
	if err := setSource(source[:], &missing); deliverydiagnostic.SQLStateOf(err) != "23503" {
		t.Fatalf("CURRENT accepted an unknown probe: %v", err)
	}
	if err := setSource(source[:], nil); deliverydiagnostic.SQLStateOf(err) != "23502" {
		t.Fatalf("CURRENT accepted an incomplete source pair: %v", err)
	}
	if err := setSource(source[:], &probeID); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, root); err != nil {
		t.Fatal(err)
	}
	receipt := ordinaryPublicationInstallFixture(input, observation, root)
	assertWorkspaceRejected := func(t *testing.T, receipt OrdinaryPublicationInstallReceipt) {
		t.Helper()
		if admitted, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt); admitted != nil ||
			!errors.Is(err, ErrPublicationAdmissionConflict) || !errors.Is(err, ErrOrdinaryPublicationInstallNotAdmitted) {
			t.Fatalf("begin without workspace custody = %#v, %v", admitted, err)
		}
		if pending, err := repository.PendingOrdinaryPublicationInstall(ctx, guard); pending != nil || err != nil {
			t.Fatalf("permit after rejected begin = %#v, %v", pending, err)
		}
	}
	t.Run("unregistered workspace", func(t *testing.T) {
		assertWorkspaceRejected(t, receipt)
	})
	workspace, err := repository.RegisterPublicationWorkspace(ctx, guard, PublicationWorkspaceOrdinary, root)
	if err != nil {
		t.Fatal(err)
	}
	receipt.StagingName = workspace.ID.String()
	t.Run("foreign workspace", func(t *testing.T) {
		if _, err := f.db.ExecContext(ctx, `UPDATE publication_workspace SET claim_uuid=? WHERE id=?`, uuid.New(), workspace.ID); err != nil {
			t.Fatal(err)
		}
		assertWorkspaceRejected(t, receipt)
	})
	if _, err := f.db.ExecContext(ctx, `UPDATE publication_workspace SET claim_uuid=? WHERE id=?`, guard.ClaimUUID, workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE publication_workspace SET cleanup_phase='marker_unlink' WHERE id=?`, workspace.ID); err != nil {
		t.Fatal(err)
	}
	assertWorkspaceRejected(t, receipt)
	if err := repository.ConfirmPublicationWorkspaceDirectory(ctx, guard, PublicationWorkspaceOrdinary, workspace); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("checkpoint after cleanup intent = %v; want admission conflict", err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE publication_workspace SET cleanup_phase='pending' WHERE id=?`, workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION reject_ordinary_handoff() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'injected handoff failure'; END $$;
		CREATE TRIGGER reject_ordinary_handoff BEFORE INSERT ON publication_ordinary_install_permit
			FOR EACH ROW EXECUTE FUNCTION reject_ordinary_handoff()`); err != nil {
		t.Fatal(err)
	}
	if admitted, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt); admitted != nil ||
		err == nil || !strings.Contains(err.Error(), "injected handoff failure") {
		t.Fatalf("injected permit failure = %#v, %v", admitted, err)
	}
	assertNoPublicationWorkspacePayload(t, f.db, workspace)
	if _, err := f.db.ExecContext(ctx, `DROP TRIGGER reject_ordinary_handoff ON publication_ordinary_install_permit`); err != nil {
		t.Fatal(err)
	}
	t.Run("omitted CURRENT measurement", func(t *testing.T) {
		missing := receipt
		missing.PreviousTarget = nil
		assertWorkspaceRejected(t, missing)
	})
	t.Run("unvalidated output root", func(t *testing.T) {
		wrongRoot := receipt
		wrongRoot.OutputRoot = t.TempDir()
		assertWorkspaceRejected(t, wrongRoot)
	})
	t.Run("prepared predecessor with aliased spelling", func(t *testing.T) {
		writer := newPublicationExecutionFixtureWithDatabase(t, f.db, "prepared-writer")
		release, want := seedDestructiveConsumerPermit(t, f.db, writer.guard, true, publicationInstallScope{
			Root:   root,
			Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: "independent.flac", RelativePath: "independent.flac"},
			Predecessor: &publicationInstallPredecessor{
				publicationInstallEndpoint: publicationInstallEndpoint{
					PositionID: uuid.New(), CanonicalKey: observation.RelativePath, RelativePath: "ROOT/FINAL.flac",
				},
			},
		})
		defer release()
		got, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
		if got != nil || !errors.Is(err, want) || !errors.Is(err, ErrOrdinaryPublicationInstallNotAdmitted) {
			t.Fatalf("ordinary begin with prepared predecessor = %v, %v", got, err)
		}
		assertNoPublicationWorkspacePayload(t, f.db, workspace)
	})
	stale := receipt
	stale.PreviousTarget = &OrdinaryPublicationFileMeasurement{
		RelativePath: receipt.PreviousTarget.RelativePath,
		Identity:     PublicationFileIdentity{SizeBytes: publicationFixtureInt64(11), MTime: input.Rewrite.Ownership.MTime, SHA256: input.Rewrite.Ownership.SHA256},
	}
	if _, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, stale); !errors.Is(err, ErrPublicationAdmissionConflict) ||
		!errors.Is(err, ErrOrdinaryPublicationInstallNotAdmitted) {
		t.Fatalf("admitted a different predecessor: %v", err)
	}
	checkReview := seedPublicationArtistReview(t, f.db, guard.ExpectedPositionID)
	admitted, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
	if err != nil || admitted == nil || admitted.Token == uuid.Nil {
		t.Fatalf("begin = %#v, %v", admitted, err)
	}
	if _, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt); !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("second begin = %v; want pending", err)
	}
	err = f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		attempt, err := readPublicationHandoffAttempt(ctx, tx, guard)
		if err != nil {
			return err
		}
		return updatePublicationHandoffAttempt(ctx, tx, guard, attempt, "candidate_generation=?", uuid.New())
	})
	if !errors.Is(err, errPublicationHandoffSuperseded) {
		t.Fatalf("candidate change against admitted attempt = %v", err)
	}
	assertPublicationInstallEndpointCount(t, f.db, guard.OperationID, 3) // Same-path endpoints are deduplicated.
	if ok, err := repository.CommitPublicationResult(ctx, guard, receipt.Result); ok || !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("unpermitted commit = %v, %v", ok, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, guard.ExpectedPositionID); err != nil {
		t.Fatalf("later desired edit blocked: %v", err)
	}

	successor := guard
	successor.RiverAttempt++
	successor.ClaimUUID, successor.BootUUID, successor.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
	stampPublicationExecution(t, f.db, &successor)
	if outcome, err := repository.ClaimPublicationDelivery(ctx, successor); outcome != PublicationDeliveryBlocked || !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("claim without exact lease = %s, %v", outcome, err)
	}
	pending, err := repository.PendingOrdinaryPublicationInstall(ctx, successor)
	if err != nil || pending == nil || pending.Token != admitted.Token || pending.OutputRoot != receipt.OutputRoot ||
		pending.StagingLeaseToken != receipt.StagingLeaseToken || pending.StagingLeaseVersion != receipt.StagingLeaseVersion ||
		!samePublicationPreparedResult(pending.Result, receipt.Result) {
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
	checkReview(false)
	var generation uuid.UUID
	var latestLyricsClaimed, inherited bool
	err = f.db.NewRaw(`SELECT p.generation, p.source_sha256=? AND p.source_probe_result_id=?, EXISTS (SELECT 1 FROM publication_manual_lyrics_receipt r WHERE r.position_id=p.position_id)
		FROM track_publication p WHERE p.position_id=?`, source[:], probeID, guard.ExpectedPositionID).Scan(ctx, &generation, &inherited, &latestLyricsClaimed)
	if err != nil || generation != guard.CandidateGeneration || latestLyricsClaimed || !inherited {
		t.Fatalf("installed generation = %s, latest lyrics claimed = %v, inherited source = %v, err = %v", generation, latestLyricsClaimed, inherited, err)
	}
	if pending, err := repository.PendingOrdinaryPublicationInstall(ctx, successor); pending != nil || err != nil {
		t.Fatalf("permit remained after finish: %#v, %v", pending, err)
	}
	assertPublicationInstallEndpointCount(t, f.db, guard.OperationID, 0)
	if state, err := repository.ReadOrdinaryPublicationInstallState(ctx, successor, *admitted); err != nil || state != OrdinaryPublicationInstallFinished {
		t.Fatalf("finished acknowledgement readback = %q, %v", state, err)
	}
	mismatched := *admitted
	mismatched.Result.InstalledOwnership.Identity.SHA256 = strings.Repeat("a", 64)
	if state, err := repository.ReadOrdinaryPublicationInstallState(ctx, successor, mismatched); err != nil || state != OrdinaryPublicationInstallUnknown {
		t.Fatalf("mismatched acknowledgement readback = %q, %v", state, err)
	}
	assertPublicationWorkspacePayload(t, f.db, workspace, path.Base(receipt.Result.Observation.RelativePath), receipt.Result.InstalledOwnership.Identity)
}

func TestOrdinaryPublicationInstallRetainsReceiptOnFinishFailureAndAllowsExactAbort(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, repository, input, observation := prepareManualLyricsCommitFixture(t)
	guard := f.guard
	root := t.TempDir()
	if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, root); err != nil {
		t.Fatal(err)
	}
	workspace, err := repository.RegisterPublicationWorkspace(ctx, guard, PublicationWorkspaceOrdinary, root)
	if err != nil {
		t.Fatal(err)
	}
	receipt := ordinaryPublicationInstallFixture(input, observation, root)
	receipt.StagingName = workspace.ID.String()
	admitted, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
	if err != nil || admitted == nil {
		t.Fatalf("begin = %#v, %v", admitted, err)
	}
	guard.OrdinaryInstallLeaseToken = admitted.Token
	err = f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		record, err := readOrdinaryPublicationInstall(ctx, tx, guard)
		if err != nil {
			return err
		}
		if record == nil {
			t.Fatal("admitted receipt is missing")
		}
		record.Receipt.OutputRoot += "-stale"
		return record.consume(ctx, tx, guard)
	})
	if !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
		t.Fatalf("consume with stale receipt = %v", err)
	}
	assertPublicationInstallEndpointCount(t, f.db, guard.OperationID, 3)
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
	assertPublicationInstallEndpointCount(t, f.db, guard.OperationID, 3)
	if state, err := repository.ReadOrdinaryPublicationInstallState(ctx, guard, *admitted); err != nil || state != OrdinaryPublicationInstallPending {
		t.Fatalf("rolled-back finish readback = %q, %v", state, err)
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
	assertPublicationInstallEndpointCount(t, f.db, guard.OperationID, 0)
	if state, err := repository.ReadOrdinaryPublicationInstallState(ctx, guard, *admitted); err != nil || state != OrdinaryPublicationInstallAborted {
		t.Fatalf("aborted acknowledgement readback = %q, %v", state, err)
	}
	if permit, err := repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt); permit != nil ||
		!errors.Is(err, ErrOrdinaryPublicationInstallNotAdmitted) {
		t.Fatalf("old permit was accepted as authority for a new Begin = %#v, %v", permit, err)
	}
	var generation uuid.UUID
	if err := f.db.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, guard.ExpectedPositionID).Scan(ctx, &generation); err != nil ||
		generation != input.Rewrite.CurrentGeneration {
		t.Fatalf("failed finish or abort changed CURRENT: %s, %v", generation, err)
	}
}

func TestOrdinaryPublicationInstallFencesRiverRestartDuringPermitWrite(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"admitted", "aborted"} {
		t.Run(action, func(t *testing.T) {
			f, repository, input, observation := prepareManualLyricsCommitFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			guard := f.guard
			root := t.TempDir()
			if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, root); err != nil {
				t.Fatal(err)
			}
			workspace, err := repository.RegisterPublicationWorkspace(ctx, guard, PublicationWorkspaceOrdinary, root)
			if err != nil {
				t.Fatal(err)
			}
			receipt := ordinaryPublicationInstallFixture(input, observation, root)
			receipt.StagingName = workspace.ID.String()
			var admitted *OrdinaryPublicationInstallReceipt
			if action == "aborted" {
				admitted, err = repository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
				if err != nil || admitted == nil {
					t.Fatalf("initial begin = %#v, %v", admitted, err)
				}
				guard.OrdinaryInstallLeaseToken = admitted.Token
			}
			successor := guard
			successor.RiverAttempt++
			successor.ClaimUUID, successor.BootUUID, successor.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
			barrier := &publicationInstallWriteBarrier{match: "install_" + action + ":", before: func() {
				stampPublicationExecution(t, f.db, &successor)
			}}
			racing := NewSetupManagerRepository(f.db.WithQueryHook(barrier))
			if action == "admitted" {
				got, err := racing.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
				if got != nil || !errors.Is(err, ErrOrdinaryPublicationInstallNotAdmitted) || !errors.Is(err, ErrPublicationAdmissionConflict) {
					t.Fatalf("stale begin = %#v, %v", got, err)
				}
				if got, err := repository.PendingOrdinaryPublicationInstall(ctx, successor); got != nil || err != nil {
					t.Fatalf("stale begin retained custody: %#v, %v", got, err)
				}
				assertNoPublicationWorkspacePayload(t, f.db, workspace)
				assertPublicationInstallEndpointCount(t, f.db, guard.OperationID, 0)
			} else {
				if err := racing.AbortUnstartedOrdinaryPublicationInstall(ctx, guard, admitted.Token); !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
					t.Fatalf("stale abort = %v", err)
				}
				if got, err := repository.PendingOrdinaryPublicationInstall(ctx, successor); got == nil || got.Token != admitted.Token || err != nil {
					t.Fatalf("stale abort lost custody: %#v, %v", got, err)
				}
				assertPublicationInstallEndpointCount(t, f.db, guard.OperationID, 3)
				if outcome, err := repository.ClaimPublicationDelivery(ctx, successor); outcome != PublicationDeliveryInterrupted || err != nil {
					t.Fatalf("claim inspection = %q, %v", outcome, err)
				}
				if err := repository.AbortUnstartedOrdinaryPublicationInstall(ctx, successor, admitted.Token); err != nil {
					t.Fatalf("successor abort = %v", err)
				}
				assertPublicationInstallEndpointCount(t, f.db, guard.OperationID, 0)
			}
			if !barrier.hit {
				t.Fatal("permit transition did not reach the River CAS")
			}
		})
	}
}

type publicationInstallWriteBarrier struct {
	match  string
	before func()
	hit    bool
}

func (b *publicationInstallWriteBarrier) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if !b.hit && strings.Contains(event.Query, b.match) {
		b.hit = true
		b.before()
	}
	return ctx
}

func (*publicationInstallWriteBarrier) AfterQuery(context.Context, *bun.QueryEvent) {}

func ordinaryPublicationInstallFixture(input PublicationInputs, observation PublicationStageObservation, outputRoot string) OrdinaryPublicationInstallReceipt {
	leaseToken := uuid.New()
	return OrdinaryPublicationInstallReceipt{
		Result: PublicationResult{Observation: observation, InstalledOwnership: PublicationCurrentOwnership{
			Version: PublicationCurrentOwnershipVersion,
			Identity: PublicationFileIdentity{SizeBytes: observation.Ownership.ExpectedSize,
				MTime: observation.Ownership.ExpectedMTime, SHA256: observation.PayloadSHA256},
		}},
		OutputRoot: outputRoot, StagingName: uuid.NewString(), StagingLeaseToken: leaseToken,
		StagingLeaseVersion: fileversion.Stamp{SizeBytes: int64(len(leaseToken.String())), MTime: time.Unix(1, 0).UTC()},
		PreviousTarget: &OrdinaryPublicationFileMeasurement{
			RelativePath: input.Rewrite.RelativePath, Identity: input.Rewrite.Ownership,
		},
	}
}
