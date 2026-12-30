//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

type currentFirstCoverTestCommands struct{ audioDeliveryTestCommands }

func (currentFirstCoverTestCommands) RunFile(_ context.Context, request tools.FileCommandRequest) (PublicationCommandResult, error) {
	if request.Input == nil {
		return PublicationCommandResult{QuiescenceEstablished: true}, errors.New("missing borrowed audio input")
	}
	return PublicationCommandResult{QuiescenceEstablished: true, Output: []byte(`{
		"format":{"format_name":"flac"},
		"streams":[
			{"index":0,"codec_type":"audio","codec_name":"flac","channels":2,"channel_layout":"stereo","sample_rate":"48000","bits_per_raw_sample":"24"},
			{"index":1,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}}
		]
	}`)}, nil
}

// Scope the existing native-candidate fixture without running the unrelated
// matching pipeline. From preparation claim onwards all guards are real.
func (fixture *t11FirstPublication) enableCurrentFirstExecution(t *testing.T) {
	t.Helper()
	attempt := fixture.readAttempt(t)
	admitted, err := persistence.DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		t.Fatal(err)
	}
	var association uuid.UUID
	if err := fixture.db.NewRaw(`UPDATE track_source SET decision_method='automatic',decision_origin='matching'
		WHERE track_id=? AND media_variant_id=? RETURNING id`, fixture.trackID, fixture.variantID).Scan(fixture.ctx, &association); err != nil {
		t.Fatal(err)
	}
	if err := persistence.NewSettingsRepository(fixture.db).Set(fixture.ctx, settings.PublicationAutoCompleteAlbumsKey, "true"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := fixture.manager.ReadLibraryFirstPublicationContext(fixture.ctx, fixture.releaseID, fixture.positionID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Library.ActiveAttempt = nil
	runtime, err := fixture.registry.ReadPublicationPlanningSettings(fixture.ctx)
	if err != nil {
		t.Fatal(err)
	}
	choice := FirstPublicationSourceChoice{LocationID: admitted.Audio.LocationID, MediaVariantID: admitted.Audio.MediaVariantID, StreamIndex: admitted.Audio.AudioFacts.StreamIndex}
	preview, err := buildFirstPublicationPreviewSelected(snapshot, runtime, admitted.Tools, fixture.releaseID, fixture.positionID, &choice)
	if err != nil || len(preview.Blockers) != 0 {
		t.Fatalf("plan current FIRST fixture: %v, %v", preview.Blockers, err)
	}
	namespace, err := currentFirstPublicationNamespace(snapshot, runtime, preview)
	if err != nil {
		t.Fatal(err)
	}
	scope := persistence.CurrentFirstPublicationScope{
		Version: 1, PositionID: fixture.positionID, AssociationID: association, Namespace: *namespace,
		Album: persistence.PublicationAutoAlbumRequest{
			ApplyOperationID: uuid.New(), Delivery: uuid.New(), ReleaseID: fixture.releaseID, OutputEpoch: fixture.epoch,
			Scope: []persistence.PublicationAutoAlbumPosition{{PositionID: fixture.positionID, WorkIDs: []uuid.UUID{admitted.Audio.WorkID}}},
		},
	}
	encoded, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(fixture.ctx, `UPDATE track_publication_attempt SET current_first_scope=?::jsonb WHERE operation_id=?`,
		string(encoded), fixture.operationID); err != nil {
		t.Fatal(err)
	}
}

func (fixture *t11FirstPublication) replaceCurrentSourceLyrics(t *testing.T, lyrics string) {
	t.Helper()
	fixture.replaceCurrentSourceTags(t, map[string][]string{"LYRICS": {lyrics}, "ENCODEDBY": {"Current analysis encoder"}})
}

func (fixture *t11FirstPublication) replaceCurrentSourceTags(t *testing.T, values map[string][]string) {
	t.Helper()
	resultID := uuid.New()
	tags, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := persistence.DecodePublicationInputs(fixture.readAttempt(t).FrozenInputs)
	if err != nil || admitted.Audio == nil {
		t.Fatalf("read first source observation: %v", err)
	}
	if _, err := fixture.db.ExecContext(fixture.ctx, `INSERT INTO media_metadata_result
		(id,observed_tags,provenance,properties,observed_at,winning_result_id,applied_operation_id,cover_observed)
		SELECT ?,?::jsonb,'{}'::jsonb,'{}'::jsonb,now(),?,applied_operation_id,true FROM media_probe_result WHERE id=?`,
		resultID, string(tags), resultID, admitted.Audio.ProbeResultID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(fixture.ctx, `UPDATE track_source SET source_metadata_result_id=? WHERE track_id=? AND media_variant_id=?`,
		resultID, fixture.trackID, fixture.variantID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(fixture.ctx, `INSERT INTO source_analysis_step
		(work_id,step,state,success_metadata_result_id,success_reuse_origin)
		SELECT work_id,'metadata','succeeded',?,'executed' FROM source_work_variant_identity WHERE media_variant_id=?
		ON CONFLICT (work_id,step) DO UPDATE SET success_metadata_result_id=excluded.success_metadata_result_id`,
		resultID, fixture.variantID); err != nil {
		t.Fatal(err)
	}
}

func TestCurrentFirstPreparationAdoptsReadyInputsAndReclaimsReservedFile(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		fixture.enableCurrentFirstExecution(t)
		fixture.replaceCurrentSourceLyrics(t, "[00:01.00]At worker start")
		library := persistence.NewLibraryRepository(fixture.db)
		derivatives := NewPublicationCoverDerivatives(library)
		covers := NewReleaseCovers(library).WithPublicationCoverDerivatives(derivatives)
		stagedCover, err := covers.Save(fixture.ctx, fixture.releaseID, 1, audioUpgradeImage(t, "image/png", color.RGBA{R: 255, A: 255}), "image/png")
		if err != nil || stagedCover.PendingGeneration == nil {
			t.Fatalf("stage new ready cover: %+v, %v", stagedCover, err)
		}
		selectedCover, err := library.ApplyPendingReleaseCover(fixture.ctx, fixture.releaseID, stagedCover.Revision, *stagedCover.PendingGeneration)
		if err != nil {
			t.Fatal(err)
		}
		runner := &t11TestRunner{delegate: currentFirstCoverTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("prepare current FIRST: %v", err)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx,
			`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, fixture.riverJobID); err != nil {
			t.Fatal(err)
		}
		attempt := fixture.readAttempt(t)
		if attempt == nil || attempt.PreparedCandidate == nil || attempt.CurrentFirstStart == nil ||
			attempt.CurrentFirstStart.Lyrics.Lyrics != "[00:01.00]At worker start" ||
			!slices.Equal(attempt.CurrentFirstStart.Inputs.DesiredTags["ENCODEDBY"], []string{"Current analysis encoder"}) ||
			attempt.PreparedCandidate.Result.InitialLyrics == nil || attempt.PreparedCandidate.Result.InitialLyrics.Source != "source" ||
			attempt.PreparedCandidate.Result.CoverEmbedding == nil || attempt.PreparedCandidate.Result.CoverEmbedding.RequestedGeneration != *stagedCover.PendingGeneration {
			t.Fatalf("prepared artifact did not bind worker-start lyrics and cover: %+v", attempt)
		}
		target := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		foreign := []byte("foreign target")
		if err := os.WriteFile(target, foreign, 0o600); err != nil {
			t.Fatal(err)
		}
		job := fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 1); err == nil {
			t.Fatal("installation replaced a foreign target")
		}
		if actual, err := os.ReadFile(target); err != nil || string(actual) != string(foreign) {
			t.Fatalf("foreign target changed: %q, %v", actual, err)
		}
		fixture.assertNoCurrent(t)
		var permitCount int
		if err := fixture.db.NewRaw(`SELECT count(*) FROM publication_prepared_install_permit WHERE operation_id=?`,
			fixture.operationID).Scan(fixture.ctx, &permitCount); err != nil || permitCount != 0 {
			t.Fatalf("definitive collision left a permit: count=%d, err=%v", permitCount, err)
		}
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
		// A new delivery must obtain its own permit. Let the native rename
		// succeed, then interrupt the result write rather than moving the file
		// under the already-aborted collision permit.
		if _, err := fixture.db.ExecContext(fixture.ctx, `
			CREATE FUNCTION reject_current_first_settlement() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'injected current first settlement failure'; END $$;
			CREATE TRIGGER reject_current_first_settlement BEFORE INSERT ON track_publication
			FOR EACH ROW EXECUTE FUNCTION reject_current_first_settlement()
		`); err != nil {
			t.Fatal(err)
		}
		job = fixture.startInstall(t, 2)
		installErr := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 2)
		if installErr == nil || !strings.Contains(installErr.Error(), "injected current first settlement failure") {
			t.Fatalf("interrupted install = %v, want failed settlement after native rename", installErr)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx, `
			DROP TRIGGER reject_current_first_settlement ON track_publication;
			DROP FUNCTION reject_current_first_settlement()
		`); err != nil {
			t.Fatal(err)
		}
		fixture.replaceCurrentSourceLyrics(t, "[00:01.00]Too late for this artifact")
		next, err := covers.Save(fixture.ctx, fixture.releaseID, selectedCover.Revision, audioUpgradeImage(t, "image/png", color.RGBA{B: 255, A: 255}), "image/png")
		if err != nil || next.PendingGeneration == nil {
			t.Fatalf("stage next cover: %+v, %v", next, err)
		}
		if _, err := library.ApplyPendingReleaseCover(fixture.ctx, fixture.releaseID, next.Revision, *next.PendingGeneration); err != nil {
			t.Fatal(err)
		}
		job = fixture.startInstall(t, 3)
		restarted := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		if err := restarted.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 3); err != nil {
			t.Fatalf("reclaim reserved native file: %v", err)
		}
		fixture.assertCurrent(t, attempt)
		reopened := persistence.NewSetupManagerRepository(fixture.db)
		if err := reopened.DeleteSucceededBefore(fixture.ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := reopened.GetOperation(fixture.ctx, fixture.operationID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("get publication operation after cleanup: %v, want sql.ErrNoRows", err)
		}
		snapshot, err := reopened.ReadLibraryPublicationContext(fixture.ctx, fixture.releaseID, fixture.positionID)
		if err != nil || snapshot.Current == nil || snapshot.Current.CoverEmbedding == nil ||
			snapshot.Current.CoverEmbedding.RequestedGeneration != *stagedCover.PendingGeneration ||
			strings.Contains(string(snapshot.Current.Record.CoverEmbedding), "receipt_operation_id") {
			t.Fatalf("recovered cover after cleanup: %v", err)
		}
		if runner.encodeCalls() != 1 {
			t.Fatalf("recovery launched %d encodes; want 1", runner.encodeCalls())
		}
	})
}

func TestCurrentFirstPreparationConflictsOnPostStartChange(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		fixture.enableCurrentFirstExecution(t)
		fixture.replaceCurrentSourceLyrics(t, "[00:01.00]Started value")
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}, started: make(chan struct{}, 1), release: make(chan struct{})}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		ctx, cancel := context.WithTimeout(fixture.ctx, 10*time.Second)
		defer cancel()
		result := make(chan error, 1)
		go func() {
			result <- executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1)
		}()
		select {
		case <-runner.started:
		case err := <-result:
			t.Fatalf("preparation never began: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		fixture.replaceCurrentSourceLyrics(t, "[00:01.00]Different after start")
		close(runner.release)
		var canceled *river.JobCancelError
		if err := <-result; !errors.Is(err, persistence.ErrPublicationAdmissionConflict) || errors.As(err, &canceled) {
			t.Fatalf("post-start change = %v, want retryable conflict", err)
		}
		attempt := fixture.readAttempt(t)
		if attempt == nil || attempt.PreparedCandidate != nil {
			t.Fatalf("conflicting preparation committed candidate: %+v", attempt)
		}
		fixture.assertNoCurrent(t)
		fixture.startRiverJob(t, fixture.riverJobID, 2, publication.PreparationQueue)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 2); err != nil {
			t.Fatalf("retry preparation with current inputs: %v", err)
		}
		attempt = fixture.readAttempt(t)
		if attempt == nil || attempt.PreparedCandidate == nil || attempt.CurrentFirstStart == nil ||
			attempt.CurrentFirstStart.Lyrics.Lyrics != "[00:01.00]Different after start" {
			t.Fatalf("retry did not prepare current lyrics: %+v", attempt)
		}
	})
}

func TestAutomaticFirstRestartsPrivateCandidateWithCurrentInputs(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		fixture.enableCurrentFirstExecution(t)
		fixture.replaceCurrentSourceLyrics(t, "[00:01.00]First worker read")
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		first := fixture.readAttempt(t)
		if first.CurrentFirstStart == nil || first.CurrentFirstStart.Lyrics.Lyrics != "[00:01.00]First worker read" {
			t.Fatalf("first candidate did not bind source lyrics: %+v", first.CurrentFirstStart)
		}
		fixture.replaceCurrentSourceTags(t, map[string][]string{
			"ARTIST": {"Local A", "Local B"}, "TITLE": {"Local title", "Other title"},
		})
		job := fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 1); err != nil {
			t.Fatalf("stale automatic candidate did not schedule fresh preparation: %v", err)
		}
		fixture.assertNoCurrent(t)
		fixture.reload(t)
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		current := fixture.readAttempt(t)
		if current == nil || current.PreparedCandidate == nil || current.CurrentFirstStart == nil ||
			current.CurrentFirstStart.Lyrics.Source != "none" || current.CurrentFirstStart.Lyrics.Lyrics != "" ||
			current.PreparedCandidate.Result.InitialLyrics == nil || current.PreparedCandidate.Result.InitialLyrics.Source != "none" ||
			current.CandidateGeneration != first.CandidateGeneration {
			t.Fatalf("automatic preparation did not retain the grant and use current inputs: %+v", current)
		}
		job = fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 1); err != nil {
			t.Fatal(err)
		}
		fixture.assertCurrent(t, current)
	})
}

func TestExplicitFirstRestartsPrivateCandidateWithCurrentInputsAtSameTarget(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		queued := fixture.readAttempt(t)
		if queued.CurrentFirstScope == nil || queued.CurrentFirstScope.ExplicitReleaseID != fixture.releaseID {
			t.Fatalf("explicit first publication has no durable grant: %+v", queued)
		}
		fixture.replaceCurrentSourceLyrics(t, "[00:01.00]First worker read")
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("prepare explicit first publication: %v", err)
		}
		prepared := fixture.readAttempt(t)
		if prepared.CurrentFirstStart == nil || prepared.PreparedCandidate == nil ||
			prepared.CurrentFirstStart.Lyrics.Lyrics != "[00:01.00]First worker read" {
			t.Fatalf("first candidate has wrong lyrics plan: %+v", prepared)
		}
		fixture.replaceCurrentSourceLyrics(t, "[00:01.00]After handoff")
		if err := persistence.NewSettingsRepository(fixture.db).Set(fixture.ctx, settings.PublicationPathTemplateKey, "Retarget/{TRACK_NAME}.{EXT}"); err != nil {
			t.Fatal(err)
		}
		job := fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 1); err != nil {
			t.Fatalf("restart preparation of stale private candidate: %v", err)
		}
		fixture.assertNoCurrent(t)
		fixture.reload(t)
		if fixture.target != prepared.PreparedCandidate.Result.Observation.RelativePath {
			t.Fatalf("explicit publication changed its confirmed target: %q", fixture.target)
		}
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("reprepare explicit first publication: %v", err)
		}
		replacement := fixture.readAttempt(t)
		if replacement.CurrentFirstStart == nil || replacement.CurrentFirstStart.Lyrics.Lyrics != "[00:01.00]After handoff" {
			t.Fatalf("replacement candidate did not reread lyrics: %+v", replacement)
		}
		job = fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 1); err != nil {
			t.Fatalf("install current explicit candidate: %v", err)
		}
		fixture.assertCurrent(t, replacement)
		if runner.encodeCalls() != 2 {
			t.Fatalf("encode calls = %d, want one for each genuinely different plan", runner.encodeCalls())
		}
	})
}

func TestCurrentFirstReturnsToDispatcherAfterAlbumRetired(t *testing.T) {
	t.Parallel()
	t.Run("previously consumed", func(t *testing.T) { testCurrentFirstAlbumHandback(t, false, false) })
	t.Run("manual sibling", func(t *testing.T) { testCurrentFirstAlbumHandback(t, true, false) })
	t.Run("revoked with manual sibling", func(t *testing.T) { testCurrentFirstAlbumHandback(t, true, true) })
}

func testCurrentFirstAlbumHandback(t *testing.T, manual, revoked bool) {
	t.Helper()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		fixture.enableCurrentFirstExecution(t)
		fixture.replaceCurrentSourceLyrics(t, "[00:01.00]Ready")
		attempt := fixture.readAttempt(t)
		scope := attempt.CurrentFirstScope
		sibling, manualID, manualTrackID := uuid.New(), uuid.New(), uuid.New()
		if manual {
			// The dispatcher visits this sibling first. Our test supplies the
			// live release and source facts, not an entire provider catalog.
			scope.Album.Scope = append([]persistence.PublicationAutoAlbumPosition{{
				PositionID: manualID, WorkIDs: scope.Album.PositionWorkIDs(fixture.positionID),
			}}, scope.Album.Scope...)
		}
		scope.Album.Scope = append(scope.Album.Scope, persistence.PublicationAutoAlbumPosition{PositionID: sibling, WorkIDs: []uuid.UUID{uuid.New()}})
		encoded, err := json.Marshal(scope)
		if err != nil {
			t.Fatal(err)
		}
		groupID, runID := uuid.New(), uuid.New()
		if err := fixture.db.RunInTx(fixture.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			// Supply only the matching authority consumed by the dispatcher;
			// the fixture does not simulate the older matching acquisition jobs.
			statements := []struct {
				query string
				args  []any
			}{
				{`SET LOCAL session_replication_role=replica`, nil},
				{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
					VALUES (?,'matching_apply_v1','succeeded','applied',jsonb_build_object(
						'evaluation_revision','fixture','group_id',?::text,'parent_run_id',?::text),now())`,
					[]any{scope.Album.ApplyOperationID, groupID, runID}},
				{`INSERT INTO incoming_group(id,revision) VALUES (?,'fixture')`, []any{groupID}},
				{`INSERT INTO incoming_matching_generation(group_id,high_water,current_run_id,committed_current_artist_order)
					VALUES (?,1,?,1)`, []any{groupID, runID}},
				{`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation)
					VALUES (?,?,'fixture',1)`, []any{runID, groupID}},
				{`INSERT INTO incoming_match_evaluation(group_id,group_revision,groups_revision,grouping_epoch,
					provider_source_id,provider_id,provider_configuration_identity,evaluation_revision,
					target_run_id,fence_version,result_kind,calc_order,current_artist_input)
					VALUES (?,'fixture','fixture',0,?,?,'fixture','fixture',?,3,?,1,jsonb_build_object(
						'recovery',false,'release_ids','[]'::jsonb,'active_group_revision','fixture','target_sha256',repeat('0',64),
						'effective_graph_sha256',repeat('0',64)))`, []any{groupID, uuid.New(), uuid.New(), runID, persistence.MatchingArtistCurrentResultKind}},
				{`INSERT INTO matching_apply_request(apply_operation_id,group_id,parent_run_id,evaluation_revision,schema_version)
					VALUES (?,?,?,'fixture',?)`, []any{scope.Album.ApplyOperationID, groupID, runID, persistence.CurrentArtistApplySchemaVersion}},
				{`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome) VALUES (?,?,'applied')`,
					[]any{scope.Album.ApplyOperationID, groupID}},
				{`INSERT INTO scan_pipeline_album(apply_operation_id,job_id,completed_at) VALUES (?,?,now())`,
					[]any{scope.Album.ApplyOperationID, fixture.riverJobID}},
				{`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES (?,?)`,
					[]any{scope.Album.ApplyOperationID, fixture.operationID}},
				{`INSERT INTO automatic_publication_outcome(apply_operation_id,output_epoch,release_id,position_id,state,publication_operation_id)
					VALUES (?,?,?,?,'admitted',?)`, []any{scope.Album.ApplyOperationID, scope.Album.OutputEpoch,
					scope.Album.ReleaseID, fixture.positionID, fixture.operationID}},
				{`UPDATE incoming_grouping_state SET needs_refresh=false`, nil},
				{`UPDATE track_publication_attempt SET current_first_scope=?::jsonb WHERE operation_id=?`, []any{string(encoded), fixture.operationID}},
			}
			for _, statement := range statements {
				if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
					return err
				}
			}
			if manual {
				if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title,metadata)
					VALUES (?,'Manual sibling','{"artist_credit_origin":{"version":1,"kind":"provider_position"}}')`, manualTrackID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
					INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,1) RETURNING release_id, medium
				), fixture_medium AS (
					INSERT INTO release_medium(release_id,medium)
					SELECT DISTINCT release_id, medium FROM fixture_position
					ON CONFLICT (release_id,medium) DO NOTHING
				) SELECT 1 FROM fixture_position`,
					manualID, fixture.releaseID, manualTrackID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
					VALUES (?,?,?,true,true,'manual','{}')`, uuid.New(), manualTrackID, fixture.variantID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO track_artist(track_id,artist_id,position,name,name_join_phrase)
					VALUES (?,?,0,'Artist','')`, manualTrackID, fixture.artistID); err != nil {
					return err
				}
				rawScope, err := json.Marshal(scope.Album.Scope)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO publication_automatic_album(apply_operation_id,output_epoch,release_id,album_delivery,scope)
					VALUES (?,?,?,?,?::jsonb)`,
					scope.Album.ApplyOperationID, scope.Album.OutputEpoch, scope.Album.ReleaseID, scope.Album.Delivery, string(rawScope)); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO publication_automatic_album_position
					(apply_operation_id,album_delivery,position_id,done) VALUES (?,?,?,true),(?,?,?,true)`,
					scope.Album.ApplyOperationID, scope.Album.Delivery, fixture.positionID,
					scope.Album.ApplyOperationID, scope.Album.Delivery, sibling); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE scan_pipeline_album SET completed_at=NULL WHERE apply_operation_id=?`,
					scope.Album.ApplyOperationID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed retained matching authority: %v", err)
		}
		settleManual := func(delivery uuid.UUID) {
			t.Helper()
			request, err := fixture.manager.ReadPublicationAutoAlbumDelivery(fixture.ctx, scope.Album.ApplyOperationID, delivery)
			if err != nil || request == nil {
				t.Fatalf("read live dispatcher demand: %+v, %v", request, err)
			}
			decision := fixture.publications.AdmitAutomaticAlbum(fixture.ctx, *request)
			var proposed *AutomaticAlbumManualDecision
			if !errors.As(decision, &proposed) || proposed.Failure.PositionID != manualID ||
				proposed.Failure.Reason != persistence.ScanPipelineAutomaticAlbumManualSourceRequired {
				t.Fatalf("dispatcher did not independently classify the manual sibling: %v", decision)
			}
			if settled, err := fixture.publications.SettleAutomaticAlbumManualDecision(fixture.ctx, proposed); err != nil || !settled {
				t.Fatalf("settle exact manual sibling: %t, %v", settled, err)
			}
		}
		assertManualTerminal := func() {
			t.Helper()
			var exact bool
			if err := fixture.db.NewRaw(`SELECT completed_at IS NOT NULL AND NOT failed
					AND manual_failure_reason=? AND manual_failure_release_id=? AND manual_failure_position_id=?
				FROM scan_pipeline_album WHERE apply_operation_id=?`, persistence.ScanPipelineAutomaticAlbumManualSourceRequired,
				fixture.releaseID, manualID, scope.Album.ApplyOperationID).Scan(fixture.ctx, &exact); err != nil || !exact {
				t.Fatalf("exact manual terminal was not preserved: %t, %v", exact, err)
			}
		}
		assertManualOutcome := func() {
			t.Helper()
			var blocked bool
			if err := fixture.db.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM automatic_publication_outcome WHERE apply_operation_id=? AND output_epoch=? AND release_id=?
					AND position_id=? AND state='blocked' AND reason=? AND publication_operation_id IS NULL
			)`, scope.Album.ApplyOperationID, scope.Album.OutputEpoch, fixture.releaseID, manualID,
				persistence.ScanPipelineAutomaticAlbumManualSourceRequired).Scan(fixture.ctx, &blocked); err != nil || !blocked {
				t.Fatalf("manual sibling outcome was not preserved: %t, %v", blocked, err)
			}
		}
		if manual {
			settleManual(scope.Album.Delivery)
			assertManualTerminal()
			assertManualOutcome()
			// A group mode change does not revoke sources already accepted in
			// the receipt. Handback must still revalidate those exact sources.
			if _, err := fixture.db.ExecContext(fixture.ctx, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision)
				VALUES (?,'manual',1)`, groupID); err != nil {
				t.Fatal(err)
			}
		}
		if revoked {
			if err := persistence.NewSettingsRepository(fixture.db).Set(fixture.ctx, settings.PublicationAutoCompleteAlbumsKey, "false"); err != nil {
				t.Fatal(err)
			}
		}
		if err := persistence.NewSettingsRepository(fixture.db).Set(fixture.ctx, settings.PublicationPathTemplateKey, "New/{TRACK_NAME}.{EXT}"); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		const foreign = "existing foreign output"
		if err := os.WriteFile(target, []byte(foreign), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		stamp := deliverydiagnostic.ExecutionStamp{
			JobID: fixture.riverJobID, Attempt: 1, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
		}
		if _, err := fixture.db.ExecContext(fixture.ctx, `UPDATE river_job SET attempted_at=? WHERE id=?`, stamp.AttemptedAt, stamp.JobID); err != nil {
			t.Fatal(err)
		}
		wantReason := "inputs_changed"
		if revoked {
			wantReason = "reason_unknown"
		}
		for i := 0; i < 2; i++ {
			ctx, outcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(fixture.ctx, stamp))
			if err := executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, stamp.JobID, stamp.Attempt); err != nil {
				t.Fatalf("return superseded worker to dispatcher: %v", err)
			}
			if facts, ok := outcome(); i == 0 && (!ok || facts.Reason != wantReason || !deliverydiagnostic.FailureWasPersisted(ctx)) ||
				i == 1 && ok {
				t.Fatalf("delivery %d reported %+v (present %t, persisted %t)", i, facts, ok, deliverydiagnostic.FailureWasPersisted(ctx))
			}
		}
		if runner.encodeCalls() != 0 || fixture.readAttempt(t) != nil {
			t.Fatal("returned preparation encoded or retained its old attempt")
		}
		var retainedAuthority bool
		if err := fixture.db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM publication_namespace_reservation WHERE position_id=? AND generation=?
		) OR EXISTS (
			SELECT 1 FROM publication_source_hold WHERE operation_id=?
		) OR EXISTS (
			SELECT 1 FROM operation_tool_read_hold WHERE operation_id=?
		)`, fixture.positionID, attempt.CandidateGeneration, fixture.operationID, fixture.operationID).
			Scan(fixture.ctx, &retainedAuthority); err != nil || retainedAuthority {
			t.Fatalf("returned attempt retained publication authority: %t, %v", retainedAuthority, err)
		}
		fixture.assertNoCurrent(t)
		if contents, err := os.ReadFile(target); err != nil || string(contents) != foreign {
			t.Fatalf("stale worker touched reserved output: %q, %v", contents, err)
		}
		var staleEdge bool
		if err := fixture.db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM scan_pipeline_publication WHERE parent_operation_id=? AND operation_id=?
		)`, scope.Album.ApplyOperationID, fixture.operationID).Scan(fixture.ctx, &staleEdge); err != nil || staleEdge != revoked {
			t.Fatalf("returned attempt scan attribution = %t, want %t; %v", staleEdge, revoked, err)
		}
		old, err := fixture.manager.GetOperation(fixture.ctx, fixture.operationID)
		if err != nil || old.State != "failed" || old.Stage != persistence.CurrentFirstPublicationReturnedStage {
			t.Fatalf("returned publication reported wrong outcome: %+v, %v", old, err)
		}
		var saved bool
		if err := fixture.db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=? AND operation_attempt=?
				AND river_job_id=? AND river_attempt=? AND river_attempted_at=? AND business_failed AND terminal_failure
				AND facts->>'delivery_reason'=?
		)`, old.ID, old.Attempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt, wantReason).Scan(fixture.ctx, &saved); err != nil || !saved {
			t.Fatalf("returned publication diagnostic saved = %t, %v", saved, err)
		}
		var superseded bool
		if err := fixture.db.NewRaw(`SELECT state='superseded' AND publication_operation_id IS NULL
			FROM automatic_publication_outcome WHERE apply_operation_id=? AND position_id=?`,
			scope.Album.ApplyOperationID, fixture.positionID).Scan(fixture.ctx, &superseded); err != nil || !superseded {
			t.Fatalf("returned position did not supersede its old admission: %t, %v", superseded, err)
		}
		if manual {
			assertManualOutcome()
		}
		var jobs int
		if err := fixture.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?`,
			(persistence.PublicationAutoAlbumArgs{}).Kind(), scope.Album.ApplyOperationID.String()).Scan(fixture.ctx, &jobs); err != nil {
			t.Fatal(err)
		}
		if revoked {
			assertManualTerminal()
			var remains bool
			if err := fixture.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=?)`,
				scope.Album.ApplyOperationID).Scan(fixture.ctx, &remains); err != nil || remains || jobs != 0 {
				t.Fatalf("revoked grant rearmed: remains=%t, jobs=%d, err=%v", remains, jobs, err)
			}
			return
		}
		if jobs != 1 {
			t.Fatalf("successor jobs = %d, want one", jobs)
		}
		var delivery uuid.UUID
		if err := fixture.db.NewRaw(`SELECT album_delivery FROM publication_automatic_album WHERE apply_operation_id=?
			AND EXISTS (
				SELECT 1 FROM jsonb_array_elements(scope) slot
				WHERE slot->>'position_id'=? AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
					WHERE p.apply_operation_id=publication_automatic_album.apply_operation_id AND p.position_id::text=slot->>'position_id')
			)
			AND NOT EXISTS (
				SELECT 1 FROM jsonb_array_elements(scope) slot
				WHERE slot->>'position_id'<>? AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
					WHERE p.apply_operation_id=publication_automatic_album.apply_operation_id
						AND p.position_id::text=slot->>'position_id' AND p.done)
			)`,
			scope.Album.ApplyOperationID, fixture.positionID.String(), fixture.positionID.String()).Scan(fixture.ctx, &delivery); err != nil || delivery == scope.Album.Delivery {
			t.Fatalf("returned scoped demand = %s, %v", delivery, err)
		}
		if manual {
			// The test uses synthetic accepted sources, so finish the
			// returned slot as superseded and check the rebuilt scan summary.
			if err := fixture.manager.SettleAutomaticAlbumPlanner(fixture.ctx, scope.Album.ApplyOperationID, delivery, false, nil); err != nil {
				t.Fatal(err)
			}
			assertManualTerminal()
			assertManualOutcome()
		}
	})
}
