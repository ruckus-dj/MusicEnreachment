//go:build integration

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	integrationtools "github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
	"go.senan.xyz/taglib"
)

func TestFirstPublicationPreviewConfirmationDeliveryPostgreSQL(t *testing.T) {
	for _, scenario := range []firstPublicationTemplateScenario{
		{name: "flat from matching receipt", template: "Track.{EXT}", expectedPath: "Track.flac", fromMatchingReceipt: true},
		{name: "default nested", defaultLayout: true},
		{
			name:           "custom nested",
			template:       "literal/shared/{ALBUM_NAME}/{TRACK_NAME}.{EXT}",
			expectedPath:   "literal/shared/preparation fixture/Published track.flac",
			recordingTitle: "Saved recording title",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			testPublicationSourceExecution(t, scenario)
		})
	}
}

type firstPublicationTemplateScenario struct {
	name                string
	template            string
	defaultLayout       bool
	expectedPath        string
	fromMatchingReceipt bool
	recordingTitle      string
}

func seedFirstPublicationMatchingReceipt(t *testing.T, ctx context.Context, db *bun.DB, releaseID uuid.UUID, positionID uuid.UUID, trackID uuid.UUID, variantID domain.MediaVariantID, workID uuid.UUID) *persistence.MatchingReceiptPublicationSource {
	t.Helper()
	groupID, requestID := uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO incoming_group(id,manual,revision) VALUES (?,true,'confirmed-first-publication')`, groupID).Exec(ctx); err != nil {
		t.Fatalf("seed confirmed incoming group: %v", err)
	}
	var associationID uuid.UUID
	if err := db.NewRaw(`UPDATE track_source SET selected=false WHERE track_id=? AND media_variant_id=? RETURNING id`, trackID, variantID).Scan(ctx, &associationID); err != nil {
		t.Fatalf("retain an unselected confirmed source: %v", err)
	}
	encoded, err := json.Marshal(struct {
		LocalReleaseID   uuid.UUID                             `json:"local_release_id"`
		ConfirmedSources []persistence.MatchingConfirmedSource `json:"confirmed_sources"`
	}{
		LocalReleaseID: releaseID,
		ConfirmedSources: []persistence.MatchingConfirmedSource{{
			FileMemberID: variantID, PositionID: positionID, TrackSourceID: associationID, MediaVariantID: variantID,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO local_matching_receipt(request_id,group_id,intent_hash,preview_digest,response)
		VALUES (?,?,?,?,?::jsonb)`, requestID, groupID, strings.Repeat("a", 64), strings.Repeat("b", 64), string(encoded)).Exec(ctx); err != nil {
		t.Fatalf("seed saved matching receipt: %v", err)
	}
	return &persistence.MatchingReceiptPublicationSource{
		Kind: persistence.MatchingReceiptKindLocal, RequestID: requestID, TrackSourceID: associationID,
	}
}

