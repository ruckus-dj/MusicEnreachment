//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// This fixture constructs a typed upgrade from a real admitted source and
// CURRENT. It does not exercise the separate typed upgrade admission API.
func TestPreparedAudioUpgradeHandoffPostgreSQL(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	initializeRiver(t, ctx, db)
	base := newFirstAdmissionFixture(t, ctx, db)
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('publication_format','mka') ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	source := strings.Repeat("3b", 32)
	if _, err := db.ExecContext(ctx, `UPDATE media_variant SET source_sha256=decode(?,'hex'),
		sha256_calculated_at=now(),sha256_algorithm='SHA-256',sha256_applied_operation_id=? WHERE id=?`, source, uuid.New(), base.variantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE media_probe_result SET source_sha256=decode(?,'hex') WHERE id=(SELECT success_probe_result_id FROM source_analysis_step WHERE work_id=? AND step='probe')`, source, base.workID); err != nil {
		t.Fatal(err)
	}
	fixture := seedSourceRepublishAdmissionFixture(t, base, "prepared-upgrade")
	fixture.admission.Prepare = sourceRepublishAdmissionPlanner(t, base.selections[0].InstallationID, new(int), false)
	client := newSourceRepublishRiverClient(t, ctx, db)
	operation, err := base.repo.AdmitSourceRepublishRetainingSelection(ctx, fixture.admission, client)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := base.repo.ReadPublicationAttempt(ctx, operation)
	if err != nil || attempt == nil {
		t.Fatalf("read attempt: %v", err)
	}
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		t.Fatal(err)
	}
	if input.Audio.SourceSHA256 != source {
		t.Fatalf("admission froze source SHA-256 %q, want %s", input.Audio.SourceSHA256, source)
	}
	wrong := *input.Audio
	wrong.SourceSHA256 = strings.Repeat("f", 64)
	if err := validatePublicationSourceIdentity(ctx, db, *fixture.request.Source, wrong); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("unrelated digest accepted for held variant: %v", err)
	}
	wrong = *input.Audio
	wrong.ProbeResultID = uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO media_probe_result(id,source_sha256,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,audio_stream_count)
		SELECT ?,source_sha256,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,audio_stream_count
		FROM media_probe_result WHERE id=?`, wrong.ProbeResultID, input.Audio.ProbeResultID); err != nil {
		t.Fatal(err)
	}
	if err := validatePublicationSourceIdentity(ctx, db, *fixture.request.Source, wrong); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unselected probe with identical facts: %v", err)
	}
	republish := input.SourceRepublish
	input.Version = PublicationAudioUpgradeInputsVersion
	input.SourceAuthorityMode = fixture.authority.Mode
	input.AudioUpgrade = &PublicationAudioUpgradeInput{
		SourceAuthorityRevision: fixture.authority.Revision,
		ReceiptTrackSourceID:    &republish.Association.ID,
		Current:                 republish.Current,
	}
	input.SourceRepublish = nil
	input.AudioUpgrade.Current.AudioFacts.ChannelLayout = "stereo"
	input.AudioUpgrade.Current.AudioFacts.BitDepth = new(16)
	input.AudioUpgrade.Current.AudioFacts.SampleRate = new(44100)
	if err := input.Validate(); err != nil {
		t.Fatalf("typed upgrade inputs: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE track_publication SET actual_audio=?::jsonb WHERE position_id=?`,
		string(mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: input.AudioUpgrade.Current.AudioFacts})), fixture.position); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE track_publication_attempt SET frozen_inputs=?::jsonb WHERE operation_id=?`,
		string(mustPublicationJSON(input)), operation); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publication_source_hold SET receipt_track_source_id=?,receipt_track_id=? WHERE operation_id=?`,
		republish.Association.ID, fixture.track, operation); err != nil {
		t.Fatal(err)
	}
	var job int64
	if err := db.NewRaw(`SELECT river_job_id FROM operation WHERE id=?`, operation).Scan(ctx, &job); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, job); err != nil {
		t.Fatal(err)
	}
	guard := PublicationDeliveryGuard{
		OperationID: operation, ApplicationAttempt: 1, RiverJobID: job, RiverAttempt: 1,
		ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: uuid.NewString(),
		Epoch: attempt.Epoch, CandidateGeneration: attempt.CandidateGeneration, ExpectedPositionID: fixture.position,
	}
	if outcome, err := base.repo.ClaimPublicationDelivery(ctx, guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim: %s %v", outcome, err)
	}
	attempt, err = base.repo.ReadPublicationAttempt(ctx, operation)
	if err != nil {
		t.Fatal(err)
	}
	candidate := validPreparedCandidateForTest(t)
	candidate.InputsDigest = PublicationPreparedCandidateInputsDigest(attempt)
	candidate.Result.Observation.RelativePath = input.AudioUpgrade.Current.RelativePath
	candidate.Result.Observation.QualityPolicyVersion = input.QualityPolicyVersion
	facts := input.AudioUpgrade.Current.AudioFacts
	facts.BitDepth = new(24)
	facts.SampleRate = new(48000)
	candidate.Result.Observation.ActualAudio = mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: facts})
	candidate.Result.Observation.ActualMetadata = mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: input.DesiredTags})
	candidate.Result.Observation.ActualAssets = mustPublicationJSON(input.AudioUpgrade.Current.Assets)
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, candidate.OutputPath); err != nil {
		t.Fatal(err)
	}
	assertRejected := func(t *testing.T, candidate PublicationPreparedCandidate) {
		t.Helper()
		if ok, err := base.repo.CommitPublicationPreparedCandidate(ctx, client, guard, candidate); ok || !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("rejected handoff = %v, %v; want admission conflict", ok, err)
		}
		attempt, err := base.repo.ReadPublicationAttempt(ctx, operation)
		if err != nil || attempt == nil || attempt.PreparedCandidate != nil || attempt.Phase != "preparing" {
			t.Fatalf("attempt after rejected handoff = %#v, %v", attempt, err)
		}
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind='publish_track_v1' AND args->>'operation_id'=?`, operation.String()).Scan(ctx, &count); err != nil || count != 1 {
			t.Fatalf("jobs after rejected handoff = %d, %v", count, err)
		}
	}
	t.Run("unregistered workspace", func(t *testing.T) {
		assertRejected(t, candidate)
	})
	workspace, err := base.repo.RegisterPublicationWorkspace(ctx, guard, PublicationWorkspacePrepared, candidate.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	candidate.DirectoryName = workspace.ID.String()
	t.Run("foreign workspace", func(t *testing.T) {
		if _, err := db.ExecContext(ctx, `UPDATE publication_workspace SET claim_uuid=? WHERE id=?`, uuid.New(), workspace.ID); err != nil {
			t.Fatal(err)
		}
		assertRejected(t, candidate)
	})
	if _, err := db.ExecContext(ctx, `UPDATE publication_workspace SET claim_uuid=? WHERE id=?`, guard.ClaimUUID, workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publication_workspace SET cleanup_phase='marker_unlink' WHERE id=?`, workspace.ID); err != nil {
		t.Fatal(err)
	}
	assertRejected(t, candidate)
	if _, err := db.ExecContext(ctx, `UPDATE publication_workspace SET cleanup_phase='pending' WHERE id=?`, workspace.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION reject_prepared_handoff() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'injected handoff failure'; END $$;
		CREATE TRIGGER reject_prepared_handoff BEFORE INSERT ON river_job
			FOR EACH ROW EXECUTE FUNCTION reject_prepared_handoff()`); err != nil {
		t.Fatal(err)
	}
	if ok, err := base.repo.CommitPublicationPreparedCandidate(ctx, client, guard, candidate); ok || err == nil ||
		!strings.Contains(err.Error(), "injected handoff failure") {
		t.Fatalf("injected prepared handoff failure = %v, %v", ok, err)
	}
	assertNoPublicationWorkspacePayload(t, db, workspace)
	if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_prepared_handoff ON river_job`); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*PublicationStageObservation)
	}{
		{"equal quality", func(o *PublicationStageObservation) {
			o.ActualAudio = mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: input.AudioUpgrade.Current.AudioFacts})
		}},
		{"changed tags", func(o *PublicationStageObservation) {
			o.ActualMetadata = mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: map[string][]string{"TITLE": {"other"}}})
		}},
		{"changed assets", func(o *PublicationStageObservation) {
			assets := input.AudioUpgrade.Current.Assets
			size := int64(4)
			assets.Cover = PublicationCoverOutcome{State: PublicationAssetEmbedded, MIME: "image/jpeg", SizeBytes: &size, SHA256: strings.Repeat("a", 64)}
			o.ActualAssets = mustPublicationJSON(assets)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := candidate
			test.mutate(&bad.Result.Observation)
			assertRejected(t, bad)
		})
	}
	if ok, err := base.repo.CommitPublicationPreparedCandidate(ctx, client, guard, candidate); err != nil || !ok {
		t.Fatalf("valid upgrade handoff = %v, %v", ok, err)
	}
	assertPublicationWorkspacePayload(t, db, workspace, candidate.FileName, candidate.Result.InstalledOwnership.Identity)
	if err := db.NewRaw(`SELECT river_job_id FROM operation WHERE id=?`, operation).Scan(ctx, &job); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, job); err != nil {
		t.Fatal(err)
	}
	guard.RiverJobID = job
	guard.ClaimUUID = uuid.New()
	guard.DeliveryToken = uuid.NewString()
	if outcome, err := base.repo.ClaimPublicationDelivery(ctx, guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim installer: %s %v", outcome, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE position_source_authority SET revision=? WHERE position_id=?`, uuid.New(), fixture.position); err != nil {
		t.Fatal(err)
	}
	calls := 0
	committed, err := base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(context.Context) error {
		calls++
		return nil
	})
	if err != nil || committed || calls != 0 {
		t.Fatalf("stale install = %v, %v; callbacks=%d", committed, err, calls)
	}
	if _, err := db.ExecContext(ctx, `UPDATE position_source_authority SET revision=? WHERE position_id=?`, fixture.authority.Revision, fixture.position); err != nil {
		t.Fatal(err)
	}
	t.Run("ordinary predecessor overlaps prepared target", func(t *testing.T) {
		writer := newPublicationExecutionFixtureWithDatabase(t, db, "ordinary-writer")
		release, want := seedDestructiveConsumerPermit(t, db, writer.guard, false, publicationInstallScope{
			Root:   candidate.OutputPath,
			Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: "independent.flac", RelativePath: "independent.flac"},
			Predecessor: &publicationInstallPredecessor{
				publicationInstallEndpoint: publicationInstallEndpoint{
					PositionID: uuid.New(), CanonicalKey: "other-key.flac", RelativePath: candidate.Result.Observation.RelativePath,
				},
			},
		})
		defer release()
		committed, err = base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(context.Context) error {
			calls++
			return nil
		})
		if committed || calls != 0 || !errors.Is(err, want) {
			t.Fatalf("prepared install under ordinary fence = %v, %v, callbacks=%d", committed, err, calls)
		}
	})
	if _, err := db.ExecContext(ctx, `UPDATE track_publication SET initial_lyrics='{"generation":123}'::jsonb WHERE position_id=?`, fixture.position); err != nil {
		t.Fatal(err)
	}
	committed, err = base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(context.Context) error {
		calls++
		return nil
	})
	if err == nil || committed || calls != 0 {
		t.Fatalf("invalid carried lyrics install = %v, %v; callbacks=%d", committed, err, calls)
	}
	if _, err := db.ExecContext(ctx, `UPDATE track_publication SET initial_lyrics=NULL WHERE position_id=?`, fixture.position); err != nil {
		t.Fatal(err)
	}
	guard.PreparedCandidateLeaseDirectory = candidate.DirectoryName
	recovery := candidate.Result
	recovery.PreparedCandidateRecovery = true
	committed, err = base.repo.InstallPreparedPublicationCandidate(ctx, guard, recovery, func(context.Context) error {
		calls++
		return nil
	})
	if committed || calls != 0 || !errors.Is(err, ErrPreparedPublicationInstallPending) {
		t.Fatalf("recovery without a permit = %v, %v; callbacks=%d", committed, err, calls)
	}

	t.Run("root changes during conditional admission", func(t *testing.T) {
		moved := t.TempDir()
		barrier := &publicationInstallWriteBarrier{match: "INSERT INTO publication_install_endpoint", before: func() {
			if _, err := db.ExecContext(t.Context(), `UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, moved); err != nil {
				t.Fatal(err)
			}
		}}
		racing := NewSetupManagerRepository(db.WithQueryHook(barrier))
		calls := 0
		installed, err := racing.InstallPreparedPublicationCandidate(t.Context(), guard, candidate.Result, func(context.Context) error {
			calls++
			return nil
		})
		if !barrier.hit || installed || calls != 0 || !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("admission across root change = %v, %v; reached=%v callbacks=%d", installed, err, barrier.hit, calls)
		}
		if token, err := base.repo.PendingPreparedPublicationInstall(t.Context(), guard); token != uuid.Nil || err != nil {
			t.Fatalf("rejected admission retained permit %s: %v", token, err)
		}
		assertPublicationInstallEndpointCount(t, db, guard.OperationID, 0)
		if _, err := db.ExecContext(t.Context(), `UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, candidate.OutputPath); err != nil {
			t.Fatal(err)
		}
	})

	lostCommit := errors.New("injected lost prepared install commit acknowledgment")
	committed, err = base.repo.installPreparedPublicationCandidate(ctx, guard, candidate.Result, func(context.Context) error {
		calls++
		return nil
	}, func(ctx context.Context, opts *sql.TxOptions, run func(context.Context, bun.Tx) error) error {
		return db.RunInTx(ctx, opts, func(ctx context.Context, tx bun.Tx) error {
			if err := run(ctx, tx); err != nil {
				return err
			}
			return lostCommit // no durable permit is visible to the bounded reread
		})
	})
	if committed || calls != 0 || !errors.Is(err, lostCommit) || !errors.Is(err, ErrPreparedPublicationInstallPending) ||
		!strings.Contains(err.Error(), "commit outcome unknown") {
		t.Fatalf("admit without a visible permit = %v, %v; callbacks=%d", committed, err, calls)
	}

	loseCommit := func(n int) preparedInstallTransaction {
		return func(ctx context.Context, opts *sql.TxOptions, run func(context.Context, bun.Tx) error) error {
			if err := db.RunInTx(ctx, opts, run); err != nil {
				return err
			}
			n--
			if n == 0 {
				return lostCommit
			}
			return nil
		}
	}
	committed, err = base.repo.installPreparedPublicationCandidate(ctx, guard, candidate.Result, func(context.Context) error {
		calls++
		return nil
	}, loseCommit(1))
	if committed || calls != 0 || !errors.Is(err, lostCommit) || !errors.Is(err, ErrPreparedPublicationInstallPending) ||
		!strings.Contains(err.Error(), "exact permit retained") {
		t.Fatalf("lost admit acknowledgment = %v, %v; callbacks=%d", committed, err, calls)
	}
	firstPermit, err := base.repo.PendingPreparedPublicationInstall(ctx, guard)
	if err != nil || firstPermit == uuid.Nil {
		t.Fatalf("read durable admit = %s, %v", firstPermit, err)
	}
	committed, err = base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(context.Context) error {
		calls++
		return nil
	})
	if committed || calls != 0 || !errors.Is(err, ErrPreparedPublicationInstallPending) {
		t.Fatalf("rediscovered permit authorized a fresh callback = %v, %v; callbacks=%d", committed, err, calls)
	}
	// Model an unstarted permit whose staged file and predecessor the service
	// has verified. Even a durably committed abort cannot authorize rename.
	err = base.repo.abortUnstartedPreparedPublicationInstall(ctx, guard, firstPermit, nil, loseCommit(1))
	if !errors.Is(err, lostCommit) || !errors.Is(err, ErrPreparedPublicationInstallPending) ||
		!strings.Contains(err.Error(), "commit outcome unknown") {
		t.Fatalf("lost abort acknowledgment = %v", err)
	}
	if pending, err := base.repo.PendingPreparedPublicationInstall(ctx, guard); err != nil || pending != uuid.Nil {
		t.Fatalf("read durable abort = %s, %v", pending, err)
	}

	refusal := filedecision.WithKind(errors.New("native rename refused before mutation"), filedecision.RefusedBeforeMutation)
	t.Run("fresh refusal consumes only its admitted token", func(t *testing.T) {
		var freshToken uuid.UUID
		calls := 0
		committed, err := base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(ctx context.Context) error {
			calls++
			token, err := base.repo.PendingPreparedPublicationInstall(ctx, guard)
			if err != nil || token == uuid.Nil || token == firstPermit {
				t.Errorf("missing fresh callback permit: %s, %v", token, err)
			}
			freshToken = token
			return refusal
		})
		if committed || calls != 1 || !errors.Is(err, refusal) || errors.Is(err, ErrPreparedPublicationInstallPending) ||
			filedecision.KindOf(err) != filedecision.RefusedBeforeMutation {
			t.Fatalf("fresh refusal = %v, %v; callbacks=%d", committed, err, calls)
		}
		if pending, err := base.repo.PendingPreparedPublicationInstall(ctx, guard); err != nil || pending != uuid.Nil {
			t.Fatalf("refusal did not consume exact token %s: %s, %v", freshToken, pending, err)
		}
		assertPublicationWorkspacePayload(t, db, workspace, candidate.FileName, candidate.Result.InstalledOwnership.Identity)
		attempt, err := base.repo.ReadPublicationAttempt(ctx, guard.OperationID)
		if err != nil || attempt == nil || attempt.PreparedCandidate == nil || attempt.PreparedCandidate.DirectoryName != candidate.DirectoryName {
			t.Fatalf("refusal lost the prepared candidate: %v, %v", attempt, err)
		}
		var generation uuid.UUID
		if err := db.NewRaw(`SELECT generation FROM track_publication WHERE position_id=?`, fixture.position).Scan(ctx, &generation); err != nil ||
			generation != input.AudioUpgrade.Current.Generation {
			t.Fatalf("refusal changed CURRENT: %s, %v", generation, err)
		}
	})
	t.Run("uncertain abort remains recovery required", func(t *testing.T) {
		calls := 0
		committed, err := base.repo.installPreparedPublicationCandidate(ctx, guard, candidate.Result, func(context.Context) error {
			calls++
			return refusal
		}, loseCommit(2))
		if committed || calls != 1 || !errors.Is(err, refusal) || !errors.Is(err, lostCommit) ||
			!errors.Is(err, ErrPreparedPublicationInstallPending) || filedecision.KindOf(err) != filedecision.RecoveryRequired {
			t.Fatalf("ambiguous abort = %v, %v; callbacks=%d", committed, err, calls)
		}
		if pending, err := base.repo.PendingPreparedPublicationInstall(ctx, guard); err != nil || pending != uuid.Nil {
			t.Fatalf("read committed abort with lost acknowledgment: %s, %v", pending, err)
		}
	})
	t.Run("stale abort and recovered refusal retain exact permit", func(t *testing.T) {
		var admitted uuid.UUID
		freshCalls := 0
		committed, err := base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(ctx context.Context) error {
			freshCalls++
			token, err := base.repo.PendingPreparedPublicationInstall(ctx, guard)
			if err != nil || token == uuid.Nil {
				t.Errorf("missing callback permit: %s, %v", token, err)
			}
			admitted = token
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='retryable' WHERE id=?`, guard.RiverJobID); err != nil {
				t.Fatal(err)
			}
			return refusal
		})
		if committed || freshCalls != 1 || !errors.Is(err, refusal) || !errors.Is(err, ErrPreparedPublicationInstallPending) ||
			filedecision.KindOf(err) != filedecision.RecoveryRequired {
			t.Fatalf("stale abort = %v, %v; callbacks=%d", committed, err, freshCalls)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running' WHERE id=?`, guard.RiverJobID); err != nil {
			t.Fatal(err)
		}
		freshRetryCalls := 0
		committed, err = base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(context.Context) error {
			freshRetryCalls++
			return refusal
		})
		if committed || freshRetryCalls != 0 || !errors.Is(err, ErrPreparedPublicationInstallPending) ||
			filedecision.KindOf(err) != filedecision.RecoveryRequired {
			t.Fatalf("retained token replayed = %v, %v; callbacks=%d", committed, err, freshRetryCalls)
		}
		inspectCalls := 0
		committed, err = base.repo.InstallPreparedPublicationCandidate(ctx, guard, recovery, func(context.Context) error {
			inspectCalls++
			return refusal
		})
		if committed || inspectCalls != 1 || !errors.Is(err, refusal) || !errors.Is(err, ErrPreparedPublicationInstallPending) ||
			filedecision.KindOf(err) != filedecision.RecoveryRequired {
			t.Fatalf("inspection refusal = %v, %v; callbacks=%d", committed, err, inspectCalls)
		}
		if pending, err := base.repo.PendingPreparedPublicationInstall(ctx, guard); err != nil || pending != admitted {
			t.Fatalf("refusal changed retained token: %s, %v; want %s", pending, err, admitted)
		}
		// The fixture's native callback did not mutate; resume the independent finish tests.
		if err := base.repo.AbortUnstartedPreparedPublicationInstall(ctx, guard, admitted); err != nil {
			t.Fatal(err)
		}
	})

	finishRefusedCalls := 0
	committed, err = base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(ctx context.Context) error {
		finishRefusedCalls++
		_, err := db.ExecContext(ctx, `UPDATE river_job SET state='retryable' WHERE id=?`, guard.RiverJobID)
		return err
	})
	if committed || finishRefusedCalls != 1 || !errors.Is(err, ErrPreparedPublicationInstallPending) {
		t.Fatalf("unapplied finish after native callback = %v, %v; callbacks=%d", committed, err, finishRefusedCalls)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running' WHERE id=?`, guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	retained, err := base.repo.PendingPreparedPublicationInstall(ctx, guard)
	if err != nil || retained == uuid.Nil {
		t.Fatalf("unapplied finish lost its permit: %s, %v", retained, err)
	}
	// This callback did not mutate the fixture; the unused permit may be removed.
	if err := base.repo.AbortUnstartedPreparedPublicationInstall(ctx, guard, retained); err != nil {
		t.Fatal(err)
	}

	nativeErr := errors.New("injected prepared native failure")
	committed, err = base.repo.InstallPreparedPublicationCandidate(ctx, guard, candidate.Result, func(ctx context.Context) error {
		var count int
		err := db.NewRaw(`SELECT count(*) FROM publication_prepared_install_permit
			WHERE operation_id=? AND install_scope->>'Root'=?
				AND install_scope #>> '{Target,RelativePath}'=?
				AND install_scope #>> '{Predecessor,RelativePath}'=?
				AND install_scope #>> '{Predecessor,Generation}'=?
				AND install_scope #>> '{Predecessor,CanonicalKey}' IS NOT NULL`,
			guard.OperationID, candidate.OutputPath, candidate.Result.Observation.RelativePath,
			input.AudioUpgrade.Current.RelativePath, input.AudioUpgrade.Current.Generation.String()).Scan(ctx, &count)
		if err != nil || count != 1 {
			t.Errorf("exact permit not durably visible during native callback: %d, %v", count, err)
		}
		if pending, err := base.repo.PendingPreparedPublicationInstall(ctx, guard); err != nil || pending == uuid.Nil || pending == firstPermit {
			t.Errorf("native callback did not use a fresh permit: %s, %v", pending, err)
		}
		return nativeErr
	})
	if committed || !errors.Is(err, nativeErr) {
		t.Fatalf("prepared install under native failure = %v, %v", committed, err)
	}
	requireNoPublicationResultReceipt(t, db)
	committed, err = base.repo.installPreparedPublicationCandidate(ctx, guard, recovery, func(context.Context) error {
		calls++
		return nil
	}, loseCommit(2))
	if !committed || err != nil || calls != 1 {
		t.Fatalf("settle exact retained prepared permit despite lost acknowledgment = %v, %v; callbacks=%d", committed, err, calls)
	}
	requirePublicationResultReceipt(t, db, guard)
	var verified bool
	if err := db.NewRaw(`SELECT source_sha256=decode(?,'hex') AND source_probe_result_id=? AND ownership #>> '{identity,sha256}'=?
		AND encode(source_sha256,'hex')<>(ownership #>> '{identity,sha256}')
		FROM track_publication WHERE position_id=? AND generation=?`, source, input.Audio.ProbeResultID, recovery.InstalledOwnership.Identity.SHA256,
		fixture.position, guard.CandidateGeneration).Scan(ctx, &verified); err != nil || !verified {
		t.Fatalf("recovered upgrade lost independent source and installed hashes: %v, %v", verified, err)
	}
	if pending, err := base.repo.PendingPreparedPublicationInstall(ctx, guard); err != nil || pending != uuid.Nil {
		t.Fatalf("settlement did not consume the exact permit = %s, %v", pending, err)
	}
}
