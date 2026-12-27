//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type pausedFirstInserter struct {
	publicationAdmissionInserter
	beforeReturn func(context.Context) error
}

func (i *pausedFirstInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	result, err := i.publicationAdmissionInserter.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, err
	}
	return result, i.beforeReturn(ctx)
}

// Pause the real write transaction after namespace reservation, not just the
// planner. Neither an FK check nor a binding writer may wait for admission.
func TestFirstPublicationAdmissionGuardsPhantomTrackSourcePostgreSQL(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"commit", "rollback", "template", "cover"} {
		t.Run(scenario, func(t *testing.T) { testPausedFirstAdmission(t, scenario) })
	}
}

func TestFirstPublicationNamespacePlanningRacePostgreSQL(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"exact path", "native alias"} {
		t.Run(scenario, func(t *testing.T) { testPausedFirstAdmission(t, scenario) })
	}
}

func testPausedFirstAdmission(t *testing.T, scenario string) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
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
	rootID, locationID, workID, variantID, scanID := uuid.New(), uuid.New(), uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), uuid.New()
	probeID := uuid.New()
	seed := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO source_root(id,configured_path,display_name,scan_generation,inventory_path,processing_mode,status) VALUES (?,?, 'Source',1,?,'in_place','available')`, []any{rootID, rootPath, rootPath}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,'scan_source','succeeded','succeeded','{}'::jsonb,now())`, []any{scanID}},
		{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,?,now(),'SHA-256')`, []any{variantID, 42}},
		{`INSERT INTO media_probe_result(source_sha256,id,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count) VALUES (?,?,42,1,'ffprobe 1','{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2}]}','{}'::jsonb,?,?,1)`, []any{variantID, probeID, now, scanID}},
		{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata) VALUES (?,?,?,true,true,'manual','{}'::jsonb)`, []any{uuid.New(), trackID, variantID}},
	}
	for _, row := range seed {
		if _, err := db.ExecContext(ctx, row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	addCopy := func(location, work uuid.UUID, path string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `WITH location AS (
			INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			VALUES (?,?,?,42,?,1,'audio',?) RETURNING *
		), work AS (
			INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
			SELECT ?,id,source_root_id,?,?,relative_path,size_bytes,mtime,?,id FROM location RETURNING id
		), linked AS (
			INSERT INTO source_work_variant_identity(work_id,media_variant_id) SELECT id,? FROM work
		) INSERT INTO source_analysis_step(work_id,step,state,success_probe_result_id,success_reuse_origin)
			SELECT id,'probe','succeeded',?,'executed' FROM work`, location, rootID, path, now, variantID,
			work, rootPath, rootPath, scanID, variantID, probeID); err != nil {
			t.Fatal(err)
		}
	}
	addCopy(locationID, workID, "track.flac")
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
	input := PublicationInputs{Version: PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion, IntentKind: "audio", InitialLyrics: &PublicationInitialLyricsInput{ExpectedMetadataRevision: 0}, Audio: &PublicationAudioInput{WorkID: workID, RootID: rootID, LocationID: locationID, MediaVariantID: variantID, ProbeResultID: probeID, ConfiguredRootPath: rootPath, InventoryRootPath: rootPath, RelativePath: "track.flac", SizeBytes: 42, MTime: now, AnalysisPolicyVersion: 1, FFProbeVersion: "ffprobe 1", AudioFacts: PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels, Container: publication.AudioContainerFLAC, SupportedSourceContainer: true}}, Format: publication.AudioFormatSource, DesiredTags: map[string][]string{"TITLE": {"Fixture"}}, Tools: tools}
	frozen, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	newVariantID := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,24,now(),'SHA-256')`, newVariantID); err != nil {
		t.Fatal(err)
	}
	request := PublicationAdmission{PositionID: positionID, ExpectedReleaseID: releaseID, ExpectedEpoch: epoch, CandidateGeneration: uuid.New(), IntentKind: "audio", ToolsReadRequired: true, Tools: tools, Source: &PublicationSourceSelection{RootID: rootID, LocationID: locationID, WorkID: workID, MediaVariantID: variantID, ConfiguredPath: rootPath, InventoryPath: rootPath, RelativePath: "track.flac", SizeBytes: 42, MTime: now, HoldUUID: uuid.New()}, FrozenInputs: frozen, NamespaceManifest: []PublicationNamespaceNode{{CanonicalKey: "root", RelativePath: "root", NodeKind: "dir", DirectoryScope: "root"}, {CanonicalKey: "root/provisional.flac", RelativePath: "root/provisional.flac", NodeKind: "file"}}}
	if scenario == "exact path" || scenario == "native alias" {
		testFirstPublicationNamespacePlanningRace(t, ctx, db, repo, request, scenario == "native alias")
		return
	}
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
	sibling := uuid.New()
	if scenario == "commit" {
		siblingTrack := uuid.New()
		if _, err := db.ExecContext(ctx, `WITH neighbor AS (
			INSERT INTO local_track(id,title) VALUES (?,'neighbor') RETURNING id
		), linked AS (
			INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
			SELECT ?,id,?,true,true,'manual','{}' FROM neighbor
		) INSERT INTO release_track(id,release_id,track_id,position) SELECT ?,?,id,1 FROM neighbor`,
			siblingTrack, uuid.New(), variantID, sibling, releaseID); err != nil {
			t.Fatal(err)
		}
	}
	injected := errors.New("roll back FIRST after independent writers committed")
	inserter := &pausedFirstInserter{beforeReturn: func(parent context.Context) error {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		conflict, err := mergeRepo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding)
		if err != nil {
			return fmt.Errorf("merge during admission: %w", err)
		}
		if conflict != "" {
			return fmt.Errorf("unexpected merge conflict: %s", conflict)
		}
		if _, err := trackSourceWrite(db, insertSource, newAssociationID, trackID, newVariantID).Exec(ctx); err != nil {
			return fmt.Errorf("insert association during admission: %w", err)
		}
		if err := publicationGuardWriteWithTimeout(ctx, db, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order)
			VALUES (?,?,'release','release-key',0,1)`, providerSourceID, providerID); err != nil {
			return fmt.Errorf("unrelated provider source insert failed: %w", err)
		}
		if scenario == "rollback" {
			return injected
		}
		// A second position of this release can use the same verified source
		// and tool without waiting for the first operation to commit.
		neighbor := request
		neighbor.PositionID, neighbor.CandidateGeneration = sibling, uuid.New()
		source := *request.Source
		source.HoldUUID = uuid.New()
		neighbor.Source = &source
		neighbor.NamespaceManifest = []PublicationNamespaceNode{{CanonicalKey: "neighbor.flac", RelativePath: "neighbor.flac", NodeKind: "file"}}
		if _, err := repo.AdmitPublication(ctx, neighbor, &publicationAdmissionInserter{}); err != nil {
			return fmt.Errorf("admit neighboring track: %w", err)
		}
		return nil
	}}
	first := FirstPublicationAdmission{PublicationAdmission: request, PreviewDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PrepareFirst: func(ctx context.Context, _ FirstPublicationAdmissionSnapshot, _ PublicationAdmission) ([]PublicationNamespaceNode, error) {
		switch scenario {
		case "template":
			if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
				VALUES ('publication_path_template','changed/{title}') ON CONFLICT(setting_name)
				DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
				return nil, err
			}
		case "cover":
			if _, err := db.ExecContext(ctx, `INSERT INTO release_publication_cover(release_id,revision)
				VALUES (?,2) ON CONFLICT(release_id) DO UPDATE SET revision=release_publication_cover.revision+1`, releaseID); err != nil {
				return nil, err
			}
		}
		return []PublicationNamespaceNode{{CanonicalKey: "root", RelativePath: "root", NodeKind: "dir", DirectoryScope: "root"}, {CanonicalKey: "root/final.flac", RelativePath: "root/final.flac", NodeKind: "file"}}, nil
	}}
	operationID, err := repo.AdmitFirstPublicationFromPreview(ctx, first, inserter)
	if scenario == "template" || scenario == "cover" {
		if !errors.Is(err, ErrPublicationAdmissionConflict) || inserter.id != 0 {
			t.Fatalf("changed %s did not invalidate planning before enqueue: job=%d err=%v", scenario, inserter.id, err)
		}
		return
	}
	if scenario == "rollback" {
		if !errors.Is(err, injected) {
			t.Fatalf("expected injected enqueue rollback, got %v", err)
		}
		var leaked bool
		if err := db.NewRaw(`SELECT EXISTS(SELECT FROM track_publication_attempt WHERE position_id=?
			UNION ALL SELECT FROM publication_owner_revision WHERE position_id=?
			UNION ALL SELECT FROM publication_namespace_reservation WHERE position_id=?
			UNION ALL SELECT FROM river_job WHERE id=?)`, positionID, positionID, positionID, inserter.id).Scan(ctx, &leaked); err != nil || leaked {
			t.Fatalf("rolled-back admission left ownership or work: leaked=%v err=%v", leaked, err)
		}
	} else if err != nil {
		t.Fatal(err)
	} else {
		var retained bool
		if err := db.NewRaw(`SELECT EXISTS(SELECT FROM track_publication_attempt a JOIN operation o ON o.id=a.operation_id
		WHERE a.position_id=? AND a.epoch=? AND a.candidate_generation=? AND a.operation_id=? AND a.frozen_inputs=?::jsonb
		AND a.phase='queued' AND o.state='queued' AND o.river_job_id=?)`, positionID, epoch, request.CandidateGeneration, operationID, string(frozen), inserter.id).Scan(ctx, &retained); err != nil || !retained {
			t.Fatalf("FIRST lost its frozen attempt or delivery: %v", err)
		}
	}
	// The merge committed before FIRST, so it could not see the attempt.
	// Its demand must survive admission without authorizing a first publish
	// of its own. Settlement makes it actionable when CURRENT appears.
	var requestedGeneration, dirtyGeneration, reconciledGeneration int64
	var requiresCurrent bool
	if err := db.NewRaw(`SELECT r.requested_generation,r.requires_current,d.generation,r.reconciled_generation
		FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d
		ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id AND d.scope='binding_change'
		WHERE r.output_epoch=? AND r.position_id=?`, epoch, positionID).
		Scan(ctx, &requestedGeneration, &requiresCurrent, &dirtyGeneration, &reconciledGeneration); err != nil ||
		requestedGeneration != 1 || dirtyGeneration != requestedGeneration || reconciledGeneration != 0 || !requiresCurrent {
		t.Fatalf("expected outstanding binding demand: generation=%d dirty=%d reconciled=%d requires_current=%v err=%v",
			requestedGeneration, dirtyGeneration, reconciledGeneration, requiresCurrent, err)
	}
	var linked bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT FROM track_source WHERE id=? AND track_id=? AND media_variant_id=?)`, newAssociationID, trackID, newVariantID).Scan(ctx, &linked); err != nil || !linked {
		t.Fatalf("concurrent association lost: %v", err)
	}
	if scenario != "commit" {
		return
	}
	// A borrowing position explicitly confirms the same association through
	// another copy. Only the original FIRST's selection marker is synthetic.
	copyLocation, copyWork, borrower := uuid.New(), uuid.New(), uuid.New()
	addCopy(copyLocation, copyWork, "copy.flac")
	var selected uuid.UUID
	var revision, lifecycle int64
	var version string
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := trackSourceWrite(tx, `UPDATE track_source SET decision_method='automatic',decision_origin='local_fallback'
			WHERE track_id=? AND selected`, trackID).Exec(ctx); err != nil {
			return err
		}
		if err := advancePublicationSourceLifecycle(ctx, tx, []uuid.UUID{locationID}, []uuid.UUID{workID}); err != nil {
			return err
		}
		return tx.NewRaw(`UPDATE track_publication_attempt a SET current_first_scope=jsonb_build_object(
			'association_id',s.id,'local_selection',jsonb_build_object('track_revision',m.revision,
				'source_version',s.xmin::text,'hold_id',h.hold_uuid,'owner_revision',o.revision))
			FROM track_source s JOIN manual_track_revision m ON m.track_id=s.track_id
			JOIN publication_source_hold h ON h.media_variant_id=s.media_variant_id
			JOIN publication_source_lifecycle w ON w.identity_kind='work' AND w.identity_id=h.work_id
			JOIN publication_owner_revision o ON o.position_id=?
			WHERE a.operation_id=? AND h.operation_id=a.operation_id AND s.track_id=? AND s.selected
			RETURNING s.id,m.revision,s.xmin::text,w.revision`, positionID, operationID, trackID).
			Scan(ctx, &selected, &revision, &version, &lifecycle)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO release_track(id,release_id,track_id,recording_id,position)
		SELECT ?,release_id,track_id,recording_id,2 FROM release_track WHERE id=?`, borrower, positionID); err != nil {
		t.Fatal(err)
	}
	snapshot, err := repo.ReadLibraryFirstPublicationContext(ctx, releaseID, borrower)
	if err != nil || snapshot == nil {
		t.Fatalf("read borrower: %v", err)
	}
	first.PositionID, first.CandidateGeneration = borrower, uuid.New()
	first.SourceSelection = &FirstPublicationSourceSelection{AssociationID: selected, Associations: snapshot.SourceAssociations}
	copySource := *first.Source
	copySource.LocationID, copySource.WorkID, copySource.RelativePath, copySource.HoldUUID = copyLocation, copyWork, "copy.flac", uuid.New()
	first.Source = &copySource
	input.Audio.LocationID, input.Audio.WorkID, input.Audio.RelativePath = copyLocation, copyWork, "copy.flac"
	input.SourceAuthorityMode = "manual"
	first.FrozenInputs = mustJSON(input)
	first.PrepareFirst = func(context.Context, FirstPublicationAdmissionSnapshot, PublicationAdmission) ([]PublicationNamespaceNode, error) {
		return []PublicationNamespaceNode{{CanonicalKey: "copy.flac", RelativePath: "copy.flac", NodeKind: "file"}}, nil
	}
	for pass := range 2 {
		manualID, err := repo.AdmitFirstPublicationFromPreview(ctx, first, &publicationAdmissionInserter{})
		if err != nil {
			t.Fatalf("manual FIRST pass %d: %v", pass, err)
		}
		var unchanged bool
		if err := db.NewRaw(`SELECT s.selected AND s.xmin::text=? AND m.revision=? AND w.revision=?
			AND a.current_first_scope#>>'{local_selection,source_version}'=s.xmin::text
			FROM track_source s JOIN manual_track_revision m ON m.track_id=s.track_id
			JOIN publication_source_lifecycle w ON w.identity_kind='work' AND w.identity_id=?
			JOIN track_publication_attempt a ON a.operation_id=? WHERE s.id=?`,
			version, revision, lifecycle+1, workID, operationID, selected).Scan(ctx, &unchanged); err != nil || !unchanged {
			t.Fatalf("manual FIRST pass %d must retire only the original work witness once: %v", pass, err)
		}
		if pass == 0 {
			if _, err := repo.AdmitFirstPublicationFromPreview(ctx, first, &publicationAdmissionInserter{}); !errors.Is(err, ErrPublicationAdmissionConflict) {
				t.Fatalf("expected occupied borrowing slot: %v", err)
			}
			// Free just the borrowing slot and path. Keep the original proof
			// so an identical successful command must recognize its consumption.
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				attempt := TrackPublicationAttempt{OperationID: manualID, Epoch: epoch, PositionID: borrower, CandidateGeneration: first.CandidateGeneration}
				if err := releasePublicationStartNamespace(ctx, tx, &attempt); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM publication_source_hold WHERE operation_id=?`, manualID); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `WITH released AS (
					DELETE FROM track_publication_attempt WHERE operation_id=? RETURNING position_id
				) `+advanceReleasedOwnersSQL, manualID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func testFirstPublicationNamespacePlanningRace(t *testing.T, ctx context.Context, db *bun.DB, repo *SetupManagerRepository, first PublicationAdmission, alias bool) {
	t.Helper()
	second := first
	second.ExpectedReleaseID, second.PositionID, second.CandidateGeneration = uuid.New(), uuid.New(), uuid.New()
	source := *first.Source
	source.HoldUUID = uuid.New()
	second.Source = &source
	track := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `WITH release AS (
			INSERT INTO local_release(id,title) VALUES (?,'neighbor release') RETURNING id
		), neighbor AS (
			INSERT INTO local_track(id,title) VALUES (?,'neighbor') RETURNING id
		), linked AS (
			INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
			SELECT ?,id,?,true,true,'manual','{}' FROM neighbor
		), position AS (
			INSERT INTO release_track(id,release_id,track_id,position)
			SELECT ?,release.id,neighbor.id,0 FROM release CROSS JOIN neighbor RETURNING release_id, medium
		) INSERT INTO release_medium(release_id,medium) SELECT release_id,medium FROM position`,
			second.ExpectedReleaseID, track, uuid.New(), source.MediaVariantID, second.PositionID); err != nil {
			return err
		}
		return seedRecordingCreditBaselineTx(ctx, tx, second.PositionID, track, "neighbor", "Namespace artist")
	}); err != nil {
		t.Fatal(err)
	}
	repo.SetPublicationMatchingScorer(func(IncomingGroupingCapture, PublicationProviderTagContext) (*float64, error) {
		return nil, nil
	})
	compare := func(_ context.Context, _, a, b string) (bool, error) { return strings.EqualFold(a, b), nil }
	ready, start := make(chan int, 2), make(chan struct{})
	requests := []PublicationAdmission{first, second}
	prepare := func(i int, race bool) FirstPublicationAdmission {
		return FirstPublicationAdmission{
			PublicationAdmission: requests[i],
			PreviewDigest:        strings.Repeat("a", 64),
			PrepareFirst: func(ctx context.Context, snapshot FirstPublicationAdmissionSnapshot, req PublicationAdmission) ([]PublicationNamespaceNode, error) {
				parent := "album"
				if alias && i == 1 {
					parent = "Album"
				}
				published := []string{"one.flac", "two.flac"}
				candidates := []publication.NamespaceCandidate{
					{RelativePath: parent, NodeKind: "directory", DirectoryScope: "album", PositionID: req.PositionID},
					{RelativePath: parent + "/" + published[i], NodeKind: "file", PositionID: req.PositionID},
				}
				var claims []publication.NamespaceClaim
				for _, claim := range snapshot.Claims {
					kind, scope := claim.NodeKind, ""
					if kind == "dir" {
						kind, scope = "directory", *claim.DirectoryScopeKey
					}
					claims = append(claims, publication.NamespaceClaim{
						CanonicalKey: claim.CanonicalKey, RelativePath: claim.RelativePath, NodeKind: kind,
						DirectoryScope: scope, OwnerPositionID: claim.OwnerPositionID,
					})
				}
				nodes, err := publication.PlanNativeNamespace(ctx, candidates, claims, compare)
				if err != nil {
					return nil, err
				}
				if race {
					if len(claims) != 0 {
						return nil, fmt.Errorf("initial planner saw %d claims, want none", len(claims))
					}
					ready <- i
					select {
					case <-start:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				manifest := make([]PublicationNamespaceNode, 0, len(nodes))
				for _, node := range nodes {
					kind := node.NodeKind
					if kind == "directory" {
						kind = "dir"
					}
					manifest = append(manifest, PublicationNamespaceNode{
						CanonicalKey: node.CanonicalKey, RelativePath: node.RelativePath, NodeKind: kind, DirectoryScope: node.DirectoryScope,
					})
				}
				return manifest, nil
			},
		}
	}
	type result struct {
		index int
		err   error
	}
	done := make(chan result, 2)
	for i := range requests {
		go func() {
			_, err := repo.AdmitFirstPublicationFromPreview(ctx, prepare(i, true), &publicationAdmissionInserter{})
			done <- result{i, err}
		}()
	}
	for range requests {
		select {
		case <-ready:
		case result := <-done:
			t.Fatalf("admission %d did not reach planning barrier: %v", result.index, result.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(start)
	loser, wins := -1, 0
	for range requests {
		select {
		case result := <-done:
			switch {
			case result.err == nil:
				wins++
			case errors.Is(result.err, ErrPublicationNamespaceChanged) && errors.Is(result.err, ErrPublicationAdmissionConflict):
				loser = result.index
			default:
				t.Fatalf("admission %d: %v", result.index, result.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if wins != 1 || loser < 0 {
		t.Fatalf("got %d committed admissions and stale loser %d", wins, loser)
	}
	var directoryID uuid.UUID
	if err := db.NewRaw(`SELECT id FROM publication_namespace_claim WHERE epoch=? AND node_kind='dir'`, first.ExpectedEpoch).
		Scan(ctx, &directoryID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AdmitFirstPublicationFromPreview(ctx, prepare(loser, false), &publicationAdmissionInserter{}); err != nil {
		t.Fatalf("retry with fresh namespace: %v", err)
	}
	var claims, shared, attempts int
	if err := db.NewRaw(`SELECT
		(SELECT count(*) FROM publication_namespace_claim WHERE epoch=?) AS claims,
		(SELECT count(*) FROM publication_namespace_reservation WHERE namespace_claim_id=?) AS shared,
		(SELECT count(*) FROM track_publication_attempt WHERE epoch=?) AS attempts`,
		first.ExpectedEpoch, directoryID, first.ExpectedEpoch).Scan(ctx, &claims, &shared, &attempts); err != nil {
		t.Fatal(err)
	}
	if claims != 3 || shared != 2 || attempts != 2 {
		t.Fatalf("retry did not reuse the winning directory: claims=%d shared=%d attempts=%d", claims, shared, attempts)
	}
}
