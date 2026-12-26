//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

func TestLyricsAdmissionReadsMetadataSnapshotWithoutLockingWriter(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, mode := range []string{"manual", "automatic retry"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			f, _, input, _ := prepareManualLyricsCommitFixtureWithDatabase(t, db, uuid.NewString())
			req := PublicationAdmission{PositionID: f.guard.ExpectedPositionID, metadataRevision: input.ManualLyrics.ExpectedMetadataRevision}
			var current TrackPublication
			if err := f.db.NewSelect().Model(&current).Where("position_id=?", req.PositionID).Scan(ctx); err != nil {
				t.Fatal(err)
			}
			current.ActualMetadata = []byte(`{"version":1,"tags":{"TITLE":["published title"],"ARTIST":["artist"],"Lyrics":["old lyrics"]}}`)
			validate := validateManualLyricsAdmission
			if mode == "automatic retry" {
				validate = validateAutomaticLyricsRetryAdmission
				// This CURRENT has no text. A digest alone cannot authorize replacement.
				current.ActualMetadata = []byte(`{"version":1,"tags":{"TITLE":["published title"],"ARTIST":["artist"]}}`)
				if _, err := f.db.ExecContext(ctx, `UPDATE release_track SET metadata='{}' WHERE id=?`, req.PositionID); err != nil {
					t.Fatal(err)
				}
				assets, err := DecodePublicationAssetOutcomes(current.ActualAssets)
				if err != nil {
					t.Fatal(err)
				}
				input.AutomaticLyricsRetry = &PublicationAutomaticLyricsRetryInput{
					ExpectedMetadataRevision: req.metadataRevision, ConfirmedCurrentGeneration: current.Generation, CurrentAssets: assets,
				}
				input.ManualLyrics = nil
			}
			input.DesiredTags = map[string][]string{"TITLE": {"caller title"}}
			writer, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			if _, err := writer.ExecContext(ctx, `UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, req.PositionID); err != nil {
				t.Fatal(err)
			}
			check := func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='300ms'`); err != nil {
					return err
				}
				return validate(ctx, tx, req, &input, current)
			}
			if err := f.db.RunInTx(ctx, nil, check); err != nil {
				t.Fatalf("admission did not read the committed baseline alongside a metadata writer: %v", err)
			}
			if want := map[string][]string{"TITLE": {"published title"}, "ARTIST": {"artist"}}; !reflect.DeepEqual(input.DesiredTags, want) {
				t.Fatalf("rewrite tags = %v; want CURRENT tags without lyrics: %v", input.DesiredTags, want)
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := f.db.RunInTx(ctx, nil, check); !errors.Is(err, ErrPublicationAdmissionConflict) {
				t.Fatalf("admission accepted stale metadata revision: %v", err)
			}
		})
	}
}

