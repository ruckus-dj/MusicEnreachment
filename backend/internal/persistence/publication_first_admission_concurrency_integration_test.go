//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// The actual admission snapshot fences a new association for its track, but
// does not prevent an unrelated provider projection from being written.
func TestFirstPublicationAdmissionGuardsPhantomTrackSourcePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := testpostgres.OpenMigratedWithRiver(t)
	initializeRiver(t, ctx, db)
	repo := NewSetupManagerRepository(db)
	releaseID, trackID, positionID := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_release(id,title) VALUES (?,'first admission concurrency')`, []any{releaseID}},
			{`INSERT INTO local_track(id,title) VALUES (?,'first admission concurrency')`, []any{trackID}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{positionID, releaseID, trackID}},
		} {
			if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
				return err
			}
		}
		return seedRecordingCreditBaselineTx(ctx, tx, positionID, trackID, "first admission concurrency", "Concurrency artist")
	}); err != nil {
		t.Fatal(err)
	}
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("canonicalize fixture root: %v", err)
	}
	now := time.Date(2025, 1, 2, 3, 4, 5, 123456000, time.UTC)
	rootID, locationID, workID, variantID, scanID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	seed := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO source_root(id,configured_path,display_name,scan_generation,inventory_path,processing_mode,status) VALUES (?,?, 'Source',1,?,'in_place','available')`, []any{rootID, rootPath, rootPath}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,'scan_source','succeeded','succeeded','{}'::jsonb,now())`, []any{scanID}},
		{`INSERT INTO media_variant(id,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count) VALUES (?,42,1,'ffprobe 1','{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2}]}','{}'::jsonb,?,?,1)`, []any{variantID, now, scanID}},
		{`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id) VALUES (?,?, 'track.flac',42,?,1,'audio',?)`, []any{locationID, rootID, now, variantID}},
		{`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,sha256_enabled,origin_scan_operation_id,current_location_id) VALUES (?,?,?,?,?,'track.flac',42,?,false,?,?)`, []any{workID, locationID, rootID, rootPath, rootPath, now, scanID, locationID}},
		{`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, []any{workID, variantID}},
		{`INSERT INTO source_analysis_step(work_id,step,state,success_probe_variant_id,success_reuse_origin) VALUES (?,'probe','succeeded',?,'executed')`, []any{workID, variantID}},
		{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata) VALUES (?,?,?,true,true,'manual','{}'::jsonb)`, []any{uuid.New(), trackID, variantID}},
	}
	for _, row := range seed {
		if _, err := db.ExecContext(ctx, row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	providerID, providerSourceID := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES (?,'first-admission-concurrency')`, providerID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,'first-admission-concurrency','https://example.invalid','configuration')`, providerSourceID, providerID); err != nil {
		t.Fatal(err)
	}
	installationID := uuid.New()
	verified := time.Now().UTC()
	versions, ffmpegBanner, ffprobeBanner := publicationFFmpegVersionFixture()
	installPath := "ffmpeg/release-concurrency"
	if runtime.GOOS == "windows" {
		installPath = `ffmpeg\release-concurrency`
	}
	if err := repo.CreateInstallation(ctx, &ToolInstallation{ID: installationID, PackageKind: "ffmpeg", PlatformGOOS: runtime.GOOS, PlatformGOARCH: runtime.GOARCH, SourceName: "fixture", ReleaseIdentity: "release-concurrency", RelativePath: installPath, State: "ready", ExecutableVerificationOutput: versions, Version: "ffmpeg 7.0 + ffprobe 7.0", ArtifactIdentities: json.RawMessage(`{}`), VerifiedAt: &verified}); err != nil {
		t.Fatal(err)
	}
	tools := []SourceAnalysisToolSelection{{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: filepath.ToSlash(installPath), Executable: "ffmpeg", Version: "ffmpeg 7.0 + ffprobe 7.0", VersionBanner: ffmpegBanner}, {PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: filepath.ToSlash(installPath), Executable: "ffprobe", Version: "ffmpeg 7.0 + ffprobe 7.0", VersionBanner: ffprobeBanner}}
	lossless, channels := true, 2
	input := PublicationInputs{Version: PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion, IntentKind: "audio", InitialLyrics: &PublicationInitialLyricsInput{ExpectedMetadataRevision: 0}, Audio: &PublicationAudioInput{WorkID: workID, RootID: rootID, LocationID: locationID, MediaVariantID: variantID, ProbeResultID: variantID, ConfiguredRootPath: rootPath, InventoryRootPath: rootPath, RelativePath: "track.flac", SizeBytes: 42, MTime: now, AnalysisPolicyVersion: 1, FFProbeVersion: "ffprobe 1", AudioFacts: PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels, Container: publication.AudioContainerFLAC, SupportedSourceContainer: true}}, Format: publication.AudioFormatSource, DesiredTags: map[string][]string{"TITLE": {"Fixture"}}, Tools: tools}
	frozen, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	newVariantID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(id,size_bytes) VALUES (?,24)`, newVariantID); err != nil {
		t.Fatal(err)
	}
	request := PublicationAdmission{PositionID: positionID, ExpectedReleaseID: releaseID, ExpectedEpoch: epoch, CandidateGeneration: uuid.New(), IntentKind: "audio", ToolsReadRequired: true, Tools: tools, Source: &PublicationSourceSelection{RootID: rootID, LocationID: locationID, WorkID: workID, MediaVariantID: variantID, ConfiguredPath: rootPath, InventoryPath: rootPath, RelativePath: "track.flac", SizeBytes: 42, MTime: now, HoldUUID: uuid.New()}, FrozenInputs: frozen, NamespaceManifest: []PublicationNamespaceNode{{CanonicalKey: "root", RelativePath: "root", NodeKind: "dir", DirectoryScope: "root"}, {CanonicalKey: "root/provisional.flac", RelativePath: "root/provisional.flac", NodeKind: "file"}}}
	otherPublication, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otherPublication.Rollback() }()
	if err := lockSourceMutationCompatibility(ctx, otherPublication); err != nil {
		t.Fatal(err)
	}
	repo.SetPublicationMatchingScorer(func(IncomingGroupingCapture, PublicationProviderTagContext) (*float64, error) {
		return nil, nil
	})
	const insertSource = `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
		VALUES (?,?,?,false,true,'manual','{}'::jsonb)`
	newAssociationID := uuid.New()
	var recordingID uuid.UUID
	if err := db.NewRaw(`SELECT recording_id FROM release_track WHERE id=?`, positionID).Scan(ctx, &recordingID); err != nil {
		t.Fatal(err)
	}
	mergeRepo, mergeSource := seedMusicBrainzMergeSource(t, ctx, db)
	merge := seedMusicBrainzRecordingMerge(t, ctx, db, mergeSource, recordingID)
	moving := make(chan struct{})
	finish := make(chan struct{})
	merged := make(chan error, 1)
	first := FirstPublicationAdmission{PublicationAdmission: request, PreviewDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PrepareFirst: func(_ context.Context, _ FirstPublicationAdmissionSnapshot, _ PublicationAdmission) ([]PublicationNamespaceNode, error) {
		// The merge must get past its topology reads while FIRST is open.
		// FIRST can still delay the actual binding UPDATE until P3. Do not
		// wait for that write inside the transaction that can delay it.
		go func() {
			conflict, err := mergeRepo.acceptMusicBrainzMerge(ctx, merge, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
				close(moving)
				reason, err := moveMusicBrainzRecordingBinding(ctx, tx, state)
				if err != nil || reason != "" {
					return reason, err
				}
				select {
				case <-finish:
					return "", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			})
			if conflict != "" {
				err = fmt.Errorf("unexpected merge conflict: %s", conflict)
			}
			merged <- err
		}()
		select {
		case <-moving:
		case err := <-merged:
			return nil, fmt.Errorf("merge stopped before binding transfer: %v", err)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// P3 baseline: the uncommitted admission still fences source changes.
		assertPublicationLockTimeout(t, publicationGuardWriteWithTimeout(ctx, db, insertSource, newAssociationID, trackID, newVariantID))
		if err := publicationGuardWriteWithTimeout(ctx, db, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order)
			VALUES (?,?,'release','release-key',0,1)`, providerSourceID, providerID); err != nil {
			return nil, fmt.Errorf("unrelated provider source insert failed: %w", err)
		}
		return []PublicationNamespaceNode{{CanonicalKey: "root", RelativePath: "root", NodeKind: "dir", DirectoryScope: "root"}, {CanonicalKey: "root/final.flac", RelativePath: "root/final.flac", NodeKind: "file"}}, nil
	}}
	if _, err := repo.AdmitFirstPublicationFromPreview(ctx, first, new(publicationAdmissionInserter)); err != nil {
		t.Fatal(err)
	}
	var retainedOperation uuid.UUID
	if err := db.NewRaw(`SELECT operation_id FROM track_publication_attempt WHERE position_id=? AND epoch=?`, positionID, epoch).Scan(ctx, &retainedOperation); err != nil {
		t.Fatalf("read retained FIRST operation: %v", err)
	}
	var retainedAttemptBefore, retainedOperationBefore string
	if err := db.NewRaw(`SELECT to_jsonb(a)::text FROM track_publication_attempt a WHERE a.position_id=? AND a.epoch=?`, positionID, epoch).Scan(ctx, &retainedAttemptBefore); err != nil {
		t.Fatalf("read retained FIRST attempt: %v", err)
	}
	if err := db.NewRaw(`SELECT to_jsonb(o)::text FROM operation o WHERE o.id=?`, retainedOperation).Scan(ctx, &retainedOperationBefore); err != nil {
		t.Fatalf("read retained FIRST operation snapshot: %v", err)
	}
	// A retained FIRST attempt owns its frozen output, not the underlying
	// binding. The merge must succeed and persist catch-up demand atomically.
	close(finish)
	if err := <-merged; err != nil {
		t.Fatalf("merge with retained FIRST: %v", err)
	}
	var requestedGeneration, dirtyGeneration int64
	var requiresCurrent bool
	if err := db.NewRaw(`SELECT r.requested_generation,r.requires_current,d.generation
		FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d
		ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id AND d.scope='binding_change'
		WHERE r.output_epoch=? AND r.position_id=?`, epoch, positionID).
		Scan(ctx, &requestedGeneration, &requiresCurrent, &dirtyGeneration); err != nil ||
		requestedGeneration != 1 || dirtyGeneration != requestedGeneration || requiresCurrent {
		t.Fatalf("merge did not persist visible binding demand: generation=%d dirty=%d requires_current=%v err=%v",
			requestedGeneration, dirtyGeneration, requiresCurrent, err)
	}
	var retainedAttemptAfter, retainedOperationAfter string
	if err := db.NewRaw(`SELECT to_jsonb(a)::text FROM track_publication_attempt a WHERE a.position_id=? AND a.epoch=?`, positionID, epoch).Scan(ctx, &retainedAttemptAfter); err != nil {
		t.Fatalf("merge changed retained FIRST attempt: %v", err)
	}
	if err := db.NewRaw(`SELECT to_jsonb(o)::text FROM operation o WHERE o.id=?`, retainedOperation).Scan(ctx, &retainedOperationAfter); err != nil {
		t.Fatalf("read retained FIRST operation after merge: %v", err)
	}
	if retainedAttemptAfter != retainedAttemptBefore || retainedOperationAfter != retainedOperationBefore {
		t.Fatalf("merge changed retained FIRST: operation unchanged=%v attempt unchanged=%v",
			retainedOperationAfter == retainedOperationBefore, retainedAttemptAfter == retainedAttemptBefore)
	}
	if err := publicationGuardWriteWithTimeout(ctx, db, insertSource, newAssociationID, trackID, newVariantID); err != nil {
		t.Fatalf("association insert remained blocked after admission commit: %v", err)
	}
}
