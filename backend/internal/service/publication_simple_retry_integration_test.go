//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	integrationtools "github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
	"runtime"
)

func TestPublicationRejectsChangedSourceAfterCandidatePreparationPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("unchanged baseline publishes", func(t *testing.T) {
		testPublicationSourceExecution(t)
	})
	for _, changed := range []string{"size", "mtime"} {
		t.Run(changed, func(t *testing.T) {
			scenario := publicationDeliveryScenario{
				run: func(ctx, deliveryCtx context.Context, db *bun.DB, manager *persistence.SetupManagerRepository, executor *PublicationExecutor, operationID uuid.UUID, riverJobID int64, sourceFile, output, target string, _ []byte) {
					// The harness has already prepared the staged candidate. The
					// installer must still recheck the held source and refuse to
					// adopt bytes that no longer match the frozen inventory facts.
					if err := mutatePublicationSourceForFreshnessTest(sourceFile, changed); err != nil {
						t.Fatal(err)
					}
					attempt, err := manager.ReadPublicationAttempt(ctx, operationID)
					if err != nil || attempt == nil {
						t.Fatalf("read rejected publication attempt = %+v, %v", attempt, err)
					}
					err = executor.ExecutePublicationDelivery(deliveryCtx, operationID, riverJobID, 1)
					if err == nil || !strings.Contains(err.Error(), "held publication source changed") {
						t.Fatalf("changed source delivery error = %v, want safe freshness rejection", err)
					}
					if _, err := os.Lstat(filepath.Join(output, filepath.FromSlash(target))); !os.IsNotExist(err) {
						t.Fatalf("changed-source publication was installed: %v", err)
					}
					var current persistence.TrackPublication
					err = db.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx)
					if !errors.Is(err, sql.ErrNoRows) {
						t.Fatalf("CURRENT after rejected source mutation = %+v, %v; want no row", current, err)
					}
				},
			}
			testPublicationSourceExecution(t, scenario)
		})
	}
}

// afterPublicationToolsResolved observes the resolver's final delivery fence.
// No native command is needed to place a deterministic fault at this boundary.
func afterPublicationToolsResolved(executor *PublicationExecutor, callback func()) {
	executor.repository = &publicationToolResolutionBoundary{
		publicationExecutorRepository: executor.repository,
		currentSourceRepublishStarter: executor.repository.(currentSourceRepublishStarter),
		publicationFileKeyReader:      executor.repository.(publicationFileKeyReader),
		callback:                      callback,
	}
}

type publicationToolResolutionBoundary struct {
	publicationExecutorRepository
	currentSourceRepublishStarter
	publicationFileKeyReader
	callback  func()
	readTools bool
}

func (b *publicationToolResolutionBoundary) PublicationToolsForDelivery(ctx context.Context, guard persistence.PublicationDeliveryGuard) ([]persistence.SourceAnalysisToolSelection, *persistence.ToolInstallation, string, bool, error) {
	selections, installation, root, valid, err := b.publicationExecutorRepository.PublicationToolsForDelivery(ctx, guard)
	b.readTools = valid && err == nil
	return selections, installation, root, valid, err
}

func (b *publicationToolResolutionBoundary) CheckPublicationDelivery(ctx context.Context, guard persistence.PublicationDeliveryGuard) (bool, error) {
	valid, err := b.publicationExecutorRepository.CheckPublicationDelivery(ctx, guard)
	if b.readTools && valid && err == nil && b.callback != nil {
		callback := b.callback
		b.callback = nil
		callback()
	}
	return valid, err
}

func mutatePublicationSourceForFreshnessTest(sourceFile, changed string) error {
	contents, err := os.ReadFile(sourceFile)
	if err != nil {
		return err
	}
	info, err := os.Stat(sourceFile)
	if err != nil {
		return err
	}
	if changed == "size" {
		contents = append(contents, '!')
	} else {
		contents[0] ^= 1
	}
	if err := os.WriteFile(sourceFile, contents, 0o600); err != nil {
		return err
	}
	modified := info.ModTime()
	if changed == "mtime" {
		modified = modified.Add(2 * time.Second)
	}
	return os.Chtimes(sourceFile, modified, modified)
}