// Exercise the real River handoff and the two database snapshots surrounding
// installation using the unoccupied position from the admission rollback case.
func runLyricsRetryAdmission(t *testing.T, db *bun.DB, request PublicationAdmission) {
	ctx := t.Context()
	repo := NewSetupManagerRepository(db)
	client := openPublicationRiver(t, db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	input, err := DecodePublicationInputs(request.FrozenInputs)
	if err != nil {
		t.Fatal(err)
	}
	output := t.TempDir()
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('output_directory',?),('tools_directory',?),('active_ffmpeg_installation_id',?)
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=excluded.setting_value`, output, t.TempDir(), input.Tools[0].InstallationID.String())
	input.Format = publication.AudioFormatSource
	input.Rewrite.RelativePath = request.NamespaceManifest[1].RelativePath
	input.Rewrite.Ownership.MTime = publicationFixtureInt64(20)
	input.Rewrite.Ownership.SHA256 = strings.Repeat("a", 64)
	input.DesiredTags = map[string][]string{"TITLE": {"Current"}, "ARTIST": {"Artist"}}
	const old = "[00:01.00]old"
	oldDigest := sha256.Sum256([]byte(old))
	prior := PublicationInitialLyricsProjection{
		Version: PublicationInitialLyricsVersion, Generation: input.Rewrite.CurrentGeneration,
		Source: "lrclib", SHA256: hex.EncodeToString(oldDigest[:]), LookupKey: strings.Repeat("b", 64),
		Outcome: PublicationOptionalLyricsExactRoundTrip, AuthorityMetadataRevision: 1,
		Authority: "automatic", AuthorityState: "absent", AuthorityProvenance: "source_metadata",
	}
	assets := PublicationAssetOutcomes{
		Version: PublicationAssetOutcomesVersion,
		Cover:   PublicationCoverOutcome{State: PublicationAssetAbsent},
		Lyrics:  PublicationLyricsOutcome{State: PublicationAssetEmbedded, Format: "lrc", SHA256: prior.SHA256},
	}
	input.AutomaticLyricsRetry = &PublicationAutomaticLyricsRetryInput{
		ExpectedMetadataRevision: 1, ConfirmedCurrentGeneration: input.Rewrite.CurrentGeneration,
		CurrentAssets: assets, CurrentLookupKey: prior.LookupKey,
	}
	ownership := PublicationCurrentOwnership{Version: PublicationCurrentOwnershipVersion, Identity: input.Rewrite.Ownership}
	actual := PublicationCommitMetadata{Version: 1, Tags: map[string][]string{
		"TITLE": {"Current"}, "ARTIST": {"Artist"}, "LYRICS": {old},
	}}
	exec(`UPDATE track_publication SET relative_path=?,ownership=?::jsonb,actual_metadata=?::jsonb,actual_assets=?::jsonb,
		initial_lyrics=?::jsonb,quality_policy_version=? WHERE position_id=?`, input.Rewrite.RelativePath, string(mustJSON(ownership)),
		string(mustJSON(actual)), string(mustJSON(assets)), string(mustJSON(prior)),
		publication.QualityPolicyVersion, request.PositionID)
	request.FrozenInputs = mustJSON(input)
	admission := LyricsAdmission{PublicationAdmission: request, ExpectedMetadataRevision: 1}
	id, err := repo.AdmitLyricsRewrite(ctx, admission, client)
	if err != nil {
		t.Fatal(err)
	}
	admission.CandidateGeneration = uuid.New()
	if _, err := repo.AdmitLyricsRewrite(ctx, admission, client); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("duplicate admission: %v", err)
	}
	startJob := func(kind, queue string) int64 {
		t.Helper()
		var job int64
		if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1
			WHERE id=(SELECT river_job_id FROM operation WHERE id=?) AND kind=? AND queue=? RETURNING id`, id, kind, queue).Scan(ctx, &job); err != nil {
			t.Fatal(err)
		}
		return job
	}
	job := startJob((publication.AssetsArgs{}).Kind(), publication.AssetsQueue)
	capture, err := repo.ReadPublicationAssetPreparation(ctx, id, job, 1)
	if err != nil || capture == nil || capture.Input.Audio != nil || capture.Current.LyricsLookupKey != prior.LookupKey ||
		capture.Current.LyricsMatch.Title != "Current" ||
		capture.Current.LyricsMatch.Artist != "Artist" || capture.Current.LyricsMatch.Duration != 0 {
		t.Fatalf("CURRENT preflight = %+v, %v", capture, err)
	}
	const lyrics = "[00:01.00]new"
	digest := sha256.Sum256([]byte(lyrics))
	match := capture.Current.LyricsMatch
	match.Duration = 183.375
	receipt := PublicationPreparedLyrics{
		Source: "lrclib", Mode: capture.Current.LyricsMode, Lyrics: lyrics, SHA256: hex.EncodeToString(digest[:]),
		MeasuredDuration: match.Duration, LookupKey: PublicationLyricsKey(match, capture.Current.LyricsMode),
	}
	// A reply racing a different CURRENT must not consume this assets job.
	exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, uuid.New(), request.PositionID)
	if ok, err := repo.CommitPublicationAssetPreparation(ctx, client, capture.Guard, capture.Current, receipt); ok || !errors.Is(err, ErrPublicationAssetPreparationConflict) {
		t.Fatalf("handoff after generation change = %v, %v", ok, err)
	}
	exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, prior.Generation, request.PositionID)
	edit := func(revision int64, refuse bool) error {
		envelope := librarymetadata.Envelope{
			Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition,
			Desired: map[string]librarymetadata.FieldValue{},
		}
		if refuse {
			envelope.Desired["synced_lyrics"] = librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
		}
		_, err := NewLibraryRepository(db).UpdateMetadata(ctx, envelope.Scope, request.ExpectedReleaseID, request.PositionID, revision, envelope, nil)
		return err
	}
	// Cancellation during HTTP must leave the position free for a new command.
	if err := edit(1, true); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.CommitPublicationAssetPreparation(ctx, client, capture.Guard, capture.Current, receipt); ok || !errors.Is(err, ErrPublicationAssetPreparationConflict) {
		t.Fatalf("handoff after manual refusal = %v, %v", ok, err)
	}
	cancel := func(jobID int64) {
		t.Helper()
		exec(`UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, jobID)
		if err := repo.RecoverTerminalPublicationJob(ctx, jobID); err != nil {
			t.Fatal(err)
		}
	}
	assertReleased := func() {
		t.Helper()
		var released bool
		err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation o JOIN track_publication c ON c.position_id=?
			WHERE o.id=? AND o.state='failed' AND NOT o.tools_read_required
			AND c.generation=? AND c.actual_assets=?::jsonb AND c.actual_metadata=?::jsonb
			AND NOT EXISTS (SELECT FROM track_publication_attempt WHERE position_id=c.position_id)
			AND NOT EXISTS (SELECT FROM publication_execution_claim WHERE operation_id=o.id)
			AND NOT EXISTS (SELECT FROM operation_tool_read_hold WHERE operation_id=o.id)
			AND NOT EXISTS (SELECT FROM publication_namespace_reservation WHERE position_id=c.position_id AND generation=?))`,
			request.PositionID, id, prior.Generation, string(mustJSON(assets)), string(mustJSON(actual)), admission.CandidateGeneration).Scan(ctx, &released)
		if err != nil || !released {
			t.Fatalf("stale lyrics attempt not released with CURRENT intact: %v", err)
		}
	}
	cancel(job)
	if err := edit(2, false); err != nil {
		t.Fatal(err)
	}
	input.AutomaticLyricsRetry.ExpectedMetadataRevision = 3
	admission.ExpectedMetadataRevision = 3
	admission.FrozenInputs = mustJSON(input)
	restart := func() {
		t.Helper()
		admission.CandidateGeneration = uuid.New()
		id, err = repo.AdmitLyricsRewrite(ctx, admission, client)
		if err != nil {
			t.Fatal(err)
		}
		job = startJob((publication.AssetsArgs{}).Kind(), publication.AssetsQueue)
		capture, err = repo.ReadPublicationAssetPreparation(ctx, id, job, 1)
		if err != nil || capture == nil {
			t.Fatalf("new retry preflight: %v", err)
		}
	}
	const disable = `INSERT INTO app_setting(setting_name,setting_value) VALUES ('lrclib_enabled','false')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=excluded.setting_value`
	const enable = `UPDATE app_setting SET setting_value='true' WHERE setting_name='lrclib_enabled'`
	restart()
	exec(disable)
	cancel(job)
	assertReleased()
	exec(enable)

	claimTrack := func(result PublicationPreparedLyrics) PublicationDeliveryGuard {
		t.Helper()
		if ok, err := repo.CommitPublicationAssetPreparation(ctx, client, capture.Guard, capture.Current, result); err != nil || !ok {
			t.Fatalf("asset handoff = %v, %v", ok, err)
		}
		guard := capture.Guard
		guard.RiverQueue = publication.Queue
		guard.RiverJobID = startJob((publication.TrackArgs{}).Kind(), publication.Queue)
		guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken = uuid.New(), uuid.New(), uuid.NewString()
		if outcome, err := repo.ClaimPublicationDelivery(ctx, guard); err != nil || outcome != PublicationDeliveryAcquired {
			t.Fatalf("track claim = %v, %v", outcome, err)
		}
		return guard
	}
	// River can cancel before the writer has returned. Retry may release the
	// stale operation only after the exact claim becomes quiescent.
	restart()
	writer := claimTrack(receipt)
	exec(disable)
	cancel(writer.RiverJobID)
	var executing bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT FROM publication_execution_claim c JOIN operation o ON o.id=c.operation_id
		WHERE o.id=? AND o.state='failed' AND c.claim_uuid=? AND c.state='executing')`, id, writer.ClaimUUID).Scan(ctx, &executing); err != nil || !executing {
		t.Fatalf("cancelled writer lost its claim: %v", err)
	}
	if err := repo.MarkPublicationDeliveryReturned(ctx, writer); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RetryPublicationOperationAndEnqueue(ctx, id, client); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("retry after disabling LRCLIB: %v", err)
	}
	assertReleased()
	exec(enable)
	restart()
	choose := func(*ToolInstallation) ([]SourceAnalysisToolSelection, error) { return input.Tools, nil }
	// The evidence update and release of the attempt must commit together.
	same := receipt
	same.Lyrics, same.SHA256 = old, prior.SHA256
	guard := claimTrack(same)
	if attempt, err := repo.StartCurrentPublicationExecution(ctx, guard, output, choose, nil, client); err != nil || attempt != nil {
		t.Fatalf("unchanged lyrics started preparation: %+v, %v", attempt, err)
	}
	var settled bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM track_publication c JOIN operation o ON o.id=?
		WHERE c.position_id=? AND c.generation=? AND c.initial_lyrics->>'lookup_key'=?
		AND c.actual_assets=?::jsonb AND o.state='succeeded'
		AND NOT EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=c.position_id))`,
		id, request.PositionID, prior.Generation, same.LookupKey, string(mustJSON(assets))).Scan(ctx, &settled); err != nil || !settled {
		t.Fatalf("unchanged retry settlement: %v, %v", settled, err)
	}
	restart()
	if capture.Current.LyricsLookupKey != same.LookupKey {
		t.Fatalf("retry after unchanged lyrics: %+v", capture)
	}
	guard = claimTrack(receipt)
	attempt, err := repo.StartCurrentPublicationExecution(ctx, guard, output, choose, nil, client)
	if err != nil || attempt == nil || attempt.ExecutionStart == nil || attempt.PreparedLyrics == nil || attempt.PreparedLyrics.LookupKey != receipt.LookupKey {
		t.Fatalf("guarded start = %+v, %v", attempt, err)
	}
	frozen, live, err := repo.PublicationPreparationInputs(ctx, guard)
	if err != nil || !live || frozen.Audio != nil || frozen.AutomaticLyricsRetry == nil {
		t.Fatalf("preparation inputs = %+v, live=%v, %v", frozen, live, err)
	}
	if fresh, err := repo.CheckPublicationResultCurrent(ctx, guard); err != nil || !fresh {
		t.Fatalf("fresh result before manual refusal: fresh=%v, %v", fresh, err)
	}
	store := NewSettingsRepository(db)
	const plain = `{"lyrics_mode":"plain"}`
	// Probe from another connection without timing a blocked goroutine.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockToolsMoveGateExclusive(ctx, tx); err != nil {
			return err
		}
		for _, value := range []string{"true", "false"} {
			if err := guardLyricsPolicyWrite(ctx, tx, settings.LRCLIBEnabledKey, &value, false); err != nil {
				return err
			}
			var available bool
			if err := db.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(?,?)`, toolsCoordinationNamespace, lyricsRetryPolicyGateKey).Scan(ctx, &available); err != nil {
				return err
			}
			if available != (value == "true") {
				t.Fatalf("retry admission available=%v during LRCLIB save %s", available, value)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A policy save committed after the first snapshot invalidates admission.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		witness, err := readInstallInputs(ctx, tx, attempt, frozen)
		if err != nil {
			return err
		}
		if err := store.Set(ctx, settings.MediaPolicyKey, plain); err != nil {
			return err
		}
		return checkInstallInputs(ctx, tx, attempt, frozen, witness)
	}); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("mode changed during admission: %v", err)
	}
	if err := store.Delete(ctx, settings.MediaPolicyKey); err != nil {
		t.Fatal(err)
	}
	// Writers must wait until the permit is visible, even after the last read.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		witness, err := readInstallInputs(ctx, tx, attempt, frozen)
		if err != nil {
			return err
		}
		if err := checkInstallInputs(ctx, tx, attempt, frozen, witness); err != nil {
			return err
		}
		var writable bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM release_track WHERE id=? FOR UPDATE SKIP LOCKED)`, request.PositionID).Scan(ctx, &writable); err != nil {
			return err
		}
		if writable {
			t.Fatal("position unlocked before permit commit")
		}
		if err := db.NewRaw(`SELECT pg_try_advisory_xact_lock(?,?)`, toolsCoordinationNamespace, lyricsRetryPolicyGateKey).Scan(ctx, &writable); err != nil {
			return err
		}
		if writable {
			t.Fatal("lyrics policy unlocked before permit commit")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	target := request.NamespaceManifest[1]
	scope := publicationInstallScope{
		Root: output, Target: publicationInstallEndpoint{PositionID: request.PositionID, CanonicalKey: target.CanonicalKey, RelativePath: target.RelativePath},
	}
	release, _ := seedDestructiveConsumerPermit(t, db, guard, false, scope)
	if _, err := store.SetIfAbsent(ctx, settings.MediaPolicyKey, plain); !errors.Is(err, settings.ErrSettingsConflict) {
		t.Fatalf("mode change with live permit: %v", err)
	}
	if err := store.SetMany(ctx, map[string]string{
		settings.LRCLIBEnabledKey: "true", settings.MediaPolicyKey: `{"lyrics_mode":"any","covers":["caa"]}`, settings.LogLevelKey: "info",
	}); err != nil {
		t.Fatalf("unrelated save with live permit: %v", err)
	}
	if err := store.SetMany(ctx, map[string]string{
		settings.LogLevelKey: "debug", settings.LRCLIBEnabledKey: "false",
	}); !errors.Is(err, settings.ErrSettingsConflict) {
		t.Fatalf("disable with live permit: %v", err)
	}
	if level, _, err := store.Get(ctx, settings.LogLevelKey); err != nil || level != "info" {
		t.Fatalf("partial settings save: %q, %v", level, err)
	}
	if err := edit(3, true); !errors.Is(err, ErrLibraryMetadataConflict) {
		t.Fatalf("manual refusal with outstanding install permit: %v", err)
	}
	release()
	if err := store.Set(ctx, settings.LRCLIBEnabledKey, "false"); err != nil {
		t.Fatal(err)
	}
	exec(enable)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		witness, err := readInstallInputs(ctx, tx, attempt, frozen)
		if err != nil {
			t.Fatalf("read live install inputs: %v", err)
		}
		if err := edit(3, true); err != nil {
			t.Fatal(err)
		}
		return checkInstallInputs(ctx, tx, attempt, frozen, witness)
	}); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("manual refusal during install: %v", err)
	}
	if fresh, err := repo.CheckPublicationResultCurrent(ctx, guard); err != nil || fresh {
		t.Fatalf("stale result after manual refusal: fresh=%v, %v", fresh, err)
	}
	// Inspection evidence outlives the original writer's rename authority.
	release, _ = seedDestructiveConsumerPermit(t, db, guard, false, scope)
	if err := repo.MarkPublicationDeliveryReturned(ctx, guard); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, settings.MediaPolicyKey, plain); err != nil {
		t.Fatalf("quiescent writer blocked policy change: %v", err)
	}
	release()
	if err := store.Delete(ctx, settings.MediaPolicyKey); err != nil {
		t.Fatal(err)
	}
	cancel(guard.RiverJobID)
	assertReleased()
}
