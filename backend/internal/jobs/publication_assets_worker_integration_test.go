//go:build integration

package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type blockedPublicationLyrics struct {
	started chan lrclib.Metadata
	release chan struct{}
}

func (lookup blockedPublicationLyrics) Lookup(ctx context.Context, metadata lrclib.Metadata) (lrclib.LookupResult, error) {
	select {
	case lookup.started <- metadata:
	case <-ctx.Done():
		return lrclib.LookupResult{}, ctx.Err()
	}
	select {
	case <-lookup.release:
		return lrclib.LookupResult{Found: true, Lyrics: "[00:01.00] prepared ahead"}, nil
	case <-ctx.Done():
		return lrclib.LookupResult{}, ctx.Err()
	}
}

type stagedPublicationExecutor struct {
	prepared  chan<- uuid.UUID
	installed chan<- uuid.UUID
}

func (executor stagedPublicationExecutor) ExecutePublicationDelivery(ctx context.Context, id uuid.UUID, _ int64, _ int) error {
	select {
	case executor.installed <- id:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (executor stagedPublicationExecutor) ExecutePublicationPreparationDelivery(ctx context.Context, id uuid.UUID, _ int64, _ int) error {
	select {
	case executor.prepared <- id:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestPublicationAssetWaitDoesNotOccupyPublicationQueuePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repository := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	slot := &analysisDispatchRiverSlot{}
	lookup := blockedPublicationLyrics{started: make(chan lrclib.Metadata, 1), release: make(chan struct{})}
	preparer := service.NewPublicationAssetPreparer(repository, slot,
		service.NewPublicationLyricsResolver(registry, lookup), registry, tools.Platform{}, nil)
	prepared := make(chan uuid.UUID, 2)
	installed := make(chan uuid.UUID, 2)
	installation := NewPublicationWorker(stagedPublicationExecutor{prepared: prepared, installed: installed}, nil)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewPublicationAssetWorker(preparer, nil))
		river.AddWorker(workers, installation)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	slot.RiverInserter = client
	operationID := uuid.New()
	job, err := client.Insert(ctx, publication.AssetsArgs{OperationID: operationID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	seedWaitingPublicationAsset(t, ctx, db, registry, operationID, job.Job.ID)
	lostID := job.Job.ID
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, lostID); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverMissingPublicationDeliveries(ctx, lostID, client); err != nil {
		t.Fatal(err)
	}
	operation, err := repository.GetOperation(ctx, operationID)
	if err != nil || operation.RiverJobID == nil || *operation.RiverJobID == lostID {
		t.Fatalf("restore publication asset preflight: %+v, %v", operation, err)
	}
	job.Job.ID = *operation.RiverJobID
	events, unsubscribe := client.Subscribe(river.EventKindJobFailed, river.EventKindJobCompleted)
	defer unsubscribe()
	if err := client.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	unblock := sync.OnceFunc(func() { close(lookup.release) })
	defer unblock()
	select {
	case metadata := <-lookup.started:
		if metadata.Artist != "Pinned artist" || metadata.Title != "Pinned title" || metadata.Album != "" || metadata.Duration != 12.25 {
			t.Fatalf("lookup did not use frozen tags and measured duration: %+v", metadata)
		}
	case event := <-events:
		t.Fatalf("asset delivery returned before querying LRCLIB: %s, %+v", event.Kind, event.Job.Errors)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var jobCount int
	countJobs := func(queue string) int {
		t.Helper()
		if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE queue=? AND args->>'operation_id'=?`,
			queue, operationID.String()).Scan(ctx, &jobCount); err != nil {
			t.Fatal(err)
		}
		return jobCount
	}
	if count := countJobs(publication.Queue) + countJobs(publication.PreparationQueue); count != 0 {
		t.Fatalf("publication jobs while lyrics are pending = %d; want 0", count)
	}
	// A new measured duration invalidates the in-flight lookup, while the
	// matching move retains its admitted tags.
	if _, err := db.ExecContext(ctx, `UPDATE media_probe_result SET ffprobe_json='{"format":{"duration":"13.5"}}'
		WHERE id=(SELECT step.success_probe_result_id FROM publication_source_hold h
			JOIN source_analysis_step step ON step.work_id=h.work_id AND step.step='probe' WHERE h.operation_id=?)`, operationID); err != nil {
		t.Fatal(err)
	}
	unrelated := uuid.New()
	if _, err := client.Insert(ctx, publication.TrackArgs{OperationID: unrelated}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-installed:
		if id != unrelated {
			t.Fatalf("publication started for %s before assets were ready", id)
		}
	case <-ctx.Done():
		t.Fatalf("unrelated publication could not use its idle slot: %v", ctx.Err())
	}
	unblock()
	select {
	case metadata := <-lookup.started:
		if metadata.Title != "Pinned title" || metadata.Duration != 13.5 {
			t.Fatalf("retry reused stale lookup metadata: %+v", metadata)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case id := <-prepared:
		if id != operationID {
			t.Fatalf("preparation after asset handoff = %s; want %s", id, operationID)
		}
	case <-ctx.Done():
		t.Fatalf("prepared publication was not dispatched: %v", ctx.Err())
	}
	if count := countJobs(publication.PreparationQueue); count != 1 {
		t.Fatalf("preparation jobs after handoff = %d; want one", count)
	}
	if count := countJobs(publication.Queue); count != 0 {
		t.Fatalf("install jobs after handoff = %d; want none before the candidate exists", count)
	}
	if err := preparer.PreparePublicationAssets(ctx, operationID, job.Job.ID, 1); err != nil {
		t.Fatalf("redeliver obsolete asset job: %v", err)
	}
	receipt, err := repository.ReadPublicationAttempt(ctx, operationID)
	if err != nil || receipt == nil || receipt.PreparedLyrics == nil || receipt.PreparedLyrics.Source != "lrclib" ||
		receipt.PreparedLyrics.Lyrics != "[00:01.00] prepared ahead" || countJobs(publication.PreparationQueue) != 1 || countJobs(publication.Queue) != 0 {
		t.Fatalf("expected one preparation delivery using exact prepared lyrics: %+v, %v", receipt, err)
	}
}

func seedWaitingPublicationAsset(t *testing.T, ctx context.Context, db *bun.DB, registry *settings.Registry, operationID uuid.UUID, jobID int64) {
	t.Helper()
	inventory := persistence.NewSourceInventoryRepository(db)
	dir := t.TempDir()
	writeScanDispatchFile(t, filepath.Join(dir, "track.flac"), "audio bytes")
	root, err := service.NewSourceRoots(inventory, registry).Create(ctx, "Fixture", dir, service.SourceProcessingModeInPlace)
	if err != nil {
		t.Fatal(err)
	}
	location := registerAnalysisDispatchLocation(t, ctx, db, root, "track.flac", 1)
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	workID, variantID, scanID, metadataID := uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte("audio bytes"))), uuid.New(), uuid.New()
	probeID := uuid.New()
	releaseID, trackID, positionID, candidateID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	artistID, recordingID := uuid.New(), uuid.New()
	installationID := uuid.New()
	duration, lossless, channels := 12.25, true, 2
	inputs, err := json.Marshal(persistence.PublicationInputs{
		Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
		IntentKind: "audio", InitialLyrics: &persistence.PublicationInitialLyricsInput{ExpectedMetadataRevision: 1}, Format: publication.AudioFormatSource,
		DesiredTags: map[string][]string{"TITLE": {"Pinned title"}, "ARTIST": {"Pinned artist"}, "ALBUM": {}},
		Tools: []persistence.SourceAnalysisToolSelection{
			{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: "ffmpeg/1", Executable: "ffmpeg", Version: "1", VersionBanner: "ffmpeg version 1"},
			{PackageKind: "ffmpeg", InstallationID: installationID, RelativePath: "ffmpeg/1", Executable: "ffprobe", Version: "1", VersionBanner: "ffprobe version 1"},
		},
		Audio: &persistence.PublicationAudioInput{
			WorkID: workID, RootID: root.ID, LocationID: location.ID, MediaVariantID: variantID, ProbeResultID: probeID,
			ConfiguredRootPath: root.ConfiguredPath, InventoryRootPath: root.ConfiguredPath, RelativePath: location.RelativePath,
			SizeBytes: location.SizeBytes, MTime: location.Mtime.UTC(), AnalysisPolicyVersion: 1, FFProbeVersion: "1",
			AudioFacts: persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels,
				Container: publication.AudioContainerFLAC, SupportedSourceContainer: true},
			AnalysedMetadata: &persistence.PublicationAnalysedMetadata{
				Tags:            map[string][]string{"TITLE": {"Old title"}, "ARTIST": {"Artist"}, "ALBUM": {"Album"}},
				DurationSeconds: &duration, MetadataResultID: uuid.New(), WinningResultID: uuid.New(),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := persistence.DecodePublicationInputs(inputs); err != nil {
		t.Fatalf("invalid frozen asset test inputs: %v", err)
	}
	statements := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO local_release(id,title) VALUES (?,'Fixture')`, []any{releaseID}},
		{`INSERT INTO local_track(id,title) VALUES (?,'Fixture')`, []any{trackID}},
		{`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, []any{artistID}},
		{`INSERT INTO local_recording(id,title) VALUES (?,'Fixture')`, []any{recordingID}},
		{`INSERT INTO release_artist(release_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'Artist','')`, []any{releaseID, artistID}},
		{`INSERT INTO recording_artist(recording_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'Artist','')`, []any{recordingID, artistID}},
		{`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,recording_id,position) VALUES (?,?,?,?,0) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, []any{positionID, releaseID, trackID, recordingID}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,'scan_source','succeeded','succeeded','{}',now())`, []any{scanID}},
		{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,?,now(),'SHA-256')`, []any{variantID, location.SizeBytes}},
		{`INSERT INTO media_probe_result(source_sha256,id,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count)
			VALUES (?,?,?,1,'1','{"format":{"duration":"12.25"}}','{}',now(),?,1)`, []any{variantID, probeID, location.SizeBytes, scanID}},
		{`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, []any{workID, location.ID, root.ID, root.ConfiguredPath, root.ConfiguredPath, location.RelativePath, location.SizeBytes, location.Mtime, scanID, location.ID}},
		{`INSERT INTO media_metadata_result(id,observed_tags,provenance,observed_at,winning_result_id,applied_operation_id)
			VALUES (?,'{"TITLE":["Title"],"ARTIST":["Artist"],"ALBUM":["Album"]}','{}',now(),?,?)`, []any{metadataID, metadataID, scanID}},
		{`INSERT INTO source_analysis_step(work_id,step,state,success_reuse_origin,success_metadata_result_id)
			VALUES (?,'metadata','succeeded','executed',?)`, []any{workID, metadataID}},
		{`INSERT INTO source_analysis_step(work_id,step,state,success_reuse_origin,success_probe_result_id)
			VALUES (?,'probe','succeeded','executed',?)`, []any{workID, probeID}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,finished_at)
			VALUES (?,'publish_track_v1','succeeded','queued',jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'),1,?,now())`,
			[]any{operationID, positionID, epoch, jobID}},
		{`INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			VALUES (?,?,?,?,'audio','queued',?::jsonb,'{"version":1,"nodes":[]}')`, []any{operationID, positionID, epoch, candidateID, string(inputs)}},
		{`UPDATE operation SET state='queued',finished_at=NULL WHERE id=?`, []any{operationID}},
		{`INSERT INTO publication_source_hold(operation_id,application_attempt,river_job_id,epoch,hold_uuid,source_root_id,source_location_id,work_id,media_variant_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
			VALUES (?,1,?,?,?,?,?,?,?,?,?,?,?,?)`, []any{operationID, jobID, epoch, uuid.New(), root.ID, location.ID, workID, variantID, root.ConfiguredPath, root.ConfiguredPath, location.RelativePath, location.SizeBytes, location.Mtime}},
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for i, step := range statements {
			if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
				return fmt.Errorf("seed asset operation step %d: %w", i, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