func TestPublicationSimpleDeliveryRetriesSettlementAndAcknowledgesRedeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	testPublicationSourceExecution(t, publicationDeliveryScenario{run: func(ctx, deliveryCtx context.Context, db *bun.DB, manager *persistence.SetupManagerRepository, executor *PublicationExecutor, operationID uuid.UUID, riverJobID int64, sourceFile, output, target string, sourceBytes []byte) {
		writer := &countingPublicationMetadataWriter{delegate: metadata.Writer{}}
		executor.metadata = writer
		if _, err := db.ExecContext(ctx, `CREATE FUNCTION reject_test_publication_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected publication settlement failure'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_test_publication_insert BEFORE INSERT ON track_publication FOR EACH ROW EXECUTE FUNCTION reject_test_publication_insert()`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = db.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS reject_test_publication_insert ON track_publication`)
			_, _ = db.ExecContext(context.Background(), `DROP FUNCTION IF EXISTS reject_test_publication_insert()`)
		}()

		err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, riverJobID, 1)
		if err == nil || !strings.Contains(err.Error(), "injected publication settlement failure") {
			t.Fatalf("first delivery error = %v, want injected publication settlement failure", err)
		}
		destination := filepath.Join(output, filepath.FromSlash(target))
		if _, err := os.Stat(destination); err != nil {
			t.Fatalf("installed destination after settlement rollback: %v", err)
		}
		actualSource, err := os.ReadFile(sourceFile)
		if err != nil || string(actualSource) != string(sourceBytes) {
			t.Fatalf("source after failed delivery changed: %v", err)
		}
		attempt, err := manager.ReadPublicationAttempt(ctx, operationID)
		if err != nil || attempt == nil {
			t.Fatalf("attempt after settlement rollback = %+v, %v", attempt, err)
		}
		if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_test_publication_insert ON track_publication`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DROP FUNCTION reject_test_publication_insert()`); err != nil {
			t.Fatal(err)
		}
		deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, riverJobID, 2)
		if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, riverJobID, 2); err != nil {
			t.Fatalf("retry delivery: %v", err)
		}
		if writer.calls != 0 {
			t.Fatalf("installer re-prepared the staged candidate: metadata calls=%d", writer.calls)
		}
		if err := os.Remove(sourceFile); err != nil {
			t.Fatal(err)
		}
		if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, riverJobID, 2); err != nil {
			t.Fatalf("completed delivery redelivery: %v", err)
		}
		if writer.calls != 0 {
			t.Fatalf("completed delivery redid preparation: metadata calls=%d", writer.calls)
		}
		attempt, err = manager.ReadPublicationAttempt(ctx, operationID)
		if err != nil || attempt != nil {
			t.Fatalf("attempt after successful delivery = %+v, %v; want none", attempt, err)
		}
	}})
}

// Only the accepted MusicBrainz recording credits B. All local credits still refer to A.
func seedPublicationRecordingArtistB(t *testing.T, ctx context.Context, db *bun.DB, releaseID, artistID uuid.UUID) uuid.UUID {
	t.Helper()
	var positionID, trackID, recordingID uuid.UUID
	if err := db.NewRaw(`SELECT id,track_id,recording_id FROM release_track WHERE release_id=?`, releaseID).Scan(ctx, &positionID, &trackID, &recordingID); err != nil {
		t.Fatal(err)
	}
	fetch, config, source := newMusicBrainzFetch(t, db, nil)
	accept := func(kind, key, body string, normalize func(musicbrainz.LookupResult) (persistence.ProviderGraph, error)) persistence.ProviderGraph {
		t.Helper()
		raw := json.RawMessage(body)
		graph, err := normalize(musicbrainz.LookupResult{Entity: musicbrainz.Entity{ID: key, Raw: raw}})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := fetch.cache.BeginRefresh(ctx, source.ID, kind+"-lookup:"+key, config.Identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := fetch.cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: raw, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	const creditA = `[{"name":"Artist","artist":{"id":"00000000-0000-4000-8000-000000000005","name":"Artist"}}]`
	release := accept("release", releaseMBID, `{"id":"`+releaseMBID+`","title":"Album","artist-credit":`+creditA+`,
		"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"`+trackMBID+`","position":1,"number":"1","title":"Published track",
		"artist-credit":`+creditA+`,"recording":{"id":"`+recordingMBID+`","title":"Published track"}}]}]}`, NormalizeMusicBrainzReleaseLookup)
	recording := accept("recording", recordingMBID, `{"id":"`+recordingMBID+`","title":"Published track","releases":[],
		"artist-credit":[{"name":"B","artist":{"id":"`+artistMBID+`","name":"B"}}]}`, NormalizeMusicBrainzRecordingLookup)
	artist := accept("artist", artistMBID, `{"id":"`+artistMBID+`","name":"B","sort-name":"B","genres":[]}`, NormalizeMusicBrainzArtistLookup)
	if _, err := db.ExecContext(ctx, `INSERT INTO local_artist(id,name,metadata) VALUES (?, 'B',
		'{"local_metadata":{"version":1,"scope":"artist","desired":{"genre":{"state":"value","authority":"manual","provenance":{"kind":"manual"},
		"value":[{"id":"00000000-0000-4000-8000-000000000006","source_name":"manual","name":"Manual"}]}}}}')`, artistID); err != nil {
		t.Fatal(err)
	}
	bind := func(kind string, providerID, localID uuid.UUID) {
		t.Helper()
		if _, err := db.ExecContext(ctx, testpostgres.ManualBindingSQL(kind, 1), source.ProviderID, providerID, localID); err != nil {
			t.Fatal(err)
		}
	}
	bind("release", release.Releases[0].ID, releaseID)
	bind("track", release.Tracks[0].ID, trackID)
	bind("recording", recording.Recordings[0].ID, recordingID)
	bind("artist", artist.Artists[0].ID, artistID)
	return positionID
}

