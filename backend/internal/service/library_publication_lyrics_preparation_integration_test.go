//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// TestRetainedSourceRepublishDefersLyricsLookupUntilPreviewResolves proves that
// confirmation never authorizes lyrics content the preview did not show.
func TestRetainedSourceRepublishDefersLyricsLookupUntilPreviewResolves(t *testing.T) {
	t.Parallel()
	testPublicationSourceExecution(t, sourceEncoderTagFixture{}, publicationDeliveryScenario{run: func(
		ctx, deliveryCtx context.Context, db *bun.DB, manager *persistence.SetupManagerRepository, executor *PublicationExecutor,
		firstOperationID uuid.UUID, firstRiverJobID int64, _ string, _ string, _ string, _ []byte,
	) {
		if err := executor.ExecutePublicationDelivery(deliveryCtx, firstOperationID, firstRiverJobID, 1); err != nil {
			t.Fatalf("execute first publication fixture: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result
			SET observed_tags = observed_tags || '{"ARTIST":["Artist"],"TITLE":["Published track"],"ALBUM":["Album"]}'::jsonb`); err != nil {
			t.Fatalf("seed source lyrics lookup metadata: %v", err)
		}
		var current persistence.TrackPublication
		if err := db.NewSelect().Model(&current).Order("generation DESC").Limit(1).Scan(ctx); err != nil {
			t.Fatalf("read CURRENT: %v", err)
		}
		var releaseID uuid.UUID
		if err := db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, current.PositionID).Scan(ctx, &releaseID); err != nil {
			t.Fatalf("read release: %v", err)
		}
		registry := settings.New(persistence.NewSettingsRepository(db), nil)
		publications := NewLibraryPublications(manager, registry, libraryPublicationTestInserter{}, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}).
			WithPublicationCommands(audioDeliveryTestCommands{})

		snapshot, snapshotErr := manager.ReadLibraryFirstPublicationContext(ctx, releaseID, current.PositionID)
		if snapshotErr != nil {
			t.Fatalf("read fixture context: %v", snapshotErr)
		}
		setDuration := func(duration string) {
			t.Helper()
			for _, source := range snapshot.Sources {
				if source.Selected {
					if _, err := db.ExecContext(ctx, `UPDATE media_probe_result
						SET ffprobe_json = jsonb_set(ffprobe_json, '{format,duration}', to_jsonb(?::text))
						WHERE id=?`, duration, source.Input.ProbeResultID); err != nil {
						t.Fatalf("seed source duration: %v", err)
					}
					return
				}
			}
			t.Fatal("missing selected source")
		}
		setDuration("1.000000")
		prepared, err := publications.prepareRetainedSourceRepublish(ctx, releaseID, current.PositionID, firstPublicationPreviewModeOrdinary)
		if err != nil {
			t.Fatalf("prepare pending lyrics republish: %v", err)
		}
		capability := prepared.Preview.ConfirmationCapability
		if capability == nil || capability.Status != "preparation_required" || len(capability.ReasonCodes) != 1 || capability.ReasonCodes[0] != firstPublicationLyricsWarningPending {
			t.Fatalf("pending confirmation capability = %+v", capability)
		}
		if prepared.Preview.LyricsPlan == nil || prepared.Preview.LyricsPlan.State != firstPublicationLyricsStatePending ||
			prepared.LyricsLookupKey == "" || !prepared.LyricsLookup.Enabled {
			t.Fatalf("pending lyrics preview = plan %+v key %q lookup %+v", prepared.Preview.LyricsPlan, prepared.LyricsLookupKey, prepared.LyricsLookup)
		}
		confirmation := SourceRepublishConfirmation{
			PreviewDigest: prepared.Preview.ContextDigest, ExpectedEpoch: prepared.Preview.Epoch,
			ExpectedGeneration: capability.CurrentGeneration, Mode: firstPublicationPreviewModeOrdinary,
		}
		if _, err := publications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, current.PositionID, confirmation); err == nil {
			t.Fatal("pending lyrics confirmation admitted a publication")
		} else {
			var pending *PublicationLyricsPendingError
			if !errors.As(err, &pending) || pending.OperationID == uuid.Nil {
				t.Fatalf("pending lyrics confirmation error = %v", err)
			}
		}
		var attempts int
		if err := db.NewRaw(`SELECT count(*) FROM track_publication_attempt WHERE position_id=?`, current.PositionID).Scan(ctx, &attempts); err != nil || attempts != 0 {
			t.Fatalf("pending lyrics confirmation created attempt rows=%d err=%v", attempts, err)
		}
		var lookup struct {
			Key         string    `bun:"lookup_key"`
			State       string    `bun:"state"`
			OperationID uuid.UUID `bun:"operation_id,type:uuid"`
		}
		if err := db.NewRaw(`SELECT lookup_key,state,operation_id FROM publication_lyrics_lookup WHERE position_id=? ORDER BY created_at DESC LIMIT 1`, current.PositionID).Scan(ctx, &lookup); err != nil {
			t.Fatalf("read pending lyrics lookup: %v", err)
		}
		if lookup.State != persistence.PublicationLyricsLookupQueued || lookup.Key != prepared.LyricsLookupKey || lookup.OperationID == uuid.Nil {
			t.Fatalf("pending lyrics lookup = %+v", lookup)
		}
		operation, err := manager.GetOperation(ctx, lookup.OperationID)
		if err != nil || operation == nil || operation.Kind != publication.LyricsPreparationOperationKind || operation.State != "queued" || operation.RiverJobID == nil {
			t.Fatalf("pending lyrics operation = %+v, %v", operation, err)
		}
		if _, err := publications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, current.PositionID, confirmation); err == nil {
			t.Fatal("repeated pending lyrics confirmation admitted a publication")
		} else {
			var repeated *PublicationLyricsPendingError
			if !errors.As(err, &repeated) || repeated.OperationID != lookup.OperationID {
				t.Fatalf("repeated pending lyrics confirmation = %v; want operation %s", err, lookup.OperationID)
			}
		}

		const resolved = "[00:05.000]Resolved\n"
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, *operation.RiverJobID); err != nil {
			t.Fatalf("start lyrics preparation River delivery: %v", err)
		}
		if claimed, err := manager.ClaimPublicationLyricsLookupDelivery(ctx, lookup.OperationID, *operation.RiverJobID, 1); err != nil || claimed == nil {
			t.Fatalf("claim first lyrics preparation delivery: row=%+v err=%v", claimed, err)
		}
		firstStamp := deliverydiagnostic.ExecutionStamp{JobID: *operation.RiverJobID, Attempt: 1}
		if err := db.NewRaw(`SELECT attempted_at FROM river_job WHERE id=?`, firstStamp.JobID).Scan(ctx, &firstStamp.AttemptedAt); err != nil {
			t.Fatalf("read first lyrics execution: %v", err)
		}
		staleCtx := deliverydiagnostic.WithExecutionStamp(ctx, firstStamp)
		stale := persistence.PublicationPreparedLyrics{Source: "lrclib", Lyrics: resolved, SHA256: lyricsSHA256(resolved)}
		race := &beforeLyricsRiverMilestone{change: func(ctx context.Context) error {
			_, err := db.ExecContext(ctx, `UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=?`, firstStamp.JobID)
			return err
		}}
		racingManager := persistence.NewSetupManagerRepository(db.WithQueryHook(race))
		if changed, err := racingManager.CompletePublicationLyricsLookup(staleCtx, lookup.OperationID, firstStamp.JobID, firstStamp.Attempt, stale); err != nil ||
			changed || !race.fired || race.err != nil {
			t.Fatalf("late same-attempt completion changed=%t err=%v; replacement fired=%t err=%v", changed, err, race.fired, race.err)
		}
		if claimed, err := manager.ClaimPublicationLyricsLookupDelivery(staleCtx, lookup.OperationID, firstStamp.JobID, firstStamp.Attempt); err != nil || claimed != nil {
			t.Fatalf("same-attempt stale claim: row=%+v err=%v", claimed, err)
		}
		if changed, err := manager.CompletePublicationLyricsLookup(staleCtx, lookup.OperationID, firstStamp.JobID, firstStamp.Attempt, stale); err != nil || changed {
			t.Fatalf("same-attempt stale completion changed=%t err=%v", changed, err)
		}
		if changed, err := manager.FailPublicationLyricsLookup(staleCtx, lookup.OperationID, firstStamp.JobID, firstStamp.Attempt, "lyrics_lookup_failed", deliverydiagnostic.Facts{}); err != nil || changed {
			t.Fatalf("same-attempt stale failure changed=%t err=%v", changed, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET attempt=2,attempted_at=now() WHERE id=?`, *operation.RiverJobID); err != nil {
			t.Fatalf("start rescued lyrics preparation River delivery: %v", err)
		}
		// A rescued delivery can advance the River attempt while an older attempt
		// is still finishing. Neither terminal transition may accept that stale
		// attempt.
		if changed, err := manager.CompletePublicationLyricsLookup(ctx, lookup.OperationID, *operation.RiverJobID, 1, stale); err != nil || changed {
			t.Fatalf("stale completion changed=%t err=%v", changed, err)
		}
		if changed, err := manager.FailPublicationLyricsLookup(ctx, lookup.OperationID, *operation.RiverJobID, 1, "lyrics_lookup_failed", deliverydiagnostic.Facts{}); err != nil || changed {
			t.Fatalf("stale failure changed=%t err=%v", changed, err)
		}
		var beforeAttempt string
		if err := db.NewRaw(`SELECT state FROM publication_lyrics_lookup WHERE lookup_key=?`, lookup.Key).Scan(ctx, &beforeAttempt); err != nil || beforeAttempt != persistence.PublicationLyricsLookupRunning {
			t.Fatalf("stale terminal transition changed row state=%q err=%v", beforeAttempt, err)
		}
		remote := &publicationLyricsLookupFixture{result: lrclib.LookupResult{Outcome: lrclib.LookupInstrumental}}
		workerPublications := NewLibraryPublications(manager, registry, libraryPublicationTestInserter{}, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}).
			WithLyricsResolver(NewPublicationLyricsResolver(registry, remote)).
			WithPublicationCommands(audioDeliveryTestCommands{})
		setDuration("2.000000")
		if err := workerPublications.PreparePublicationLyricsDelivery(ctx, lookup.OperationID, *operation.RiverJobID, 2); err != nil {
			t.Fatalf("settle stale lyrics preparation delivery: %v", err)
		}
		staleOperation, err := manager.GetOperation(ctx, lookup.OperationID)
		if err != nil || staleOperation.State != "failed" || staleOperation.SafeError == nil || *staleOperation.SafeError != "lyrics_input_changed" || len(remote.metadata) != 0 {
			t.Fatalf("stale lyrics command was not rejected before HTTP: operation=%+v requests=%d error=%v", staleOperation, len(remote.metadata), err)
		}
		changed, err := publications.prepareRetainedSourceRepublish(ctx, releaseID, current.PositionID, firstPublicationPreviewModeOrdinary)
		if err != nil || changed.LyricsLookupKey == lookup.Key {
			t.Fatalf("duration change did not invalidate the lookup: %v", err)
		}
		changedConfirmation := confirmation
		changedConfirmation.PreviewDigest = changed.Preview.ContextDigest
		_, err = publications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, current.PositionID, changedConfirmation)
		var replacement *PublicationLyricsPendingError
		if !errors.As(err, &replacement) || replacement.OperationID == lookup.OperationID {
			t.Fatalf("replace failed lyrics preparation: %v", err)
		}
		lookup.OperationID = replacement.OperationID
		operation, err = manager.GetOperation(ctx, lookup.OperationID)
		if err != nil || operation == nil || operation.RiverJobID == nil {
			t.Fatalf("read replacement lyrics operation: %+v, %v", operation, err)
		}
		testPublicationLyricsFailureDiagnostic(t, ctx, db, publications, operation)
		exhausted, err := publications.prepareRetainedSourceRepublish(ctx, releaseID, current.PositionID, firstPublicationPreviewModeOrdinary)
		if err != nil || exhausted.LyricsLookupKey != changed.LyricsLookupKey ||
			exhausted.LyricsPlan.State != "absent" || exhausted.LyricsPlan.WarningCode != "lyrics_lookup_failed" {
			t.Fatalf("exhausted lyrics lookup: %+v, %v", exhausted.LyricsPlan, err)
		}
		// With no audio or tag changes, confirmation must retry the failed key
		// without admitting a rewrite. A successful instrumental result is final.
		retryConfirmation := changedConfirmation
		retryConfirmation.PreviewDigest = exhausted.Preview.ContextDigest
		id, err := workerPublications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, current.PositionID, retryConfirmation)
		var retry *PublicationLyricsPendingError
		if id != uuid.Nil || !errors.As(err, &retry) || retry.OperationID == uuid.Nil || retry.OperationID == operation.ID {
			t.Fatalf("retry failed lyrics lookup = %s, %v, comparison = %+v", id, err, exhausted.Preview.CurrentComparison)
		}
		retried, err := manager.ReadPublicationLyricsLookup(ctx, changed.LyricsLookupKey)
		if err != nil || retried == nil || retried.State != persistence.PublicationLyricsLookupQueued || retried.OperationID != retry.OperationID {
			t.Fatalf("requeued lyrics lookup = %+v, %v", retried, err)
		}
		retryOperation, err := manager.GetOperation(ctx, retry.OperationID)
		if err != nil || retryOperation == nil || retryOperation.RiverJobID == nil {
			t.Fatalf("read lyrics retry operation: %+v, %v", retryOperation, err)
		}
		deliver := func(op *persistence.Operation) {
			t.Helper()
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, *op.RiverJobID); err != nil {
				t.Fatal(err)
			}
			if err := workerPublications.PreparePublicationLyricsDelivery(ctx, op.ID, *op.RiverJobID, 1); err != nil {
				t.Fatalf("execute lyrics preparation delivery: %v", err)
			}
		}
		deliver(retryOperation)
		unchanged, err := workerPublications.prepareRetainedSourceRepublish(ctx, releaseID, current.PositionID, firstPublicationPreviewModeOrdinary)
		if err != nil || unchanged.LyricsLookupKey != changed.LyricsLookupKey ||
			unchanged.LyricsPlan.State != "absent" || unchanged.LyricsPlan.WarningCode != "lyrics_instrumental" {
			t.Fatalf("successful retry preview = %+v, %v", unchanged.LyricsPlan, err)
		}
		retryConfirmation.PreviewDigest = unchanged.Preview.ContextDigest
		if _, err := workerPublications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, current.PositionID, retryConfirmation); !errors.Is(err, errSourceRepublishUnchanged) {
			t.Fatalf("confirm unchanged instrumental result: %v", err)
		}
		want := lrclib.Metadata{Artist: "Artist", Title: "Published track", Album: "preparation fixture", Duration: 2}
		if len(remote.metadata) != 1 || remote.metadata[0] != want {
			t.Fatalf("lyrics requests after retry and reuse = %+v, want only %+v", remote.metadata, want)
		}
		remote.result = lrclib.LookupResult{Found: true, Lyrics: resolved}
		setDuration("1.000000")
		_, err = publications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, current.PositionID, confirmation)
		replacement = nil
		if !errors.As(err, &replacement) || replacement.OperationID == lookup.OperationID {
			t.Fatalf("resume original lyrics query: %v", err)
		}
		lookup.OperationID = replacement.OperationID
		operation, err = manager.GetOperation(ctx, lookup.OperationID)
		if err != nil || operation == nil || operation.RiverJobID == nil {
			t.Fatalf("read new lyrics operation: %+v, %v", operation, err)
		}
		terminalJobID := *operation.RiverJobID
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, terminalJobID); err != nil {
			t.Fatalf("discard lyrics delivery: %v", err)
		}
		race = &beforeLyricsRiverMilestone{change: func(ctx context.Context) error {
			_, err := db.ExecContext(ctx, `UPDATE river_job SET state='available',finalized_at=NULL WHERE id=?`, terminalJobID)
			return err
		}}
		racingManager = persistence.NewSetupManagerRepository(db.WithQueryHook(race))
		if err := racingManager.RecoverPublicationLyricsLookups(ctx, terminalJobID, libraryPublicationTestInserter{}); err != nil || !race.fired || race.err != nil {
			t.Fatalf("recover concurrently retried lyrics delivery: %v; retry fired=%t err=%v", err, race.fired, race.err)
		}
		stillQueued, err := manager.ReadPublicationLyricsLookup(ctx, lookup.Key)
		if err != nil || stillQueued == nil || stillQueued.State != persistence.PublicationLyricsLookupQueued {
			t.Fatalf("terminal recovery displaced a retry: %+v, %v", stillQueued, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, terminalJobID); err != nil {
			t.Fatalf("discard retried lyrics delivery: %v", err)
		}
		if err := manager.RecoverPublicationLyricsLookups(ctx, terminalJobID, libraryPublicationTestInserter{}); err != nil {
			t.Fatalf("recover terminal lyrics delivery: %v", err)
		}
		terminalOperation, err := manager.GetOperation(ctx, lookup.OperationID)
		if err != nil || terminalOperation == nil || terminalOperation.State != "failed" ||
			terminalOperation.RiverJobID == nil || *terminalOperation.RiverJobID != terminalJobID ||
			terminalOperation.SafeError == nil || *terminalOperation.SafeError != "lyrics_lookup_delivery_ended" {
			t.Fatalf("recovered terminal lyrics operation: %+v, %v", terminalOperation, err)
		}
		terminalLookup, err := manager.ReadPublicationLyricsLookup(ctx, lookup.Key)
		if err != nil || terminalLookup == nil || terminalLookup.State != persistence.PublicationLyricsLookupFailed ||
			terminalLookup.OperationID != lookup.OperationID || terminalLookup.SafeError != "lyrics_lookup_delivery_ended" {
			t.Fatalf("recovered terminal lyrics lookup: %+v, %v", terminalLookup, err)
		}
		recovered, err := publications.prepareRetainedSourceRepublish(ctx, releaseID, current.PositionID, firstPublicationPreviewModeOrdinary)
		if err != nil || recovered.LyricsPlan.State != "absent" || recovered.LyricsPlan.WarningCode != "lyrics_lookup_failed" {
			t.Fatalf("discarded delivery blocked audio: %+v, %v", recovered.LyricsPlan, err)
		}
		_, err = publications.ensurePublicationLyricsPreparation(ctx, recovered)
		replacement = nil
		if !errors.As(err, &replacement) || replacement.OperationID == lookup.OperationID {
			t.Fatalf("replace recovered terminal lyrics preparation: %v", err)
		}
		lookup.OperationID = replacement.OperationID
		operation, err = manager.GetOperation(ctx, lookup.OperationID)
		if err != nil || operation == nil || operation.RiverJobID == nil {
			t.Fatalf("read post-recovery lyrics operation: %+v, %v", operation, err)
		}
		missingJobID := *operation.RiverJobID
		if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, missingJobID); err != nil {
			t.Fatal(err)
		}
		if err := manager.RecoverPublicationLyricsLookups(ctx, missingJobID, libraryPublicationTestInserter{}); err != nil {
			t.Fatal(err)
		}
		operation, err = manager.GetOperation(ctx, lookup.OperationID)
		if err != nil || operation == nil || operation.RiverJobID == nil || *operation.RiverJobID == missingJobID || operation.Attempt != 2 {
			t.Fatalf("recover deleted lyrics delivery: %+v, %v", operation, err)
		}
		deliver(operation)
		var settled struct {
			State   string `bun:"state"`
			Source  string `bun:"source"`
			Lyrics  string `bun:"lyrics"`
			SHAText string `bun:"sha256"`
		}
		if err := db.NewRaw(`SELECT state,source,lyrics,sha256 FROM publication_lyrics_lookup WHERE lookup_key=?`, lookup.Key).Scan(ctx, &settled); err != nil {
			t.Fatalf("read settled lyrics lookup: %v", err)
		}
		if settled.State != persistence.PublicationLyricsLookupReady || settled.Source != "lrclib" || settled.Lyrics != resolved || settled.SHAText != lyricsSHA256(resolved) {
			t.Fatalf("settled lyrics lookup = %+v", settled)
		}
		settledOperation, err := manager.GetOperation(ctx, lookup.OperationID)
		if err != nil || settledOperation == nil || settledOperation.State != "succeeded" || settledOperation.Stage != "lyrics_ready" {
			t.Fatalf("settled lyrics operation = %+v, %v", settledOperation, err)
		}
		if err := manager.DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		manager = persistence.NewSetupManagerRepository(db)
		if _, err := manager.GetOperation(ctx, lookup.OperationID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("lyrics operation after cleanup: %v", err)
		}
		cached, err := manager.ReadPublicationLyricsLookup(ctx, lookup.Key)
		if err != nil || cached == nil || cached.OperationID != uuid.Nil || cached.Lyrics != resolved {
			t.Fatalf("cached lyrics after cleanup: %v", err)
		}
		publications = NewLibraryPublications(manager, registry, libraryPublicationTestInserter{}, tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}).
			WithLyricsResolver(NewPublicationLyricsResolver(registry, remote)).
			WithPublicationCommands(audioDeliveryTestCommands{})
		if id, err := publications.ensurePublicationLyricsPreparation(ctx, prepared); id != uuid.Nil || !errors.Is(err, ErrPublicationLyricsNotPending) {
			t.Fatalf("repeated lyrics intent started delivery %v: %v", id, err)
		}
		resolvedPreview, err := publications.prepareRetainedSourceRepublish(ctx, releaseID, current.PositionID, firstPublicationPreviewModeOrdinary)
		if err != nil {
			t.Fatalf("prepare resolved lyrics republish: %v", err)
		}
		if resolvedPreview.Preview.LyricsPlan == nil || resolvedPreview.Preview.LyricsPlan.State != "value" ||
			resolvedPreview.Preview.LyricsPlan.Origin != "lrclib" || resolvedPreview.Preview.LyricsPlan.Lyrics != resolved {
			t.Fatalf("resolved lyrics preview = %+v", resolvedPreview.Preview.LyricsPlan)
		}
		if resolvedPreview.Preview.ContextDigest == prepared.Preview.ContextDigest {
			t.Fatal("resolved lyrics did not change the preview digest")
		}
		if _, err := publications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, current.PositionID, confirmation); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			t.Fatalf("stale pending digest after resolution = %v; want conflict", err)
		}
		confirmation.PreviewDigest = resolvedPreview.Preview.ContextDigest
		confirmation.ExpectedGeneration = resolvedPreview.Preview.ConfirmationCapability.CurrentGeneration
		admitted, err := publications.AdmitSourceRepublishRetainingSelection(ctx, releaseID, current.PositionID, confirmation)
		if err != nil || admitted == uuid.Nil {
			t.Fatalf("admit resolved lyrics republish = %s, %v", admitted, err)
		}
		want.Duration = 1
		if len(remote.metadata) != 2 || remote.metadata[1] != want {
			t.Fatalf("lyrics requests after reuse = %+v, want one additional request for %+v", remote.metadata, want)
		}
		attempt, err := manager.ReadPublicationAttempt(ctx, admitted)
		if err != nil || attempt == nil {
			t.Fatalf("read admitted resolved lyrics attempt = %+v, %v", attempt, err)
		}
		input, err := persistence.DecodePublicationInputs(attempt.FrozenInputs)
		if err != nil || input.SourceRepublish == nil || input.SourceRepublish.Lyrics.State != "value" ||
			input.SourceRepublish.Lyrics.Origin != "lrclib" || input.SourceRepublish.Lyrics.Text != resolved {
			t.Fatalf("frozen resolved lyrics = %+v, %v", input.SourceRepublish, err)
		}
	}})
}