func seedCompetingFirstPublicationSource(t *testing.T, ctx context.Context, db *bun.DB, trackID, sourceWorkID uuid.UUID, root string, content []byte, mtime time.Time) {
	t.Helper()
	const relative = "competing.flac"
	content = append([]byte(nil), content...)
	content[len(content)-1] ^= 1
	native := filepath.Join(root, relative)
	if err := os.WriteFile(native, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(native, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	copiedProbe := uuid.New()
	variant, location, work := domain.MediaVariantID(sha256.Sum256(content)), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) SELECT ?,size_bytes,now(),'SHA-256' FROM source_analysis_work WHERE id=?`, []any{variant, sourceWorkID}},
			{`INSERT INTO media_probe_result (id,source_sha256,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count)
				SELECT ?,?,v.size_bytes,v.analysis_policy_version,v.ffprobe_version,v.ffprobe_json,v.observed_tags,v.inspected_at,v.applied_operation_id,v.audio_stream_count
				FROM media_probe_result v JOIN source_analysis_step i ON i.success_probe_result_id=v.id WHERE i.work_id=? AND i.step='probe'`, []any{copiedProbe, variant, sourceWorkID}},
			{`INSERT INTO source_location (id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
				SELECT ?,w.source_root_id,?,w.size_bytes,w.mtime,l.last_seen_scan_generation,'audio',?
				FROM source_analysis_work w JOIN source_location l ON l.id=w.current_location_id WHERE w.id=?`, []any{location, relative, variant, sourceWorkID}},
			{`INSERT INTO source_analysis_work (id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
				SELECT ?,?,source_root_id,configured_path,inventory_path,?,size_bytes,mtime,origin_scan_operation_id,? FROM source_analysis_work WHERE id=?`,
				[]any{work, location, relative, location, sourceWorkID}},
			{`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, []any{work, variant}},
			{`INSERT INTO source_analysis_step(work_id,step,state,success_probe_result_id,success_reuse_origin) VALUES (?,'probe','succeeded',?,'executed')`, []any{work, copiedProbe}},
			{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata) VALUES (?,?,?,true,true,'manual','{}'::jsonb)`, []any{uuid.New(), trackID, variant}},
		} {
			result, err := tx.NewRaw(stmt.query, stmt.args...).Exec(ctx)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return fmt.Errorf("expected one fixture row, got %d (error %v)", n, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed competing linked source: %v", err)
	}
}

type sourceEncoderTagFixture struct{}

// publicationDeliveryScenario lets lifecycle regressions drive more than one
// River delivery while reusing this integration fixture's real admission.
type publicationDeliveryScenario struct {
	beforeAdmission func(context.Context, *bun.DB, *persistence.SetupManagerRepository, uuid.UUID)
	// Override the fake media runner when the initial scoped FIRST needs to
	// produce a real prepared artifact for the scenario.
	preparationCommands PublicationCommandRunner
	// skipStagedPreparation preserves a fixture that deliberately repurposes the
	// admitted first-publication attempt as a serial matching recheck move.
	skipStagedPreparation bool
	run                   func(ctx, deliveryCtx context.Context, db *bun.DB, manager *persistence.SetupManagerRepository, executor *PublicationExecutor, operationID uuid.UUID, jobID int64, source, output, target string, original []byte)
}

func testPublicationSourceExecution(t *testing.T, confirmation ...any) {
	t.Helper()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	manager := persistence.NewSetupManagerRepository(db)

	sourceRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sourceFile := filepath.Join(sourceRoot, "track.flac")
	var encoderTags map[string][]string
	for _, option := range confirmation {
		if _, enabled := option.(sourceEncoderTagFixture); enabled {
			encoderTags = map[string][]string{
				taglib.EncodedBy:  {"fixture source encoder"},
				taglib.Encoding:   {"fixture encoder version"},
				"ENCODERSETTINGS": {"fixture parameters"},
			}
		}
	}
	sourceBytes, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	sourceBytes, err = flacFixtureWithoutPictures(sourceBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourceFile, sourceBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if encoderTags != nil {
		if err := taglib.WriteTags(sourceFile, encoderTags, taglib.Clear); err != nil {
			t.Fatalf("write source encoder descriptions: %v", err)
		}
	}
	oldMTime := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(sourceFile, oldMTime, oldMTime); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	oldMTime = info.ModTime().UTC().Truncate(time.Microsecond)

	positionID, releaseID, trackID := uuid.New(), uuid.New(), uuid.New()
	artistID, recordingID := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		statements := []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_release(id,title) VALUES (?,'preparation fixture')`, []any{releaseID}},
			{`INSERT INTO local_track(id,title) VALUES (?,'preparation fixture')`, []any{trackID}},
			{`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, []any{artistID}},
			{`INSERT INTO local_recording(id,title) VALUES (?,'Published track')`, []any{recordingID}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,recording_id,position) VALUES (?,?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{positionID, releaseID, trackID, recordingID}},
			{`INSERT INTO release_artist(release_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'Artist','')`, []any{releaseID, artistID}},
			{`INSERT INTO recording_artist(recording_id,position,artist_id,name,name_join_phrase) VALUES (?,?,?,'Artist','')`, []any{recordingID, 0, artistID}},
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed publication library fixture: %v", err)
	}
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	sourceBytes, err = os.ReadFile(sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	rootID, locationID, workID, variantID := uuid.New(), uuid.New(), uuid.New(), domain.MediaVariantID(sha256.Sum256(sourceBytes))
	probeID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO source_root(id,configured_path,display_name,scan_generation,inventory_path,processing_mode,status) VALUES (?,?, 'Source',1,?,'in_place','available')`, rootID, sourceRoot, sourceRoot); err != nil {
		t.Fatal(err)
	}
	scanOperationID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,'scan_source','succeeded','succeeded','{}'::jsonb,now())`, scanOperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,?,now(),'SHA-256')`, variantID, info.Size()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO media_probe_result(source_sha256,id,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count) VALUES (?,?,?,1,'ffprobe 1','{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2,"channel_layout":"stereo","sample_rate":"48000","bits_per_raw_sample":"24"}]}'::jsonb,'{}'::jsonb,?,?,1)`, variantID, probeID, info.Size(), oldMTime, scanOperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id) VALUES (?,?, 'track.flac',?,?,1,'audio',?)`, locationID, rootID, info.Size(), oldMTime, variantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id) VALUES (?,?, ?,?,?,'track.flac',?,?,?,?)`, workID, locationID, rootID, sourceRoot, sourceRoot, info.Size(), oldMTime, scanOperationID, locationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, workID, variantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_step(work_id,step,state,success_probe_result_id,success_reuse_origin) VALUES (?,'probe','succeeded',?,'executed')`, workID, probeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata) VALUES (?,?,?,true,true,'manual','{}'::jsonb)`, uuid.New(), trackID, variantID); err != nil {
		t.Fatal(err)
	}
	if encoderTags != nil {
		metadataResultID := uuid.New()
		encodedTags, err := json.Marshal(encoderTags)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO media_metadata_result(source_sha256,id,observed_tags,provenance,properties,observed_at,winning_result_id,applied_operation_id) VALUES (?,?,?::jsonb,'{}'::jsonb,'{}'::jsonb,?,?,?)`,
			variantID, metadataResultID, string(encodedTags), oldMTime, metadataResultID, scanOperationID); err != nil {
			t.Fatalf("insert source encoder metadata result: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE track_source SET source_metadata_result_id=? WHERE track_id=? AND media_variant_id=?`, metadataResultID, trackID, variantID); err != nil {
			t.Fatalf("associate source encoder metadata: %v", err)
		}
	}
	installationID := uuid.New()
	output, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	toolsRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(toolsRoot, "ffmpeg", "1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("controlled command transport"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	verified := time.Now().UTC()
	versions := map[string]string{}
	for _, name := range integrationtools.ExpectedExecutables(integrationtools.PackageFFmpeg, runtime.GOOS) {
		versions[name] = strings.TrimSuffix(name, ".exe") + " version 1"
	}
	executableVersions, err := json.Marshal(versions)
	if err != nil {
		t.Fatal(err)
	}
	installation := &persistence.ToolInstallation{ID: installationID, PackageKind: "ffmpeg", PlatformGOOS: runtime.GOOS, PlatformGOARCH: runtime.GOARCH, SourceName: "fixture", ReleaseIdentity: "1", RelativePath: filepath.Join("ffmpeg", "1"), Version: "ffmpeg 1 + ffprobe 1", State: "ready", VerifiedAt: &verified, ArtifactIdentities: json.RawMessage(`{}`), ExecutableVerificationOutput: executableVersions}
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetToolsDirectory(ctx, toolsRoot, ""); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetOutputDirectory(ctx, output, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(output, "analysis"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := manager.CreateInstallation(ctx, installation); err != nil {
		t.Fatal(err)
	}

	target := "Track.flac"
	// Keep the existing namespace claim without staging a disposable operation.
	key := strings.ToLower(target)
	digest := sha256.Sum256([]byte(key))
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
		VALUES (?,?,?,?,?,'file',?)`, uuid.New(), epoch, digest[:], key, target, positionID); err != nil {
		t.Fatal(err)
	}
	expectedTitle := "Published track"
	expectedAuthorityMode := "automatic"
	if err := persistence.NewSettingsRepository(db).Set(ctx, settings.PublicationPathTemplateKey, "Track.{EXT}"); err != nil {
		t.Fatal(err)
	}
	if err := persistence.NewSettingsRepository(db).SetMany(ctx, map[string]string{
		settings.PublicationFormatKey:        "source",
		settings.ActiveFFmpegInstallationKey: installationID.String(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO track_artist(track_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'Artist','')`, trackID, artistID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE local_track SET metadata=jsonb_set(metadata,'{artist_credit_origin}','{"version":1,"kind":"recording_fallback"}'::jsonb,true) WHERE id=?`, trackID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE local_track SET title='Published track' WHERE id=?`, trackID); err != nil {
		t.Fatal(err)
	}
	publications := NewLibraryPublications(manager, registry, libraryPublicationTestInserter{}, integrationtools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH})
	for _, option := range confirmation {
		if run, ok := option.(func(*bun.DB, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, *LibraryPublications)); ok {
			run(db, releaseID, positionID, trackID, epoch, publications)
			return
		}
	}
	var templateScenario firstPublicationTemplateScenario
	for _, option := range confirmation {
		if scenario, ok := option.(firstPublicationTemplateScenario); ok {
			templateScenario = scenario
		}
	}
	if title := templateScenario.recordingTitle; title != "" {
		library := persistence.NewLibraryRepository(db)
		before, err := library.ReadMetadata(ctx, librarymetadata.ScopeRecording, uuid.Nil, recordingID)
		if err != nil {
			t.Fatal(err)
		}
		before.Envelope.Desired["title"] = librarymetadata.FieldValue{
			State: librarymetadata.StateValue, Value: title,
			Authority: librarymetadata.AuthorityManual, Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual},
		}
		saved, err := library.UpdateMetadata(ctx, librarymetadata.ScopeRecording, uuid.Nil, recordingID, before.Revision, before.Envelope, nil)
		if err != nil || saved.Revision != before.Revision+1 || saved.Envelope.Desired["title"].Value != title {
			t.Fatalf("save recording title: revision %d, %v", saved.Revision, err)
		}
		expectedTitle = title
	}
	if templateScenario.defaultLayout {
		if err := persistence.NewSettingsRepository(db).Set(ctx, settings.PublicationPathTemplateKey, publication.DefaultTemplate); err != nil {
			t.Fatal(err)
		}
	} else if templateScenario.template != "" {
		if err := persistence.NewSettingsRepository(db).Set(ctx, settings.PublicationPathTemplateKey, templateScenario.template); err != nil {
			t.Fatal(err)
		}
	}
	for _, option := range confirmation {
		if scenario, ok := option.(publicationDeliveryScenario); ok && scenario.beforeAdmission != nil {
			scenario.beforeAdmission(ctx, db, manager, releaseID)
		}
	}
	var receipt *persistence.MatchingReceiptPublicationSource
	var preview FirstPublicationPreview
	if templateScenario.fromMatchingReceipt {
		receipt = seedFirstPublicationMatchingReceipt(t, ctx, db, releaseID, positionID, trackID, variantID, workID)
		seedCompetingFirstPublicationSource(t, ctx, db, trackID, workID, sourceRoot, sourceBytes, oldMTime)
		snapshot, readErr := manager.ReadLibraryFirstPublicationContext(ctx, releaseID, positionID)
		if readErr != nil || snapshot == nil || len(snapshot.Sources) != 2 {
			t.Fatalf("both linked sources must be eligible for preview: %+v, %v", snapshot, readErr)
		}
		preview, err = publications.PreviewFirstFromMatchingReceipt(ctx, releaseID, positionID, *receipt, nil)
		expectedAuthorityMode = "manual"
	} else {
		preview, err = publications.PreviewFirst(ctx, releaseID, positionID)
	}
	if err != nil || len(preview.Blockers) != 0 || preview.SelectedSource == nil {
		t.Fatalf("first publication preview = %+v, %v", preview, err)
	}
	if preview.Current != nil || !slices.Equal(preview.DesiredTags.Tags["TITLE"], []string{expectedTitle}) {
		t.Fatalf("first publication preview: current = %+v, TITLE = %q", preview.Current, preview.DesiredTags.Tags["TITLE"])
	}
	var sourceChoice *FirstPublicationSourceChoice
	if receipt != nil {
		if preview.SelectedSource.AssociationID != receipt.TrackSourceID || len(preview.SourceCandidates) != 1 ||
			preview.SourceCandidates[0].AssociationID != receipt.TrackSourceID {
			t.Fatalf("receipt preview exposed an unrelated association: %+v", preview.SourceCandidates)
		}
		sourceChoice = &FirstPublicationSourceChoice{
			LocationID:     preview.SelectedSource.LocationID,
			MediaVariantID: preview.SelectedSource.MediaVariantID,
			StreamIndex:    preview.SelectedSource.StreamIndex,
		}
		substitute := *receipt
		substitute.RequestID = uuid.New()
		copied, err := db.NewRaw(`INSERT INTO local_matching_receipt(request_id,group_id,intent_hash,preview_digest,response)
			SELECT ?,group_id,intent_hash,preview_digest,response FROM local_matching_receipt WHERE request_id=?`,
			substitute.RequestID, receipt.RequestID).Exec(ctx)
		if err != nil {
			t.Fatalf("seed a second valid receipt: %v", err)
		}
		if n, err := copied.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("copied %d receipts, err=%v; want one", n, err)
		}
		other, err := publications.PreviewFirstFromMatchingReceipt(ctx, releaseID, positionID, substitute, nil)
		if err != nil || len(other.Blockers) != 0 || other.ContextDigest == preview.ContextDigest {
			t.Fatalf("a second valid receipt must produce a distinct preview digest: %+v, %v", other, err)
		}
		if _, err := publications.AdmitFirst(ctx, releaseID, positionID, FirstPublicationConfirmation{
			PreviewDigest: preview.ContextDigest, ExpectedEpoch: epoch, SourceChoice: sourceChoice, Receipt: &substitute,
		}); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			t.Fatalf("admit a substituted receipt with the original digest: %v; want conflict", err)
		}
	}
	if templateScenario.defaultLayout {
		if len(preview.PathComponents) != 4 {
			t.Fatalf("default-layout preview components = %#v, want 4", preview.PathComponents)
		}
		target = strings.Join(preview.PathComponents, "/")
	} else if templateScenario.expectedPath != "" {
		if got, want := strings.Join(preview.PathComponents, "/"), templateScenario.expectedPath; got != want {
			t.Fatalf("custom nested preview path = %q, want %q", got, want)
		}
		target = strings.Join(preview.PathComponents, "/")
	}
	operationID, err := publications.AdmitFirst(ctx, releaseID, positionID, FirstPublicationConfirmation{
		PreviewDigest: preview.ContextDigest, ExpectedEpoch: epoch, SourceChoice: sourceChoice, Receipt: receipt,
	})
	if err != nil {
		t.Fatalf("confirm first publication: %v", err)
	}
	attempt, err := manager.ReadPublicationAttempt(ctx, operationID)
	if err != nil || attempt == nil {
		t.Fatalf("read admitted attempt = %+v, %v", attempt, err)
	}
	candidateID := attempt.CandidateGeneration
	op, err := manager.GetOperation(ctx, operationID)
	if err != nil || op.RiverJobID == nil {
		t.Fatalf("read admitted operation = %+v, %v", op, err)
	}
	riverJobID := *op.RiverJobID

	var commands PublicationCommandRunner = audioDeliveryTestCommands{}
	skipStagedPreparation := false
	for _, option := range confirmation {
		if scenario, ok := option.(publicationDeliveryScenario); ok {
			skipStagedPreparation = scenario.skipStagedPreparation
			if scenario.preparationCommands != nil {
				commands = scenario.preparationCommands
			}
		}
	}
	executor := NewPublicationExecutor(manager, registry, integrationtools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), commands).WithPreparedCandidateInserter(libraryPublicationTestInserter{})
	riverJobID, deliveryCtx := startPreparedPublicationFixture(t, ctx, db, manager, registry, executor, operationID, riverJobID, skipStagedPreparation)
	for _, option := range confirmation {
		if scenario, ok := option.(publicationDeliveryScenario); ok {
			scenario.run(ctx, deliveryCtx, db, manager, executor, operationID, riverJobID, sourceFile, output, target, sourceBytes)
			return
		}
	}
	err = executor.ExecutePublicationDelivery(deliveryCtx, operationID, riverJobID, 1)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := (metadata.Reader{}).Read(ctx, filepath.Join(output, filepath.FromSlash(target)), metadata.ReadRequest{CoverInspection: true})
	if err != nil || !slices.Equal(capture.Tags["TITLE"], []string{expectedTitle}) {
		t.Fatalf("published metadata = %#v, %v", capture.Tags, err)
	}
	var current persistence.TrackPublication
	if err := db.NewSelect().Model(&current).Where("position_id=?", positionID).Scan(ctx); err != nil || current.Generation != candidateID {
		t.Fatalf("current generation: %v", err)
	}
	authority, authorityErr := manager.ReadPositionSourceAuthority(ctx, positionID)
	if authorityErr != nil || authority == nil || authority.Mode != expectedAuthorityMode || authority.PublicationGeneration != current.Generation || authority.PublicationEpoch != current.Epoch {
		t.Fatalf("committed %s source authority = %+v, %v", expectedAuthorityMode, authority, authorityErr)
	}
	for _, table := range []string{"track_publication_attempt", "publication_execution_claim", "publication_source_hold", "operation_tool_read_hold"} {
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM `+table+` WHERE operation_id=?`, operationID).Scan(ctx, &count); err != nil || count != 0 {
			t.Fatalf("retained %s = %d, %v", table, count, err)
		}
	}
	op, err = manager.GetOperation(ctx, operationID)
	if err != nil || op.State != "succeeded" {
		t.Fatalf("publication operation = %+v, %v", op, err)
	}
	actualSource, err := os.ReadFile(sourceFile)
	if err != nil || !bytes.Equal(actualSource, sourceBytes) {
		t.Fatal("source changed during publication")
	}
}

// This transport exercises dispatch/settlement with real FLAC bytes, not codec
// or executable compatibility. All metadata and filesystem readback stay native.
type audioDeliveryTestCommands struct{}

func (commands audioDeliveryTestCommands) Run(ctx context.Context, executable string, args ...string) (PublicationCommandResult, error) {
	result := PublicationCommandResult{QuiescenceEstablished: true}
	if len(args) == 1 && args[0] == "-version" {
		return result, errors.New("publication must not run a ready tool's version check")
	}
	if filepath.Base(strings.TrimSuffix(executable, ".exe")) == "ffprobe" {
		if len(args) != 7 || args[0] != "-v" || args[1] != "error" || args[2] != "-show_entries" || args[3] != "format=duration" || args[4] != "-of" || args[5] != "json" {
			return result, fmt.Errorf("unexpected ffprobe test command: %v", args)
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		// eg.flac is the real one-second fixture; preserve ffprobe's exact
		// fractional-duration JSON representation for retry lookup inputs.
		result.Output = []byte(`{"format":{"duration":"1.000000"}}`)
		return result, nil
	}
	var input string
	for i, arg := range args {
		if arg == "-i" && i+1 < len(args) {
			input = args[i+1]
		}
	}
	if input == "" || len(args) == 0 {
		return result, fmt.Errorf("unexpected audio test command: %v", args)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	contents, err := os.ReadFile(input)
	if err != nil {
		return result, err
	}
	file, err := os.OpenFile(args[len(args)-1], os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return result, err
	}
	_, writeErr := file.Write(contents)
	return result, errors.Join(writeErr, file.Close())
}

func (audioDeliveryTestCommands) RunFile(_ context.Context, request integrationtools.FileCommandRequest) (PublicationCommandResult, error) {
	if request.Input == nil {
		return PublicationCommandResult{QuiescenceEstablished: true}, errors.New("missing borrowed audio input")
	}
	return PublicationCommandResult{QuiescenceEstablished: true, Output: []byte(`{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2,"channel_layout":"stereo","sample_rate":"48000","bits_per_raw_sample":"24"}]}`)}, nil
}