func TestSourceRepublishRetainsSelectedSourceAndCompletedRedeliveryIsNoopPostgreSQL(t *testing.T) {
	t.Parallel()
	artistB := uuid.New()
	bumpRevision := func(ctx context.Context, db *bun.DB, preview FirstPublicationPreview) {
		t.Helper()
		if preview.Epoch == uuid.Nil || !validFirstPublicationPreviewDigest(preview.ContextDigest) ||
			!slices.Equal(preview.DesiredTags.Tags["GENRE"], []string{"Manual"}) {
			t.Fatalf("expected valid preview with B's manual genre: %+v", preview)
		}
		if _, err := db.ExecContext(ctx, `UPDATE local_artist SET metadata_revision=metadata_revision+1 WHERE id=?`, artistB); err != nil {
			t.Fatal(err)
		}
	}
	assertUnchangedTags := func(attempt *persistence.TrackPublicationAttempt, want map[string][]string) {
		t.Helper()
		inputs, err := persistence.DecodePublicationInputs(attempt.FrozenInputs)
		if err != nil || !maps.EqualFunc(want, inputs.DesiredTags, slices.Equal[[]string]) {
			t.Fatalf("admitted tags after B's revision change: %v, want %v, err=%v", inputs.DesiredTags, want, err)
		}
	}
	var firstTags map[string][]string
	beforeAdmission := func(ctx context.Context, db *bun.DB, manager *persistence.SetupManagerRepository, releaseID uuid.UUID) {
		positionID := seedPublicationRecordingArtistB(t, ctx, db, releaseID, artistB)
		registry := settings.New(persistence.NewSettingsRepository(db), nil)
		publications := NewLibraryPublications(manager, registry, libraryPublicationTestInserter{}, integrationtools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH})
		preview, err := publications.PreviewFirst(ctx, releaseID, positionID)
		if err != nil || len(preview.Blockers) != 0 || preview.SelectedSource == nil {
			t.Fatalf("first preview before B's revision change: %+v, %v", preview, err)
		}
		firstTags = preview.DesiredTags.Tags
		bumpRevision(ctx, db, preview)
		if _, err := publications.AdmitFirst(ctx, releaseID, positionID, FirstPublicationConfirmation{
			PreviewDigest: preview.ContextDigest, ExpectedEpoch: preview.Epoch,
		}); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			t.Fatalf("first admission with stale artist revision: %v, want conflict", err)
		}
	}
	testPublicationSourceExecution(t, sourceEncoderTagFixture{}, publicationDeliveryScenario{beforeAdmission: beforeAdmission, run: func(ctx, deliveryCtx context.Context, db *bun.DB, manager *persistence.SetupManagerRepository, executor *PublicationExecutor, firstOperationID uuid.UUID, firstRiverJobID int64, sourceFile, output, target string, _ []byte) {
		firstAttempt, err := manager.ReadPublicationAttempt(ctx, firstOperationID)
		if err != nil || firstAttempt == nil {
			t.Fatalf("read first attempt: %v", err)
		}
		assertUnchangedTags(firstAttempt, firstTags)
		if err := executor.ExecutePublicationDelivery(deliveryCtx, firstOperationID, firstRiverJobID, 1); err != nil {
			t.Fatalf("first publication delivery: %v", err)
		}
		firstOperation, err := manager.GetOperation(ctx, firstOperationID)
		if err != nil || firstOperation.State != "succeeded" {
			t.Fatalf("first publication operation = %+v, %v", firstOperation, err)
		}
		var before persistence.TrackPublication
		if err := db.NewSelect().Model(&before).Order("generation DESC").Limit(1).Scan(ctx); err != nil {
			t.Fatalf("read initial CURRENT: %v", err)
		}
		var releaseID uuid.UUID
		if err := db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, before.PositionID).Scan(ctx, &releaseID); err != nil {
			t.Fatalf("read release for CURRENT position: %v", err)
		}
		metadataService := NewLibraryMetadataService(persistence.NewLibraryRepository(db))
		positionMetadata, err := metadataService.Read(ctx, librarymetadata.ScopePosition, releaseID, before.PositionID)
		if err != nil {
			t.Fatalf("read position metadata for lyrics authority: %v", err)
		}
		lyrics, _ := json.Marshal(map[string]any{"state": "explicit_empty"})
		if _, err := metadataService.Update(ctx, librarymetadata.ScopePosition, releaseID, before.PositionID, positionMetadata.Revision, map[string]json.RawMessage{"synced_lyrics": lyrics}); err != nil {
			t.Fatalf("set explicit empty lyrics authority: %v", err)
		}
		registry := settings.New(persistence.NewSettingsRepository(db), nil)
		if err := registry.SetLRCLIBEnabled(ctx, false); err != nil {
			t.Fatalf("disable LRCLIB for explicit-empty lyrics fixture: %v", err)
		}
		publications := NewLibraryPublications(manager, registry, libraryPublicationTestInserter{}, integrationtools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH})
		updateComment := func(value string) {
			current, err := metadataService.Read(ctx, librarymetadata.ScopeRelease, releaseID, releaseID)
			if err != nil {
				t.Fatalf("read desired comment metadata: %v", err)
			}
			comment, _ := json.Marshal(map[string]any{"state": "value", "value": value})
			if value == "" {
				comment = json.RawMessage(`{"state":"absent"}`)
			}
			updated, err := metadataService.Update(ctx, librarymetadata.ScopeRelease, releaseID, releaseID, current.Revision, map[string]json.RawMessage{"comment": comment})
			if err != nil || updated.Revision <= current.Revision {
				t.Fatalf("update desired comment revision %d => %d: %v", current.Revision, updated.Revision, err)
			}
		}
		admitRepublish := func() (*persistence.TrackPublicationAttempt, int64) {
			prepared, err := publications.prepareRetainedSourceRepublish(ctx, releaseID, before.PositionID, firstPublicationPreviewModeOrdinary)
			if err != nil || len(prepared.Preview.Blockers) != 0 || prepared.Selected == nil ||
				prepared.Preview.ConfirmationCapability == nil || prepared.Preview.ConfirmationCapability.CurrentGeneration == uuid.Nil || prepared.Preview.Epoch == uuid.Nil {
				t.Fatalf("prepare ordinary selected-source republish: %+v, %v", prepared, err)
			}
			operationID, err := publications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, before.PositionID, SourceRepublishConfirmation{
				PreviewDigest: prepared.Preview.ContextDigest, ExpectedEpoch: prepared.Preview.Epoch,
				ExpectedGeneration: prepared.Preview.ConfirmationCapability.CurrentGeneration, Mode: firstPublicationPreviewModeOrdinary,
			})
			if err != nil {
				t.Fatalf("admit selected-source republish: %v", err)
			}
			attempt, err := manager.ReadPublicationAttempt(ctx, operationID)
			if err != nil || attempt == nil {
				t.Fatalf("read admitted source-republish attempt: %+v, %v", attempt, err)
			}
			var frozen persistence.PublicationInputs
			if err := json.Unmarshal(attempt.FrozenInputs, &frozen); err != nil || frozen.SourceRepublish == nil || frozen.SourceRepublish.Association.LocationID != prepared.Selected.Selection.LocationID || frozen.SourceRepublish.Association.MediaVariantID != prepared.Selected.Selection.MediaVariantID {
				t.Fatalf("frozen selected-source association = %+v, %v", frozen.SourceRepublish, err)
			}
			for key, want := range map[string]string{
				"ENCODEDBY":       "fixture source encoder",
				"ENCODING":        "fixture encoder version",
				"ENCODERSETTINGS": "fixture parameters",
			} {
				if got := frozen.DesiredTags[key]; len(got) != 1 || got[0] != want {
					t.Fatalf("frozen copied-source tag %s = %#v, want %q", key, got, want)
				}
			}
			op, err := manager.GetOperation(ctx, operationID)
			if err != nil || op.RiverJobID == nil {
				t.Fatalf("read admitted source-republish operation: %+v, %v", op, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID); err != nil {
				t.Fatal(err)
			}
			return attempt, *op.RiverJobID
		}
		baselineAuthority, err := manager.ReadPositionSourceAuthority(ctx, before.PositionID)
		if err != nil || baselineAuthority == nil {
			t.Fatalf("read baseline source authority = %+v, %v", baselineAuthority, err)
		}
		writer := &countingSourceRepublishMetadataWriter{delegate: metadata.Writer{}}
		executor.metadata = writer
		client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
		if err != nil {
			t.Fatal(err)
		}
		updateComment("will be reverted before delivery")
		stale, err := publications.PreviewSourceRepublishRetainingSelection(ctx, releaseID, before.PositionID, firstPublicationPreviewModeOrdinary)
		if err != nil || len(stale.Blockers) != 0 || stale.ConfirmationCapability == nil || stale.ConfirmationCapability.CurrentGeneration != before.Generation {
			t.Fatalf("republish preview before B's revision change: %+v, %v", stale, err)
		}
		bumpRevision(ctx, db, stale)
		if _, err := publications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, before.PositionID, SourceRepublishConfirmation{
			PreviewDigest: stale.ContextDigest, ExpectedEpoch: stale.Epoch,
			ExpectedGeneration: stale.ConfirmationCapability.CurrentGeneration, Mode: firstPublicationPreviewModeOrdinary,
		}); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			t.Fatalf("republish admission with stale artist revision: %v, want conflict", err)
		}
		unchangedAttempt, unchangedJob := admitRepublish()
		assertUnchangedTags(unchangedAttempt, stale.DesiredTags.Tags)
		updateComment("")
		if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, unchangedJob); err != nil {
			t.Fatal(err)
		}
		if err := manager.RecoverMissingPublicationDeliveries(ctx, unchangedJob, client); err != nil {
			t.Fatalf("restore unstarted source-republish delivery: %v", err)
		}
		replacement, err := manager.GetOperation(ctx, unchangedAttempt.OperationID)
		if err != nil || replacement == nil || replacement.RiverJobID == nil || *replacement.RiverJobID == unchangedJob {
			t.Fatalf("read restored source-republish delivery: %+v, %v", replacement, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *replacement.RiverJobID); err != nil {
			t.Fatal(err)
		}
		if err := executor.ExecutePublicationDelivery(ctx, unchangedAttempt.OperationID, *replacement.RiverJobID, 1); err != nil {
			t.Fatalf("settle republish made unchanged while queued: %v", err)
		}
		var unchangedCurrent persistence.TrackPublication
		if err := db.NewSelect().Model(&unchangedCurrent).Where("position_id=?", before.PositionID).Scan(ctx); err != nil ||
			unchangedCurrent.Generation != before.Generation || writer.calls != 0 {
			t.Fatalf("unchanged republish rewrote CURRENT: generation=%s writer calls=%d err=%v",
				unchangedCurrent.Generation, writer.calls, err)
		}
		updateComment("before-move recovery")
		beforeMoveAttempt, beforeMoveJobID := admitRepublish()
		updateComment("current before first execution")
		priorBoot := uuid.New()
		afterPublicationToolsResolved(executor, func() { panic("simulated process interruption before candidate installation") })
		beforeMoveCtx := startStampedPublicationTestDelivery(t, ctx, db, beforeMoveJobID, 1)
		if err := executor.ExecutePublicationDelivery(beforeMoveCtx, beforeMoveAttempt.OperationID, beforeMoveJobID, 1); !errors.Is(err, ErrPublicationExecutionPanic) {
			t.Fatalf("before-move interrupted delivery error = %v", err)
		}
		updateComment("current on retry")
		oldTarget, err := (metadata.Reader{}).Read(ctx, filepath.Join(output, filepath.FromSlash(target)), metadata.ReadRequest{})
		if err != nil || len(oldTarget.Tags["COMMENT"]) != 0 {
			t.Fatalf("CURRENT target after before-move interruption = %#v, %v; want original metadata", oldTarget.Tags, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE publication_execution_claim SET state='executing',boot_uuid=? WHERE operation_id=?`, priorBoot, beforeMoveAttempt.OperationID); err != nil {
			t.Fatal(err)
		}
		partial := filepath.Join(output, ".publication-delivery-interrupted")
		if err := os.Mkdir(partial, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(partial, "partial"), []byte("partial candidate"), 0o600); err != nil {
			t.Fatal(err)
		}
		beforeMoveCtx = startStampedPublicationTestDelivery(t, ctx, db, beforeMoveJobID, 1)
		executor = NewPublicationExecutor(manager, registry, integrationtools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), audioDeliveryTestCommands{})
		executor.metadata = writer
		if err := executor.ExecutePublicationDelivery(beforeMoveCtx, beforeMoveAttempt.OperationID, beforeMoveJobID, 1); err != nil {
			t.Fatalf("before-move source-backed recovery: %v", err)
		}
		if writer.calls != 1 {
			t.Fatalf("writer calls after before-move source-backed recovery = %d, want 1", writer.calls)
		}
		var firstRepublish persistence.TrackPublication
		if err := db.NewSelect().Model(&firstRepublish).Where("position_id=?", before.PositionID).Scan(ctx); err != nil || firstRepublish.Generation != beforeMoveAttempt.CandidateGeneration {
			t.Fatalf("CURRENT after before-move recovery = %+v, %v", firstRepublish, err)
		}
		firstOutput, err := (metadata.Reader{}).Read(ctx, filepath.Join(output, filepath.FromSlash(target)), metadata.ReadRequest{})
		if err != nil || len(firstOutput.Tags["COMMENT"]) != 1 || firstOutput.Tags["COMMENT"][0] != "current on retry" {
			t.Fatalf("native before-move recovery output = %#v, %v", firstOutput.Tags, err)
		}
		testSettledOrdinaryWorkspaceCleanupReplay(t, ctx, db, manager, beforeMoveJobID)

		updateComment("after-move recovery")
		afterMoveAttempt, afterMoveJobID := admitRepublish()
		var baselineRows int
		if err := db.NewRaw(`SELECT count(*) FROM track_publication WHERE position_id=? AND generation=?`, before.PositionID, firstRepublish.Generation).Scan(ctx, &baselineRows); err != nil || baselineRows != 1 {
			t.Fatalf("prove committed before-fault baseline: %v", err)
		}
		if _, err := db.ExecContext(ctx, `CREATE FUNCTION reject_test_source_republish_current_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected source-republish CURRENT update failure'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_test_source_republish_current_update BEFORE UPDATE ON track_publication FOR EACH ROW EXECUTE FUNCTION reject_test_source_republish_current_update()`); err != nil {
			t.Fatal(err)
		}
		delayed := &delayedPublicationReturn{SetupManagerRepository: manager}
		installer := *executor
		installer.repository = delayed
		afterMoveCtx := startStampedPublicationTestDelivery(t, ctx, db, afterMoveJobID, 1)
		err = installer.ExecutePublicationDelivery(afterMoveCtx, afterMoveAttempt.OperationID, afterMoveJobID, 1)
		if err == nil || !strings.Contains(err.Error(), "injected source-republish CURRENT update failure") {
			t.Fatalf("after-move settlement error = %v; want injected CURRENT update failure", err)
		}
		if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_test_source_republish_current_update ON track_publication`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DROP FUNCTION reject_test_source_republish_current_update()`); err != nil {
			t.Fatal(err)
		}
		attempt, err := manager.ReadPublicationAttempt(ctx, afterMoveAttempt.OperationID)
		if err != nil || attempt == nil || attempt.ResumeMode != persistence.PublicationResumeModePrepare ||
			attempt.SourceRepublishStart == nil || attempt.SourceRepublishStart.Candidate == nil {
			t.Fatalf("after-move attempt before redelivery = %+v, %v; want preparation mode before prior-boot recovery", attempt, err)
		}
		associationID := attempt.SourceRepublishStart.Inputs.SourceRepublish.Association.ID
		var committedBeforeFault persistence.TrackPublication
		if err := db.NewSelect().Model(&committedBeforeFault).Where("position_id=?", before.PositionID).Scan(ctx); err != nil || committedBeforeFault.Generation != firstRepublish.Generation {
			t.Fatalf("CURRENT after injected result rollback = %+v, %v; want prior committed generation", committedBeforeFault, err)
		}
		installed, err := (metadata.Reader{}).Read(ctx, filepath.Join(output, filepath.FromSlash(target)), metadata.ReadRequest{})
		if err != nil || len(installed.Tags["COMMENT"]) != 1 || installed.Tags["COMMENT"][0] != "after-move recovery" {
			t.Fatalf("installed after-move candidate before recovery = %#v, %v", installed.Tags, err)
		}
		installedInfo, err := os.Stat(filepath.Join(output, filepath.FromSlash(target)))
		if err != nil {
			t.Fatal(err)
		}
		// Lose the original River delivery after the native rename while
		// retaining the application receipt. Retry must inspect that file,
		// not prepare from the now-different desired metadata.
		updateComment("changed after rename and before replacement delivery")
		if _, err := db.ExecContext(ctx, `UPDATE track_source SET selected=false WHERE id=?`, associationID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, afterMoveJobID); err != nil {
			t.Fatal(err)
		}
		failed, err := manager.FailTerminalPublication(ctx, persistence.TerminalPublicationCandidate{
			OperationID: afterMoveAttempt.OperationID, ApplicationAttempt: 1, RiverJobID: afterMoveJobID, RiverState: "missing",
		})
		if err != nil || !failed {
			t.Fatalf("record missing delivery: %v, %v", failed, err)
		}
		if retried, err := manager.RetryPublicationOperationAndEnqueue(ctx, afterMoveAttempt.OperationID, client); retried != nil ||
			!errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) {
			t.Fatalf("missing delivery is not writer quiescence: %+v, %v", retried, err)
		}
		if err := manager.MarkPublicationDeliveryReturned(ctx, delayed.guard); err != nil {
			t.Fatal(err)
		}
		retried, err := manager.RetryPublicationOperationAndEnqueue(ctx, afterMoveAttempt.OperationID, client)
		if err != nil || retried == nil || retried.RiverJobID == nil || *retried.RiverJobID == afterMoveJobID {
			t.Fatalf("recreate missing source-republish delivery: %+v, %v", retried, err)
		}
		replacementCtx := startStampedPublicationTestDelivery(t, ctx, db, *retried.RiverJobID, 1)
		restarted := *executor
		restarted.bootUUID = uuid.New()
		if err := restarted.ExecutePublicationDelivery(replacementCtx, afterMoveAttempt.OperationID, *retried.RiverJobID, 1); err != nil {
			t.Fatalf("recover exact installed file from replacement delivery: %v", err)
		}
		recoveredInfo, err := os.Stat(filepath.Join(output, filepath.FromSlash(target)))
		if err != nil || !samePublicationCandidateMeasurement(installedInfo, recoveredInfo) {
			t.Fatalf("replacement delivery did not keep installed file: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE track_source SET selected=true WHERE id=?`, associationID); err != nil {
			t.Fatal(err)
		}
		if writer.calls != 2 {
			t.Fatalf("writer calls after ordinary after-move redelivery = %d, want no further preparation", writer.calls)
		}
		recoveredCapture, err := (metadata.Reader{}).Read(ctx, filepath.Join(output, filepath.FromSlash(target)), metadata.ReadRequest{})
		if err != nil || len(recoveredCapture.Tags["COMMENT"]) != 1 || recoveredCapture.Tags["COMMENT"][0] != "after-move recovery" {
			t.Fatalf("retry reinterpreted the recorded rename using new metadata: %#v, %v", recoveredCapture.Tags, err)
		}
		var ordinarilySettled persistence.TrackPublication
		if err := db.NewSelect().Model(&ordinarilySettled).Where("position_id=?", before.PositionID).Scan(ctx); err != nil || ordinarilySettled.Generation != afterMoveAttempt.CandidateGeneration {
			t.Fatalf("CURRENT after ordinary after-move redelivery = %+v, %v", ordinarilySettled, err)
		}
		attempt, err = manager.ReadPublicationAttempt(ctx, afterMoveAttempt.OperationID)
		if err != nil || attempt != nil {
			t.Fatalf("attempt after ordinary after-move redelivery = %+v, %v; want settled", attempt, err)
		}

		// With both names absent, an intact source does not prove that the
		// installed candidate never moved. Retain the permit until the exact
		// file can be restored.
		updateComment("missing-final retry")
		afterMoveAttempt, afterMoveJobID = admitRepublish()
		if _, err := db.ExecContext(ctx, `CREATE FUNCTION reject_test_source_republish_current_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected source-republish CURRENT update failure'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_test_source_republish_current_update BEFORE UPDATE ON track_publication FOR EACH ROW EXECUTE FUNCTION reject_test_source_republish_current_update()`); err != nil {
			t.Fatal(err)
		}
		if err := executor.ExecutePublicationDelivery(ctx, afterMoveAttempt.OperationID, afterMoveJobID, 1); err == nil || !strings.Contains(err.Error(), "injected source-republish CURRENT update failure") {
			t.Fatalf("missing-final setup settlement error = %v", err)
		}
		if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_test_source_republish_current_update ON track_publication`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DROP FUNCTION reject_test_source_republish_current_update()`); err != nil {
			t.Fatal(err)
		}
		finalPath := filepath.Join(output, filepath.FromSlash(target))
		retainedPath := finalPath + ".retained-test-file"
		if err := os.Rename(finalPath, retainedPath); err != nil {
			t.Fatalf("move installed final target aside before retry: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=2 WHERE id=?`, afterMoveJobID); err != nil {
			t.Fatal(err)
		}
		if err := executor.ExecutePublicationDelivery(ctx, afterMoveAttempt.OperationID, afterMoveJobID, 2); !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) {
			t.Fatalf("missing final and private files must remain unresolved: %v", err)
		}
		if _, err := os.Stat(finalPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing file was recreated: %v", err)
		}
		if err := os.Rename(retainedPath, finalPath); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=3 WHERE id=?`, afterMoveJobID); err != nil {
			t.Fatal(err)
		}
		if err := executor.ExecutePublicationDelivery(ctx, afterMoveAttempt.OperationID, afterMoveJobID, 3); err != nil {
			t.Fatalf("recover restored exact candidate: %v", err)
		}
		if writer.calls != 3 {
			t.Fatalf("writer calls after missing-final retry = %d, want no further preparation", writer.calls)
		}
		missingFinalOutput, err := (metadata.Reader{}).Read(ctx, finalPath, metadata.ReadRequest{})
		if err != nil || len(missingFinalOutput.Tags["COMMENT"]) != 1 || missingFinalOutput.Tags["COMMENT"][0] != "missing-final retry" {
			t.Fatalf("missing-final retry output = %#v, %v", missingFinalOutput.Tags, err)
		}
		var missingFinalCurrent persistence.TrackPublication
		if err := db.NewSelect().Model(&missingFinalCurrent).Where("position_id=?", before.PositionID).Scan(ctx); err != nil || missingFinalCurrent.Generation != afterMoveAttempt.CandidateGeneration {
			t.Fatalf("CURRENT after missing-final retry = %+v, %v", missingFinalCurrent, err)
		}
		attempt, err = manager.ReadPublicationAttempt(ctx, afterMoveAttempt.OperationID)
		if err != nil || attempt != nil {
			t.Fatalf("attempt after missing-final retry = %+v, %v; want settled", attempt, err)
		}

		// A mismatching target is not the installed candidate or the known
		// predecessor and must not be overwritten by interruption recovery.
		oldCurrentBytes, err := os.ReadFile(finalPath)
		if err != nil {
			t.Fatalf("read CURRENT before ownership-drift scenario: %v", err)
		}
		updateComment("ownership drift replacement")
		afterMoveAttempt, afterMoveJobID = admitRepublish()
		if _, err := db.ExecContext(ctx, `CREATE FUNCTION reject_test_source_republish_current_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected source-republish CURRENT update failure'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_test_source_republish_current_update BEFORE UPDATE ON track_publication FOR EACH ROW EXECUTE FUNCTION reject_test_source_republish_current_update()`); err != nil {
			t.Fatal(err)
		}
		afterMoveCtx = startStampedPublicationTestDelivery(t, ctx, db, afterMoveJobID, 1)
		if err := executor.ExecutePublicationDelivery(afterMoveCtx, afterMoveAttempt.OperationID, afterMoveJobID, 1); err == nil || !strings.Contains(err.Error(), "injected source-republish CURRENT update failure") {
			t.Fatalf("external-target setup settlement error = %v", err)
		}
		if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_test_source_republish_current_update ON track_publication`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DROP FUNCTION reject_test_source_republish_current_update()`); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(finalPath, retainedPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(finalPath, oldCurrentBytes, 0o600); err != nil {
			t.Fatalf("restore old CURRENT bytes: %v", err)
		}
		externallyModified, err := (metadata.Reader{}).Read(ctx, finalPath, metadata.ReadRequest{})
		if err != nil {
			t.Fatalf("read target for external modification: %v", err)
		}
		externallyModified.Tags["COMMENT"] = []string{"external modification"}
		if _, err := (metadata.Writer{}).Write(ctx, finalPath, externallyModified.Tags, nil); err != nil {
			t.Fatalf("externally modify interrupted target: %v", err)
		}
		oldInfo, err := os.Stat(finalPath)
		if err != nil {
			t.Fatal(err)
		}
		driftedMtime := oldInfo.ModTime().Add(2 * time.Second)
		if err := os.Chtimes(finalPath, driftedMtime, driftedMtime); err != nil {
			t.Fatalf("drift old CURRENT mtime: %v", err)
		}
		afterMoveCtx = startStampedPublicationTestDelivery(t, ctx, db, afterMoveJobID, 1)
		executor = NewPublicationExecutor(manager, registry, integrationtools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), audioDeliveryTestCommands{})
		executor.metadata = writer
		if err := executor.ExecutePublicationDelivery(afterMoveCtx, afterMoveAttempt.OperationID, afterMoveJobID, 1); !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) {
			t.Fatalf("interrupted source-republish target mismatch error = %v", err)
		}
		attempt, err = manager.ReadPublicationAttempt(ctx, afterMoveAttempt.OperationID)
		if err != nil || attempt == nil || attempt.ResumeMode != persistence.PublicationResumeModePrepare {
			t.Fatalf("receipt recovery should not switch to legacy inspection mode: %+v, %v", attempt, err)
		}
		stillExternal, err := (metadata.Reader{}).Read(ctx, finalPath, metadata.ReadRequest{})
		if err != nil || len(stillExternal.Tags["COMMENT"]) != 1 || stillExternal.Tags["COMMENT"][0] != "external modification" {
			t.Fatalf("target after failed source-backed preparation = %#v, %v", stillExternal.Tags, err)
		}
		if err := os.Rename(retainedPath, finalPath); err != nil {
			t.Fatalf("restore exact installed file before retry: %v", err)
		}
		afterMoveCtx = startStampedPublicationTestDelivery(t, ctx, db, afterMoveJobID, 2)
		if err := executor.ExecutePublicationDelivery(afterMoveCtx, afterMoveAttempt.OperationID, afterMoveJobID, 2); err != nil {
			t.Fatalf("externally modified target source-backed recovery retry: %v", err)
		}
		if writer.calls != 4 {
			t.Fatalf("writer calls after external-target recovery = %d, want no further preparation", writer.calls)
		}
		driftedOutput, err := (metadata.Reader{}).Read(ctx, finalPath, metadata.ReadRequest{})
		if err != nil || len(driftedOutput.Tags["COMMENT"]) != 1 || driftedOutput.Tags["COMMENT"][0] != "ownership drift replacement" {
			t.Fatalf("external-target replacement output = %#v, %v", driftedOutput.Tags, err)
		}
		var driftedCurrent persistence.TrackPublication
		if err := db.NewSelect().Model(&driftedCurrent).Where("position_id=?", before.PositionID).Scan(ctx); err != nil || driftedCurrent.Generation != afterMoveAttempt.CandidateGeneration {
			t.Fatalf("CURRENT after external-target recovery = %+v, %v", driftedCurrent, err)
		}

		// Keep source-gone interrupted adoption independent: create a fresh
		// attempt, fail after replacement again, then model process interruption.
		updateComment("after-move source-gone recovery")
		afterMoveAttempt, afterMoveJobID = admitRepublish()
		if _, err := db.ExecContext(ctx, `CREATE FUNCTION reject_test_source_republish_current_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected source-republish CURRENT update failure'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_test_source_republish_current_update BEFORE UPDATE ON track_publication FOR EACH ROW EXECUTE FUNCTION reject_test_source_republish_current_update()`); err != nil {
			t.Fatal(err)
		}
		afterMoveCtx = startStampedPublicationTestDelivery(t, ctx, db, afterMoveJobID, 1)
		if err := executor.ExecutePublicationDelivery(afterMoveCtx, afterMoveAttempt.OperationID, afterMoveJobID, 1); err == nil || !strings.Contains(err.Error(), "injected source-republish CURRENT update failure") {
			t.Fatalf("source-gone setup settlement error = %v", err)
		}
		if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_test_source_republish_current_update ON track_publication`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DROP FUNCTION reject_test_source_republish_current_update()`); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(sourceFile); err != nil {
			t.Fatal(err)
		}
		afterMoveCtx = startStampedPublicationTestDelivery(t, ctx, db, afterMoveJobID, 1)
		executor = NewPublicationExecutor(manager, registry, integrationtools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), audioDeliveryTestCommands{})
		executor.metadata = writer
		afterPublicationToolsResolved(executor, func() {
			t.Error("receipt-only recovery resolved tools unnecessarily")
		})
		if err := executor.ExecutePublicationDelivery(afterMoveCtx, afterMoveAttempt.OperationID, afterMoveJobID, 1); err != nil {
			t.Fatalf("source-free after-move inspection recovery: %v", err)
		}
		if writer.calls != 5 {
			t.Fatalf("writer calls after source-free inspection recovery = %d, want no re-preparation", writer.calls)
		}
		var recovered persistence.TrackPublication
		if err := db.NewSelect().Model(&recovered).Where("position_id=?", before.PositionID).Scan(ctx); err != nil || recovered.Generation != afterMoveAttempt.CandidateGeneration {
			t.Fatalf("CURRENT after source-free inspection = %+v, %v", recovered, err)
		}
		assets, err := persistence.DecodePublicationAssetOutcomes(recovered.ActualAssets)
		if err != nil || assets.Cover.State != persistence.PublicationAssetAbsent || assets.Lyrics.State != persistence.PublicationAssetAbsent {
			t.Fatalf("recovered actual optional-asset outcomes = %+v, %v", assets, err)
		}
		if err := executor.ExecutePublicationDelivery(afterMoveCtx, afterMoveAttempt.OperationID, afterMoveJobID, 1); err != nil {
			t.Fatalf("completed source-free redelivery: %v", err)
		}
		if writer.calls != 5 {
			t.Fatalf("writer calls after completed redelivery = %d, want 5", writer.calls)
		}
	}})
}

