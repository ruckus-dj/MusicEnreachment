//go:build integration

package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestFirstLyricsSiblingSettlementsAreIndependentPostgreSQL(t *testing.T) {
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

	apply, first, second, work := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, apply, uuid.NewString())
	request := persistence.PublicationAutoAlbumRequest{ApplyOperationID: apply, Delivery: delivery, ReleaseID: releaseID,
		Scope: []persistence.PublicationAutoAlbumPosition{
			{PositionID: first, WorkIDs: []uuid.UUID{work}}, {PositionID: second, WorkIDs: []uuid.UUID{work}},
		},
	}
	if err := db.NewRaw(`UPDATE publication_automatic_album SET scope=jsonb_build_array(
		jsonb_build_object('position_id',?::uuid,'work_ids',jsonb_build_array(?::uuid)),
		jsonb_build_object('position_id',?::uuid,'work_ids',jsonb_build_array(?::uuid)))
		WHERE apply_operation_id=? RETURNING output_epoch`, first, work, second, work, apply).Scan(ctx, &request.OutputEpoch); err != nil {
		t.Fatal(err)
	}
	firstLookup := persistence.AutomaticAlbumFirstLyricsArgs{
		ApplyOperationID: apply, Delivery: delivery, PositionID: first, LookupKey: persistence.PublicationLyricsKey(lrclib.Metadata{Title: "first"}, "any"),
	}
	secondLookup := firstLookup
	secondLookup.PositionID = second
	repo := persistence.NewSetupManagerRepository(testpostgres.CheckOptimisticSQL(t, db))
	lookups := []persistence.AutomaticAlbumFirstLyricsArgs{firstLookup, secondLookup}
	verifyConcurrentAlbumDemand(t, ctx, client, func(ctx context.Context, inserter persistence.RiverInserter) (bool, error) {
		return repo.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, inserter)
	})
	for range 2 {
		if enqueued, err := repo.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, client); err != nil || !enqueued {
			t.Fatalf("register replay of sibling lookups: %t, %v", enqueued, err)
		}
	}
	var execution persistence.AutomaticAlbumJobExecution
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
		WHERE kind=? AND args->>'position_id'=? RETURNING id,attempt,attempted_at`,
		secondLookup.Kind(), second.String()).Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}

	lock, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(ctx, `SELECT apply_operation_id FROM publication_automatic_album
		WHERE apply_operation_id=? FOR SHARE`, apply); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(ctx, `SELECT position_id FROM publication_automatic_album_lyrics_demand
		WHERE apply_operation_id=? AND position_id=? FOR UPDATE`, apply, first); err != nil {
		t.Fatal(err)
	}

	childCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	stale := execution
	stale.Attempt++
	for _, current := range []persistence.AutomaticAlbumJobExecution{stale, execution, execution} {
		if err := repo.ExhaustAutomaticAlbumFirstLyrics(childCtx, secondLookup, current, client); err != nil {
			t.Fatalf("sibling settlement waited on the first lookup: %v", err)
		}
	}
	var consistent bool
	if err := db.NewRaw(`SELECT count(*)=2 AND count(*) FILTER (WHERE exhausted AND job_id=?)=1
		AND (SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?)=2
		AND (SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?)=1
		FROM publication_automatic_album_lyrics_demand WHERE apply_operation_id=?`,
		execution.ID, secondLookup.Kind(), apply.String(), (persistence.PublicationAutoAlbumArgs{}).Kind(), apply.String(), apply).
		Scan(ctx, &consistent); err != nil || !consistent {
		t.Fatalf("replayed sibling lookup wrote duplicate jobs or altered unrelated demand: %t, %v", consistent, err)
	}
}

type pausedAlbumDemandInserter struct {
	persistence.RiverInserter
	entered chan struct{}
	resume  chan struct{}
}

func (inserter pausedAlbumDemandInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	result, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, err
	}
	select {
	case <-inserter.entered:
	default:
		close(inserter.entered)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-inserter.resume:
		return result, nil
	}
}

func verifyConcurrentAlbumDemand(t *testing.T, ctx context.Context, client persistence.RiverInserter, enqueue func(context.Context, persistence.RiverInserter) (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	paused := pausedAlbumDemandInserter{RiverInserter: client, entered: make(chan struct{}), resume: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		owned, err := enqueue(ctx, paused)
		if !owned && err == nil {
			err = errors.New("loser did not recognize the winning demand")
		}
		result <- err
	}()
	select {
	case <-paused.entered:
	case err := <-result:
		t.Fatalf("loser returned before pausing at its insert: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if owned, err := enqueue(ctx, client); err != nil || !owned {
		t.Fatalf("winning enqueue = %t, %v", owned, err)
	}
	close(paused.resume)
	if err := <-result; err != nil {
		t.Fatalf("losing enqueue did not accept the committed demand: %v", err)
	}
}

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

	repository := persistence.NewSetupManagerRepository(testpostgres.CheckOptimisticSQL(t, db))
	applyID, editionID, trackID, posID, siblingID, publishedID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scanID, groupID := uuid.New(), uuid.New()
	releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, editionID.String())
	workID := uuid.New()
	sourceID, variantID, metadataID, winningID := uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), uuid.New(), uuid.New()
	const sourceTags = `{"ARTIST":["Artist"],"TITLE":["Exact lookup track"]}`
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO local_track(id,title,metadata)
			VALUES (?,'Exact lookup track','{"artist_credit_origin":{"version":1,"kind":"provider_position"}}')`, []any{trackID}},
		{`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, []any{posID, releaseID, trackID}},
		{`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,1) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, []any{siblingID, releaseID, trackID}},
		{`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,2) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, []any{publishedID, releaseID, trackID}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
			VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp()),
				(?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, []any{scanID, applyID}},
		{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256')`, []any{variantID}},
		{`INSERT INTO media_metadata_result(id,observed_tags,provenance,observed_at,winning_result_id,applied_operation_id)
			VALUES (?,?::jsonb,'{}',now(),?,?)`, []any{metadataID, sourceTags, winningID, applyID}},
		{`INSERT INTO track_source(id,track_id,media_variant_id,decision_method,decision_origin,source_metadata_result_id)
			VALUES (?,?,?,'automatic','matching',?)`, []any{sourceID, trackID, variantID, metadataID}},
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
	args := persistence.AutomaticAlbumFirstLyricsArgs{ApplyOperationID: applyID, Delivery: delivery, PositionID: posID, LookupKey: persistence.PublicationLyricsKey(lookup, "any")}
	sibling := args
	sibling.PositionID = siblingID
	request := persistence.PublicationAutoAlbumRequest{ApplyOperationID: applyID, Delivery: delivery, ReleaseID: releaseID,
		Scope: []persistence.PublicationAutoAlbumPosition{
			{PositionID: posID, WorkIDs: []uuid.UUID{workID}}, {PositionID: siblingID, WorkIDs: []uuid.UUID{workID}},
			{PositionID: publishedID, WorkIDs: []uuid.UUID{workID}},
		},
	}
	if err := db.NewRaw(`UPDATE publication_automatic_album SET local_layout=jsonb_build_object(
		'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":"0.7"}'::jsonb,
		'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb), output_epoch=(
		SELECT output_epoch FROM publication_namespace_state WHERE singleton
	) WHERE apply_operation_id=? RETURNING output_epoch,local_layout`, applyID).Scan(ctx, &request.OutputEpoch, &request.LocalLayout); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
		ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'already-published.flac','{}','{}','{}','{}',1,clock_timestamp())`,
		publishedID, request.OutputEpoch, uuid.New()); err != nil {
		t.Fatal(err)
	}
	lookups := []persistence.AutomaticAlbumFirstLyricsArgs{args, sibling}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, client); err != nil || !enqueued {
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
	// No Work callback: the committed River settlement must wake recovery.
	settleTestRiverJob(t, ctx, db.DB, execution.ID, rivertype.JobStateCancelled)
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
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, client); err != nil || !enqueued {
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
		result, _, err := repository.ReadPublicationFirstLyricsResult(ctx, posID, args.LookupKey)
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

	witness := persistence.PublicationFirstLyricsWriteWitness{
		ReleaseID: releaseID, OutputEpoch: request.OutputEpoch, AssociationID: sourceID, MediaVariantID: variantID,
		DecisionMethod: "automatic",
		SourceMetadata: persistence.PublicationAnalysedMetadata{
			MetadataResultID: metadataID, WinningResultID: winningID,
			Tags: map[string][]string{"ARTIST": {"Artist"}, "TITLE": {"Exact lookup track"}},
		},
	}
	noMatch := persistence.PublicationFirstLyricsResult{Outcome: lrclib.LookupNotFound}
	if err := repository.SavePublicationFirstLyricsResult(ctx, args, witness, noMatch, prerequisiteFailInserter{}); err == nil {
		t.Fatal("expected dispatcher insertion failure")
	}
	if result := read(); result != nil {
		t.Fatalf("failed wake committed a fact: %+v", result)
	}
	for _, step := range []struct {
		name, change, undo string
		id                 uuid.UUID
	}{
		{"manual lyrics", `UPDATE release_track SET metadata='{"local_metadata":{"desired":{"synced_lyrics":{"authority":"manual"}}}}' WHERE id=?`,
			`UPDATE release_track SET metadata='{}' WHERE id=?`, posID},
		{"embedded lyrics", `UPDATE media_metadata_result SET observed_tags=jsonb_set(observed_tags,'{ LyRiCs }','["embedded"]') WHERE id=?`,
			`UPDATE media_metadata_result SET observed_tags='` + sourceTags + `' WHERE id=?`, metadataID},
		{"incompatible association", `UPDATE track_source SET compatible=false WHERE id=?`,
			`UPDATE track_source SET compatible=true WHERE id=?`, sourceID},
	} {
		if _, err := db.ExecContext(ctx, step.change, step.id); err != nil {
			t.Fatal(err)
		}
		if err := repository.SavePublicationFirstLyricsResult(ctx, args, witness, noMatch, prerequisiteFailInserter{}); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) || read() != nil {
			t.Fatalf("%s allowed a provider write or wake: %v", step.name, err)
		}
		if _, err := db.ExecContext(ctx, step.undo, step.id); err != nil {
			t.Fatal(err)
		}
	}
	deleted := args
	deleted.PositionID = uuid.New()
	if err := repository.SavePublicationFirstLyricsResult(ctx, deleted, witness, noMatch, prerequisiteFailInserter{}); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("missing position was not a no-op: %v", err)
	}

	// A winning result wakes every outstanding demand without reserving
	// the album, scan attribution or editable position metadata.
	parallelApply, parallelDelivery, routedApply, routedDelivery := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	addDemand := func(applyIDForDemand, deliveryForDemand uuid.UUID) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
			VALUES (?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, applyIDForDemand); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout)
			SELECT ?,?,output_epoch,release_id,jsonb_build_array(jsonb_build_object('position_id',?::text)),local_layout
			FROM publication_automatic_album WHERE apply_operation_id=?`,
			applyIDForDemand, deliveryForDemand, posID.String(), applyID); err != nil {
			t.Fatal(err)
		}
	}
	addDemand(parallelApply, parallelDelivery)
	addDemand(routedApply, routedDelivery)
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_automatic_album_position(apply_operation_id,position_id,album_delivery,done)
		VALUES (?,?,?,true)`, routedApply, posID, routedDelivery); err != nil {
		t.Fatal(err)
	}
	lock, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(ctx, `SELECT apply_operation_id FROM publication_automatic_album WHERE apply_operation_id IN (?,?) FOR UPDATE`,
		applyID, parallelApply); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(ctx, `SELECT apply_operation_id FROM scan_pipeline_album WHERE apply_operation_id=? FOR UPDATE`, applyID); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(ctx, `UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, posID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result
		SET observed_tags='{"GENRE":["Rock"],"ARTIST":["Different"],"TITLE":["Other"],"ALBUM":["Album"]}' WHERE id=?`, metadataID); err != nil {
		t.Fatal(err)
	}
	writeCtx, cancelWrite := context.WithTimeout(ctx, 3*time.Second)
	err = repository.SavePublicationFirstLyricsResult(writeCtx, args, witness, noMatch, client)
	cancelWrite()
	if err != nil {
		t.Fatalf("position result waited on an album, scan attribution, or editable metadata row: %v", err)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	assertWakeCount := func(applyID uuid.UUID, want int) {
		t.Helper()
		var count int
		err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?`,
			(persistence.PublicationAutoAlbumArgs{}).Kind(), applyID.String()).Scan(ctx, &count)
		if err != nil || count != want {
			t.Fatalf("album %s wake count = %d, want %d: %v", applyID, count, want, err)
		}
	}
	assertWakeCount(parallelApply, 1)
	assertWakeCount(routedApply, 0)
	parallelArgs := args
	parallelArgs.ApplyOperationID, parallelArgs.Delivery = parallelApply, parallelDelivery
	if err := repository.SavePublicationFirstLyricsResult(ctx, parallelArgs, witness, noMatch, prerequisiteFailInserter{}); err != nil {
		t.Fatalf("losing writer attempted a duplicate wake: %v", err)
	}
	late := args
	late.ApplyOperationID, late.Delivery = uuid.New(), uuid.New()
	addDemand(late.ApplyOperationID, late.Delivery)
	if err := repository.SavePublicationFirstLyricsResult(ctx, late, witness, noMatch, client); err != nil {
		t.Fatalf("losing writer did not wake a new consumer: %v", err)
	}
	assertWakeCount(late.ApplyOperationID, 1)
	if err := repository.SavePublicationFirstLyricsResult(ctx, late, witness, noMatch, prerequisiteFailInserter{}); err != nil {
		t.Fatalf("late consumer's signal was not idempotent: %v", err)
	}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, client); err != nil || !enqueued {
		t.Fatalf("dispatcher did not reuse the repaired result: %t, %v", enqueued, err)
	}
	siblingExecution := makeRunning(sibling)
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, siblingExecution.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, 0, client); err != nil {
		t.Fatal(err)
	}
	if enqueued, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, []persistence.AutomaticAlbumFirstLyricsArgs{sibling}, client); err != nil || !enqueued {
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
	if err := db.NewRaw(`SELECT max(id) FROM river_job WHERE args->>'apply_operation_id'=? AND kind=? AND queue=?`,
		applyID.String(), (persistence.PublicationAutoAlbumArgs{}).Kind(), persistence.PublicationAutoAlbumQueue).Scan(ctx, &wakeID); err != nil || wakeID <= 0 {
		t.Fatalf("dispatcher wake not committed with fact: %d, %v", wakeID, err)
	}
	if err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, 0, prerequisiteFailInserter{}); err != nil {
		t.Fatalf("replayed catch-up attempted another wake: %v", err)
	}
	assertNoPublication()
	text := "[00:01.00] Different answer"
	digest := sha256.Sum256([]byte(text))
	plain := "Different answer"
	plainDigest := sha256.Sum256([]byte(plain))
	different := persistence.PublicationFirstLyricsResult{
		Outcome: lrclib.LookupFound, Lyrics: &text, LyricsSHA256: digest[:],
		PlainLyrics: &plain, PlainSHA256: plainDigest[:],
	}
	if err := repository.SavePublicationFirstLyricsResult(ctx, args, witness, different, prerequisiteFailInserter{}); err != nil {
		t.Fatal(err)
	}
	if result := read(); result == nil || result.Outcome != lrclib.LookupNotFound || result.Lyrics != nil {
		t.Fatalf("different writer overwrote the committed fact: %+v", result)
	}
	// The same HTTP inputs can require another fallback under a different mode.
	enqueue := func(next persistence.AutomaticAlbumFirstLyricsArgs) {
		t.Helper()
		if ok, err := repository.EnqueueAutomaticAlbumFirstLyrics(ctx, request, []persistence.AutomaticAlbumFirstLyricsArgs{next}, client); err != nil || !ok {
			t.Fatalf("dispatch changed lookup: %t, %v", ok, err)
		}
	}
	changed := args
	changed.LookupKey = persistence.PublicationLyricsKey(lookup, "synced")
	miss, version, err := repository.ReadPublicationFirstLyricsResult(ctx, posID, changed.LookupKey)
	if err != nil || miss != nil || version != 1 {
		t.Fatalf("mode change reused old result: %+v, version=%d, %v", miss, version, err)
	}
	enqueue(changed)
	changedJob := makeRunning(changed)
	settleTestRiverJob(t, ctx, db.DB, changedJob.ID, rivertype.JobStateDiscarded)
	if err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, changedJob.ID, client); err != nil {
		t.Fatal(err)
	}
	var exhausted bool
	if err := db.NewRaw(`SELECT exhausted FROM publication_automatic_album_lyrics_demand
		WHERE apply_operation_id=? AND position_id=? AND lookup_key=?`, applyID, posID, changed.LookupKey).Scan(ctx, &exhausted); err != nil || !exhausted {
		t.Fatalf("old result masked failed new lookup: exhausted=%t, %v", exhausted, err)
	}
	lookup.Duration++
	retry := changed
	retry.LookupKey = persistence.PublicationLyricsKey(lookup, "synced")
	enqueue(retry)
	enqueue(retry)
	retryJob := makeRunning(retry)
	nextWitness := witness
	nextWitness.ExpectedVersion = version
	if err := repository.SavePublicationFirstLyricsResult(ctx, retry, nextWitness, different, prerequisiteFailInserter{}); err == nil || read() == nil {
		t.Fatalf("failed wake did not roll back replacement: %v", err)
	}
	if err := repository.SavePublicationFirstLyricsResult(ctx, retry, nextWitness, different, client); err != nil {
		t.Fatal(err)
	}
	assertWakeCount(parallelApply, 2)
	if err := repository.SavePublicationFirstLyricsResult(ctx, changed, nextWitness, noMatch, prerequisiteFailInserter{}); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("late writer with superseded version: %v", err)
	}
	got, revision, err := repository.ReadPublicationFirstLyricsResult(ctx, posID, retry.LookupKey)
	if err != nil || got == nil || got.Outcome != lrclib.LookupFound || revision != 2 || read() != nil {
		t.Fatalf("replacement lost or old result still readable: %+v, version=%d, %v", got, revision, err)
	}
	settleTestRiverJob(t, ctx, db.DB, retryJob.ID, rivertype.JobStateCompleted)
	if err := repository.RecoverAutomaticFirstLyricsDeliveries(ctx, retryJob.ID, client); err != nil {
		t.Fatal(err)
	}
	enqueue(retry)
	var jobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'lookup_key'=?`, retry.Kind(), retry.LookupKey).Scan(ctx, &jobs); err != nil || jobs != 1 {
		t.Fatalf("unchanged lookup dispatched %d times: %v", jobs, err)
	}
	if err := db.NewRaw(`SELECT exhausted FROM publication_automatic_album_lyrics_demand
		WHERE apply_operation_id=? AND position_id=? AND lookup_key IS NULL AND job_id IS NULL`, applyID, posID).Scan(ctx, &exhausted); err != nil || exhausted {
		t.Fatalf("matching answer did not release recovery demand: exhausted=%t, %v", exhausted, err)
	}

	// Returning to the original key requires a new answer and a fresh wake.
	// A confirmed miss must clear both text variants in the same row.
	nextWitness.ExpectedVersion = revision
	if err := repository.SavePublicationFirstLyricsResult(ctx, args, nextWitness, noMatch, client); err != nil {
		t.Fatal(err)
	}
	if result := read(); result == nil || result.Version != 3 || result.Outcome != lrclib.LookupNotFound ||
		result.Lyrics != nil || result.PlainLyrics != nil || len(result.LyricsSHA256) != 0 || len(result.PlainSHA256) != 0 {
		t.Fatalf("new miss inherited previous lyrics: %+v", result)
	}
	assertWakeCount(parallelApply, 3)

	// An exhausted delivery must retain its exact warning witness without
	// closing the position or manufacturing a definitive provider answer.
	var exhaustedKey string
	if err := db.NewRaw(`SELECT lookup_key FROM publication_automatic_album_lyrics_demand
		WHERE apply_operation_id=? AND album_delivery=? AND position_id=? AND exhausted`, applyID, delivery, siblingID).
		Scan(ctx, &exhaustedKey); err != nil || exhaustedKey != sibling.LookupKey {
		t.Fatalf("exhausted lookup key=%q, err=%v", exhaustedKey, err)
	}
	outcomes, err := repository.ListRecentAutomaticPublicationOutcomes(ctx)
	if err != nil || len(outcomes) != 0 {
		t.Fatalf("exhausted lookup blocked publication: %+v, %v", outcomes, err)
	}
	if result, _, err := repository.ReadPublicationFirstLyricsResult(ctx, siblingID, sibling.LookupKey); err != nil || result != nil {
		t.Fatalf("terminal sibling became fabricated absence: result=%+v, err=%v", result, err)
	}
}
