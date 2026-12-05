//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun"
)

// This exercises the actual first-admission callback while its SHARE table
// guards are held. A previously absent track_source association and provider
// source entity must not be inserted until admission commits.
func TestFirstPublicationAdmissionGuardsPhantomTrackSourcePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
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
			{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{positionID, releaseID, trackID}},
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
	newTrackID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'phantom association target')`, newTrackID); err != nil {
		t.Fatal(err)
	}
	request := PublicationAdmission{PositionID: positionID, ExpectedReleaseID: releaseID, ExpectedEpoch: epoch, CandidateGeneration: uuid.New(), IntentKind: "audio", ToolsReadRequired: true, Tools: tools, Source: &PublicationSourceSelection{RootID: rootID, LocationID: locationID, WorkID: workID, MediaVariantID: variantID, ConfiguredPath: rootPath, InventoryPath: rootPath, RelativePath: "track.flac", SizeBytes: 42, MTime: now, HoldUUID: uuid.New()}, FrozenInputs: frozen, NamespaceManifest: []PublicationNamespaceNode{{CanonicalKey: "root", RelativePath: "root", NodeKind: "dir", DirectoryScope: "root"}, {CanonicalKey: "root/provisional.flac", RelativePath: "root/provisional.flac", NodeKind: "file"}}}
	artistID, musicBrainzID, musicBrainzSourceID := uuid.New(), uuid.New(), uuid.New()
	for _, row := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','discography-config')`, nil},
		{`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, []any{musicBrainzID}},
		{`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,'musicbrainz','https://musicbrainz.test','discography-config')`, []any{musicBrainzSourceID, musicBrainzID}},
	} {
		if _, err := db.ExecContext(ctx, row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	plannerReached := errors.New("planner reached")
	discographyAdmission := FirstPublicationAdmission{
		PublicationAdmission:  request,
		PreviewDigest:         "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DiscographyArtistMBID: artistID.String(),
		PrepareFirst: func(context.Context, FirstPublicationAdmissionSnapshot, PublicationAdmission) ([]PublicationNamespaceNode, error) {
			return nil, plannerReached
		},
	}
	if _, err := repo.AdmitFirstPublicationFromPreview(ctx, discographyAdmission, new(publicationAdmissionInserter)); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("missing discography manual admission: got %v, want conflict", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at) VALUES (?,?,'discography-config',?,0,now(),'[]','[]',1,now())`, musicBrainzSourceID, musicBrainzID, artistID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AdmitFirstPublicationFromPreview(ctx, discographyAdmission, new(publicationAdmissionInserter)); !errors.Is(err, plannerReached) {
		t.Fatalf("verified empty manual admission: got %v, want planner reached", err)
	}
	entered := make(chan struct{})
	writerDone := make(chan error, 1)
	writerStarted := make(chan struct{})
	providerWriterPID := make(chan int, 1)
	providerWriterDone := make(chan error, 1)
	finished := false
	first := FirstPublicationAdmission{PublicationAdmission: request, PreviewDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PrepareFirst: func(_ context.Context, _ FirstPublicationAdmissionSnapshot, _ PublicationAdmission) ([]PublicationNamespaceNode, error) {
		close(entered)
		go func() {
			close(writerStarted)
			_, e := db.ExecContext(ctx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata) VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), newTrackID, variantID)
			writerDone <- e
		}()
		go func() {
			e := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				var pid int
				if err := tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
					return err
				}
				providerWriterPID <- pid
				_, err := tx.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order) VALUES (?,?,'release','release-key',0,1)`, providerSourceID, providerID)
				return err
			})
			providerWriterDone <- e
		}()
		<-writerStarted
		select {
		case e := <-writerDone:
			t.Errorf("track_source insert escaped admission SHARE guard: %v", e)
			return nil, errors.New("phantom association was not blocked")
		case <-time.After(150 * time.Millisecond):
		}
		var pid int
		select {
		case pid = <-providerWriterPID:
		case err := <-providerWriterDone:
			if err != nil {
				return nil, fmt.Errorf("provider source writer exited before attempting insert: %w", err)
			}
			return nil, errors.New("provider source insert completed before admission committed")
		case <-time.After(5 * time.Second):
			return nil, errors.New("provider source writer did not start")
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			var waiting bool
			if err := db.NewRaw(`SELECT COALESCE((SELECT wait_event_type='Lock' FROM pg_stat_activity WHERE pid=?),false)`, pid).Scan(ctx, &waiting); err != nil {
				return nil, fmt.Errorf("inspect provider source writer wait: %w", err)
			}
			if waiting {
				break
			}
			select {
			case err := <-providerWriterDone:
				if err != nil {
					return nil, fmt.Errorf("provider source insert failed before admission committed: %w", err)
				}
				return nil, errors.New("provider source insert escaped admission SHARE guard")
			default:
			}
			if time.Now().After(deadline) {
				return nil, errors.New("provider source insert did not reach a lock wait")
			}
			time.Sleep(10 * time.Millisecond)
		}
		return []PublicationNamespaceNode{{CanonicalKey: "root", RelativePath: "root", NodeKind: "dir", DirectoryScope: "root"}, {CanonicalKey: "root/final.flac", RelativePath: "root/final.flac", NodeKind: "file"}}, nil
	}}
	if _, err := repo.AdmitFirstPublicationFromPreview(ctx, first, new(publicationAdmissionInserter)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-writerDone:
		if err != nil {
			t.Fatalf("writer failed after admission committed: %v", err)
		}
		finished = true
	case <-time.After(5 * time.Second):
		t.Fatal("blocked association insert did not resume after admission commit")
	}
	if !finished {
		t.Fatal("association insert did not complete")
	}
	select {
	case err := <-providerWriterDone:
		if err != nil {
			t.Fatalf("provider source insert failed after admission committed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked provider source insert did not resume after admission committed")
	}
}
