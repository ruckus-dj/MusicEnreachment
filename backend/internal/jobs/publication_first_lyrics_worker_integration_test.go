//go:build integration

package jobs

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestFirstLyricsResultCommitsWithDispatcherWakePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error { return nil }))
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.AutomaticAlbumFirstLyricsArgs]) error { return nil }))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	repository := persistence.NewSetupManagerRepository(db)
	applyID, editionID, trackID, posID, siblingID, publishedID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scanID, groupID := uuid.New(), uuid.New()
	releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, editionID.String())
	workID := uuid.New()
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO local_track(id,title,metadata)
			VALUES (?,'Exact lookup track','{"artist_credit_origin":{"version":1,"kind":"provider_position"}}')`, []any{trackID}},
		{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{posID, releaseID, trackID}},
		{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,1)`, []any{siblingID, releaseID, trackID}},
		{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,2)`, []any{publishedID, releaseID, trackID}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
			VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp()),
				(?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, []any{scanID, applyID}},
		{`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
			VALUES(?,1,clock_timestamp(),clock_timestamp())`, []any{scanID}},
		{`INSERT INTO scan_pipeline_match_request VALUES(?,1,?,1,false)`, []any{scanID, groupID}},
		{`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
			VALUES(?,1,?,clock_timestamp())`, []any{groupID, applyID}},
		{`UPDATE publication_automatic_album SET scope=(SELECT jsonb_agg(jsonb_build_object(
			'position_id',position_id,'provider_track_id',CAST(? AS text),'work_ids',jsonb_build_array(CAST(? AS text))) ORDER BY n)
			FROM (VALUES (1,CAST(? AS text)),(2,CAST(? AS text)),(3,CAST(? AS text))) AS x(n,position_id))
			WHERE apply_operation_id=?`, []any{uuid.Nil.String(), workID.String(), posID.String(), siblingID.String(), publishedID.String(), applyID}},
	} {
		if _, err := db.ExecContext(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	lookup := lrclib.Metadata{Artist: "Artist", Title: "Exact lookup track", Duration: 321.5}
	args := persistence.AutomaticAlbumFirstLyricsArgs{ApplyOperationID: applyID, Delivery: delivery, PositionID: posID, LookupKey: lookup.ExactLookupKey()}
	sibling := args
	sibling.PositionID = siblingID
	request := persistence.PublicationAutoAlbumRequest{ApplyOperationID: applyID, Delivery: delivery, ReleaseID: releaseID,
		Scope: []persistence.PublicationAutoAlbumPosition{
			{PositionID: posID, WorkIDs: []uuid.UUID{workID}}, {PositionID: siblingID, WorkIDs: []uuid.UUID{workID}},
			{PositionID: publishedID, WorkIDs: []uuid.UUID{workID}},
		},
	}
	if err := db.NewRaw(`UPDATE publication_automatic_album SET local_layout=jsonb_build_object(
		'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":0.7,"policy_version":"test"}'::jsonb,
		'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb), output_epoch=(
		SELECT output_epoch FROM publication_namespace_state WHERE singleton
	) WHERE apply_operation_id=? RETURNING output_epoch,local_layout`, applyID).Scan(ctx, &request.OutputEpoch, &request.LocalLayout); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO track_publication(position_id,epoch,generation,relative_path,
		ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
		VALUES (?,?,?,'already-published.flac','{}','{}','{}','{}',1,clock_timestamp())`,
		publishedID, request.OutputEpoch, uuid.New()); err != nil {
		t.Fatal(err)
	}
	lookups := []persistence.AutomaticAlbumFirstLyricsArgs{args, sibling}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, nil, client); err != nil || !enqueued {
		t.Fatalf("enqueue lookup: %t, %v", enqueued, err)
	}
	if pending, err := repository.HasAutomaticAlbumCurrentAssetDemand(ctx, applyID, delivery); err != nil || !pending {
		t.Fatalf("lookup was not recorded as durable demand: %t, %v", pending, err)
	}
	makeRunning := func(lookup persistence.AutomaticAlbumFirstLyricsArgs) persistence.AutomaticAlbumJobExecution {
		t.Helper()
		var execution persistence.AutomaticAlbumJobExecution
		if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
			WHERE kind=? AND args->>'position_id'=? AND args->>'lookup_key'=?
			RETURNING id,attempt,attempted_at`, lookup.Kind(), lookup.PositionID.String(), lookup.LookupKey).
			Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
			t.Fatal(err)
		}
		return execution
	}
	execution := makeRunning(args)
	if err := repository.RecoverTerminalAutomaticAlbumPlanners(ctx); err != nil {
		t.Fatal(err)
	}
	if err := InstallRiverTerminalTrigger(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	listenCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	listening, done := make(chan struct{}), make(chan struct{})
	recovered := make(chan error, 1)
	go func() {
		defer close(done)
		RunRiverTerminalListener(listenCtx, config, func(ctx context.Context, jobID int64) error {
			if jobID != execution.ID {
				return nil
			}
			err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, jobID, client)
			recovered <- err
			return err
		}, func(context.Context) error {
			select {
			case <-listening:
			default:
				close(listening)
			}
			return nil
		}, nil)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-listening:
	case <-listenCtx.Done():
		t.Fatal("terminal listener did not subscribe")
	}
	// No Work callback: the actual trigger must wake recovery.
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, execution.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-recovered:
		if err != nil {
			t.Fatal(err)
		}
	case <-listenCtx.Done():
		t.Fatal("cancelled lyrics delivery did not wake live recovery")
	}
	// Deliberately point attribution at the finalized child rather than its
	// dispatcher wake; sibling demand must hold the scan open either way.
	if _, err := db.ExecContext(ctx, `UPDATE scan_pipeline_album SET job_id=? WHERE apply_operation_id=?`, execution.ID, applyID); err != nil {
		t.Fatal(err)
	}
	inventory := persistence.NewSourceInventoryRepository(db)
	status, err := inventory.ReadScanPipelineStatus(ctx, scanID, 1)
	if err != nil || status.FinishedAt != nil || status.Publication.Pending != 2 || status.Publication.TerminalErrors != 0 || len(status.LyricsFailures) != 0 {
		t.Fatalf("finalized child froze or overcounted mixed scan demand: %+v, %v", status, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM track_publication WHERE position_id=?`, publishedID); err != nil {
		t.Fatal(err)
	}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, nil, client); err != nil || !enqueued {
		t.Fatalf("recheck mixed outstanding/exhausted positions: %t, %v", enqueued, err)
	}
	var stillPending bool
	if err := db.NewRaw(`SELECT completed_at IS NULL AND NOT failed FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).
		Scan(ctx, &stillPending); err != nil || !stillPending {
		t.Fatalf("first exhaustion prematurely settled a sibling: pending=%v, err=%v", stillPending, err)
	}
	var lookupJobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, args.Kind()).Scan(ctx, &lookupJobs); err != nil || lookupJobs != 2 {
		t.Fatalf("dispatcher duplicated a terminal or outstanding lookup budget: jobs=%d, err=%v", lookupJobs, err)
	}
	read := func() *persistence.PublicationFirstLyricsResult {
		t.Helper()
		result, err := repository.ReadPublicationFirstLyricsResult(ctx, posID, args.LookupKey)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	assertNoPublication := func() {
		t.Helper()
		var active bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=?)`, posID).Scan(ctx, &active); err != nil || active {
			t.Fatalf("lookup wrote a compute attempt: %v, %v", active, err)
		}
	}
	if result := read(); result != nil {
		t.Fatalf("failed producer left a fact: %+v", result)
	}
	assertNoPublication()

	noMatch := persistence.PublicationFirstLyricsResult{Outcome: lrclib.LookupNotFound}
	if err := repository.SavePublicationFirstLyricsResult(ctx, args, noMatch, prerequisiteFailInserter{}); err == nil {
		t.Fatal("expected dispatcher insertion failure")
	}
	if result := read(); result != nil {
		t.Fatalf("failed wake committed a fact: %+v", result)
	}
	if err := repository.SavePublicationFirstLyricsResult(ctx, args, noMatch, client); err != nil {
		t.Fatal(err)
	}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, nil, client); err != nil || !enqueued {
		t.Fatalf("dispatcher did not reuse the repaired result: %t, %v", enqueued, err)
	}
	siblingExecution := makeRunning(sibling)
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, siblingExecution.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, 0, client); err != nil {
		t.Fatal(err)
	}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, []persistence.AutomaticAlbumFirstLyricsArgs{sibling}, nil, client); err != nil || !enqueued {
		t.Fatalf("resume missing sibling lookup: %t, %v", enqueued, err)
	}
	replacement := makeRunning(sibling)
	if replacement.ID == siblingExecution.ID {
		t.Fatal("lost lyrics lookup reused a missing delivery")
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, replacement.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, replacement.ID, client); err != nil {
		t.Fatal(err)
	}
	var wakeID int64
	if err := db.NewRaw(`SELECT job.id FROM scan_pipeline_album album JOIN river_job job ON job.id=album.job_id
		WHERE album.apply_operation_id=? AND album.completed_at IS NULL AND job.kind=? AND job.queue=?
	`, applyID, (persistence.PublicationAutoAlbumArgs{}).Kind(), persistence.PublicationAutoAlbumQueue).Scan(ctx, &wakeID); err != nil || wakeID <= 0 {
		t.Fatalf("dispatcher wake not committed with fact: %d, %v", wakeID, err)
	}
	if err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, 0, prerequisiteFailInserter{}); err != nil {
		t.Fatalf("replayed catch-up attempted another wake: %v", err)
	}
	assertNoPublication()
	text := "[00:01.00] Different answer"
	digest := sha256.Sum256([]byte(text))
	different := persistence.PublicationFirstLyricsResult{Outcome: lrclib.LookupFound, Lyrics: &text, LyricsSHA256: digest[:]}
	if err := repository.SavePublicationFirstLyricsResult(ctx, args, different, client); err != nil {
		t.Fatal(err)
	}
	if result := read(); result == nil || result.Outcome != lrclib.LookupNotFound || result.Lyrics != nil {
		t.Fatalf("different writer overwrote the committed fact: %+v", result)
	}
	lookup.Duration++
	args.LookupKey = lookup.ExactLookupKey()
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, []persistence.AutomaticAlbumFirstLyricsArgs{args}, nil, client); err != nil || !enqueued {
		t.Fatalf("new exact lookup did not start: %t, %v", enqueued, err)
	}
	factExecution := makeRunning(args)
	var runningWake int64
	if err := db.NewRaw(`SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &runningWake); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, runningWake); err != nil {
		t.Fatal(err)
	}
	if err := repository.SavePublicationFirstLyricsResult(ctx, args, different, client); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &wakeID); err != nil || wakeID == runningWake {
		t.Fatalf("running dispatcher swallowed a later fact's wake: previous=%d wake=%d err=%v", runningWake, wakeID, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, factExecution.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, 0, client); err != nil {
		t.Fatal(err)
	}
	var factReconciled bool
	if err := db.NewRaw(`SELECT (position->'first_lyrics_lookup'->>'job_id')::bigint=0
		AND NOT COALESCE((position->'first_lyrics_lookup'->>'exhausted')::boolean,false)
		FROM publication_automatic_album album CROSS JOIN LATERAL jsonb_array_elements(album.scope) AS scope(position)
		WHERE album.apply_operation_id=? AND position->>'position_id'=?`, applyID, posID.String()).Scan(ctx, &factReconciled); err != nil || !factReconciled {
		t.Fatalf("committed exact fact did not beat pruned delivery: %t, %v", factReconciled, err)
	}
	result := read()
	if result == nil {
		t.Fatal("found lyrics were not stored for the new exact query")
	}
	prepared, err := result.Prepared()
	if err != nil || prepared.Source != "lrclib" || prepared.Lyrics != text {
		t.Fatalf("persisted synced text did not round-trip: %+v, %v", prepared, err)
	}
	lockedKey := func(siblingKey string) persistence.CurrentFirstLyricsLookupKey {
		return func(_ context.Context, snapshot *persistence.LibraryFirstPublicationContext, _ map[string]string) (string, error) {
			if snapshot.Library.PositionID == publishedID {
				return "", nil
			}
			if snapshot.Library.PositionID == siblingID {
				return siblingKey, nil
			}
			return args.LookupKey, nil
		}
	}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, []persistence.AutomaticAlbumFirstLyricsArgs{sibling}, lockedKey(lrclib.Metadata{Title: "Changed after dispatcher read"}.ExactLookupKey()), client); err != nil || !enqueued {
		t.Fatalf("changed key committed a stale terminal outcome: %t, %v", enqueued, err)
	}
	if err := db.NewRaw(`SELECT completed_at IS NULL AND NOT failed FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).
		Scan(ctx, &stillPending); err != nil || !stillPending {
		t.Fatalf("terminal settlement failed to reprove the exact key: pending=%v, err=%v", stillPending, err)
	}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, []persistence.AutomaticAlbumFirstLyricsArgs{sibling}, lockedKey(sibling.LookupKey), client); err != nil || !enqueued {
		t.Fatalf("final lookup settlement: %t, %v", enqueued, err)
	}
	outcomes, err := repository.ListRecentAutomaticPublicationOutcomes(ctx)
	if err != nil || len(outcomes) != 1 || outcomes[0].PositionID != siblingID || outcomes[0].Reason != string(persistence.ScanPipelineAutomaticAlbumLyricsUnavailable) {
		t.Fatalf("only the exact exhausted sibling should block: %+v, %v", outcomes, err)
	}
	if err := db.NewRaw(`SELECT completed_at IS NULL FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).
		Scan(ctx, &stillPending); err != nil || !stillPending {
		t.Fatalf("lyrics exhaustion settled unrelated ready positions: pending=%v, err=%v", stillPending, err)
	}
	// This fixture has no position admission worker. Close the other positions
	// as superseded and verify that the completed scan keeps the lyric error.
	if err := repository.SettleAutomaticAlbumPlanner(ctx, applyID, delivery, false); err != nil {
		t.Fatal(err)
	}
	var terminal bool
	if err := db.NewRaw(`SELECT completed_at IS NOT NULL AND failed FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).
		Scan(ctx, &terminal); err != nil || !terminal {
		t.Fatalf("last unresolved exhaustion did not settle failure: terminal=%v, err=%v", terminal, err)
	}
	if result, err := repository.ReadPublicationFirstLyricsResult(ctx, siblingID, sibling.LookupKey); err != nil || result != nil {
		t.Fatalf("terminal sibling became fabricated absence: result=%+v, err=%v", result, err)
	}
	status, err = inventory.ReadScanPipelineStatus(ctx, scanID, 1)
	if err != nil || status.FinishedAt == nil || status.Publication.Pending != 0 || status.Publication.TerminalErrors != 1 ||
		len(status.LyricsFailures) != 1 || status.LyricsFailures[0] != (persistence.ScanPipelineLyricsFailure{
		Reason: persistence.ScanPipelineAutomaticAlbumLyricsUnavailable, ReleaseID: releaseID,
	}) || status.LyricsFailuresTruncated || len(status.ArtworkFailures) != 0 {
		t.Fatalf("terminal lyrics failure lost exact scan attribution: %+v, %v", status, err)
	}
}