type beforeLyricsRiverMilestone struct {
	change func(context.Context) error
	fired  bool
	err    error
}

func (hook *beforeLyricsRiverMilestone) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if !hook.fired && strings.Contains(event.Query, "UPDATE river_job SET metadata=jsonb_set(metadata,'{melotrove_lyrics_lookup}'") {
		hook.fired = true
		changeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		hook.err = hook.change(changeCtx)
	}
	return ctx
}

func (*beforeLyricsRiverMilestone) AfterQuery(context.Context, *bun.QueryEvent) {}

func testPublicationLyricsFailureDiagnostic(t *testing.T, ctx context.Context, db *bun.DB, publications *LibraryPublications, operation *persistence.Operation) {
	t.Helper()
	stamp := deliverydiagnostic.ExecutionStamp{JobID: *operation.RiverJobID, Attempt: 1}
	if err := db.DB.QueryRowContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=$1
		RETURNING attempted_at`, stamp.JobID).Scan(&stamp.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	ctx, reported := deliverydiagnostic.WithOutcome(ctx)
	facts := deliverydiagnostic.Facts{Reason: "http_status", HTTPStatus: 503, Impact: deliverydiagnostic.ImpactFailed}
	const safe = "lyrics_lookup_failed"
	stale := stamp
	stale.AttemptedAt = stale.AttemptedAt.Add(-time.Second)
	if err := publications.FailPublicationLyrics(deliverydiagnostic.WithExecutionStamp(ctx, stale), operation.ID, stamp.JobID, stamp.Attempt, safe, facts); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("same-attempt stale execution failure = %v; want stamp rejection", err)
	}
	var opState, lookupState, stage, opSafe, warning string
	if err := db.DB.QueryRowContext(ctx, `SELECT op.state,l.state FROM operation op JOIN publication_lyrics_lookup l ON l.operation_id=op.id
		WHERE op.id=$1`, operation.ID).Scan(&opState, &lookupState); err != nil || opState != "queued" || lookupState != "queued" {
		t.Fatalf("stale failure did not roll back: operation=%q lookup=%q err=%v", opState, lookupState, err)
	}
	if outcome, ok := reported(); ok {
		t.Fatalf("reported rolled-back diagnostic: %+v", outcome)
	}

	ctx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
	if err := publications.FailPublicationLyrics(ctx, operation.ID, stamp.JobID, stamp.Attempt, safe, facts); err != nil {
		t.Fatalf("settle exhausted lyrics preparation: %v", err)
	}
	var saved deliverydiagnostic.ExecutionStamp
	var applicationAttempt int
	var businessFailed, terminalFailure bool
	var payload []byte
	err := db.DB.QueryRowContext(ctx, `SELECT op.state,l.state,op.stage,op.safe_error,l.warning_code,d.operation_attempt,
		d.river_job_id,d.river_attempt,d.river_attempted_at,d.business_failed,d.terminal_failure,d.facts
		FROM operation op JOIN publication_lyrics_lookup l ON l.operation_id=op.id
		JOIN operation_delivery_diagnostic d ON d.operation_id=op.id WHERE op.id=$1`, operation.ID).
		Scan(&opState, &lookupState, &stage, &opSafe, &warning, &applicationAttempt,
			&saved.JobID, &saved.Attempt, &saved.AttemptedAt, &businessFailed, &terminalFailure, &payload)
	if err != nil || opState != "failed" || lookupState != "failed" || stage != "lyrics_preparation_failed" ||
		opSafe != safe || warning != safe || !businessFailed || !terminalFailure || applicationAttempt != operation.Attempt ||
		saved.JobID != stamp.JobID || saved.Attempt != stamp.Attempt || !saved.AttemptedAt.Equal(stamp.AttemptedAt) {
		t.Fatalf("invalid terminal settlement: %s/%s stage=%q safe=%q warning=%q attempt=%d stamp=%+v business=%v terminal=%v err=%v",
			opState, lookupState, stage, opSafe, warning, applicationAttempt, saved, businessFailed, terminalFailure, err)
	}
	var actual deliverydiagnostic.Facts
	if err := json.Unmarshal(payload, &actual); err != nil || actual != facts {
		t.Fatalf("stored diagnostic = %s, %v; want %+v", payload, err, facts)
	}
	if outcome, ok := reported(); !ok || !deliverydiagnostic.FailureWasPersisted(ctx) || outcome != facts {
		t.Fatalf("reported diagnostic = %+v, %v; want committed %+v", outcome, ok, facts)
	}
}