type interruptedWorkspaceRetirement struct {
	persistence.PublicationWorkspaceCleanupJournal
	failure error
}

func (journal interruptedWorkspaceRetirement) Retire(context.Context) error { return journal.failure }

func testSettledOrdinaryWorkspaceCleanupReplay(
	t *testing.T, ctx context.Context, db *bun.DB, manager *persistence.SetupManagerRepository, riverJobID int64,
) {
	t.Helper()
	var workspace persistence.PublicationWorkspace
	// The simulated pre-move interruption can leave an earlier bootstrap row.
	// Select the workspace that reached the durable install permit.
	if err := db.NewRaw(`SELECT id,root_path,relative_path FROM publication_workspace
		WHERE river_job_id=? AND kind='ordinary' AND payload_file_name IS NOT NULL`, riverJobID).
		Scan(ctx, &workspace); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(workspace.RootPath, filepath.FromSlash(workspace.RelativePath))
	marker, err := os.ReadFile(filepath.Join(staging, publicationStagingWriterLock))
	if err != nil || string(marker) != workspace.ID.String() {
		t.Fatalf("settled workspace marker = %q, %v; want registration id", marker, err)
	}
	cleanup := func(
		ctx context.Context, row persistence.PublicationWorkspaceCleanupRow, journal persistence.PublicationWorkspaceCleanupJournal,
	) error {
		return cleanRegisteredPublicationWorkspace(ctx, row, journal, sourcefs.NewOutputOpener())
	}
	if invoked, err := manager.WithPublicationWorkspaceCleanup(ctx, workspace, cleanup); err != nil || invoked {
		t.Fatalf("running delivery permitted cleanup: invoked=%t, err=%v", invoked, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, riverJobID); err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("stop after native removal, before retirement")
	invoked, err := manager.WithPublicationWorkspaceCleanup(ctx, workspace, func(
		ctx context.Context, row persistence.PublicationWorkspaceCleanupRow, journal persistence.PublicationWorkspaceCleanupJournal,
	) error {
		return cleanup(ctx, row, interruptedWorkspaceRetirement{PublicationWorkspaceCleanupJournal: journal, failure: interrupted})
	})
	if !invoked || !errors.Is(err, interrupted) {
		t.Fatalf("interrupted cleanup = invoked %t, %v", invoked, err)
	}
	var phase string
	if err := db.NewRaw(`SELECT cleanup_phase FROM publication_workspace WHERE id=?`, workspace.ID).
		Scan(ctx, &phase); err != nil || phase != "marker_unlink" {
		t.Fatalf("durable phase after unlink = %q, %v; want marker_unlink", phase, err)
	}
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native cleanup before interrupted retirement = %v; want absent", err)
	}
	if err := NewPublicationWorkspaceSweeper(manager, nil).Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var retained bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_workspace WHERE id=?)`, workspace.ID).
		Scan(ctx, &retained); err != nil || retained {
		t.Fatalf("registration after cleanup replay = retained %t, %v; want retired", retained, err)
	}
}

type countingPublicationMetadataWriter struct {
	delegate metadata.Writer
	calls    int
}

func (writer *countingPublicationMetadataWriter) Write(ctx context.Context, path string, tags map[string][]string, cover *metadata.Cover) (metadata.WriteResult, error) {
	writer.calls++
	return writer.delegate.Write(ctx, path, tags, cover)
}

func (writer *countingPublicationMetadataWriter) WriteWithOptionalAssets(ctx context.Context, path string, tags map[string][]string, cover *metadata.Cover) (metadata.OptionalAssetsWriteResult, error) {
	writer.calls++
	return writer.delegate.WriteWithOptionalAssets(ctx, path, tags, cover)
}

// This wrapper is deliberately limited to the source-republish scenario: it
// observes optional-asset writes without changing the capabilities advertised
// by the first-publication retry writer used by other tests.
type countingSourceRepublishMetadataWriter struct {
	delegate               metadata.Writer
	calls                  int
	failNextOptionalAssets bool
}

func (writer *countingSourceRepublishMetadataWriter) Write(ctx context.Context, path string, tags map[string][]string, cover *metadata.Cover) (metadata.WriteResult, error) {
	writer.calls++
	return writer.delegate.Write(ctx, path, tags, cover)
}

func (writer *countingSourceRepublishMetadataWriter) WriteWithOptionalAssets(ctx context.Context, path string, tags map[string][]string, cover *metadata.Cover) (metadata.OptionalAssetsWriteResult, error) {
	writer.calls++
	if writer.failNextOptionalAssets {
		writer.failNextOptionalAssets = false
		return metadata.OptionalAssetsWriteResult{}, errors.New("injected source-republish preparation failure")
	}
	return writer.delegate.WriteWithOptionalAssets(ctx, path, tags, cover)
}

func (writer *countingPublicationMetadataWriter) WriteFlacTagsPreservingArtwork(ctx context.Context, path string, tags map[string][]string, before metadata.FlacArtworkSnapshot) (metadata.WriteResult, error) {
	writer.calls++
	return metadata.WriteFlacTagsPreservingArtwork(ctx, path, tags, before)
}
