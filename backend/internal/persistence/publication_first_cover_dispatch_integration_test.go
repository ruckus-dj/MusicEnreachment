//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/uptrace/bun"
)

func TestFirstCoverDispatchFinishesOnlyExactExecutionPostgreSQL(t *testing.T) {
	f, library, album := newCoverFactWakeFixture(t)
	ctx := t.Context()
	args := AutomaticAlbumFirstCoverArgs{
		ApplyOperationID: album.ApplyOperationID, Delivery: album.Delivery, ReleaseID: f.release,
		PositionID: f.positions[0], EditionID: uuid.New(),
	}
	var execution AutomaticAlbumJobExecution
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
		VALUES (?,?,?::jsonb,'running',1,clock_timestamp()) RETURNING id,attempt,attempted_at`,
		args.Kind(), LibraryFirstCoversQueue, string(mustJSON(args))).Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE publication_automatic_album_cover_demand SET edition_id=?,job_id=? WHERE apply_operation_id=?`,
		args.EditionID, execution.ID, args.ApplyOperationID)
	blocker, _ := beginPublicationNamespaceBlocker(t, ctx, f.db)
	defer func() { _ = blocker.Rollback() }()
	if _, err := blocker.ExecContext(ctx, `SELECT id FROM river_job WHERE id=? FOR UPDATE`, execution.ID); err != nil {
		t.Fatal(err)
	}
	repo := NewSetupManagerRepository(f.db)
	transitionCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stale := execution
	stale.Attempt++
	for _, delivery := range []struct {
		args      AutomaticAlbumFirstCoverArgs
		execution AutomaticAlbumJobExecution
		want      bool
	}{
		{args: args, execution: stale, want: false},
		{args: args, execution: execution, want: true},
	} {
		err := repo.FinishAutomaticAlbumFirstCover(transitionCtx, delivery.args, delivery.execution, true, library.firstCoverWakes, nil)
		if err != nil {
			t.Fatalf("finish cover execution (want exhausted=%t): %v", delivery.want, err)
		}
		var exhausted bool
		if err := f.db.NewRaw(`SELECT exhausted FROM publication_automatic_album_cover_demand
			WHERE apply_operation_id=? AND album_delivery=? AND position_id=? AND job_id=?`,
			args.ApplyOperationID, args.Delivery, args.PositionID, execution.ID).Scan(ctx, &exhausted); err != nil || exhausted != delivery.want {
			t.Fatalf("finished cover = %t, %v; want %t", exhausted, err, delivery.want)
		}
	}
}

func TestCoverFactWakeExcludesIneligibleJobsPostgreSQL(t *testing.T) {
	f, library, args := newCoverFactWakeFixture(t)
	ctx := t.Context()
	encoded := string(mustJSON(args))
	f.exec(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at,scheduled_at)
		SELECT ?,?,?::jsonb,v.state::river_job_state,v.attempt,
			CASE WHEN v.started THEN now() END, now()+v.delay
		FROM (VALUES
			('running',1,true,interval '0'),
			('available',1,true,interval '0'),
			('available',1,false,interval '0'),
			('available',0,true,interval '0'),
			('available',0,false,interval '1 hour'),
			('scheduled',0,false,interval '1 hour'),
			('scheduled',0,false,interval '-1 hour'),
			('retryable',1,true,interval '1 hour')
		) v(state,attempt,started,delay)`, args.Kind(), PublicationAutoAlbumQueue, encoded)
	lyrics, stale, other := args, args, args
	lyricsID := uuid.New()
	lyrics.FirstLyricsPosition = &lyricsID
	stale.Delivery = uuid.New()
	other.ApplyOperationID = uuid.New()
	f.exec(`INSERT INTO river_job(kind,queue,args) VALUES
		(?,?,?::jsonb),(?,?,?::jsonb),(?,?,?::jsonb),(?,?,?::jsonb),(?,?,?::jsonb)`,
		args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(lyrics)),
		args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(stale)),
		args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(other)),
		args.Kind(), "library-first-covers", encoded,
		(AutomaticAlbumPositionArgs{}).Kind(), PublicationAutoAlbumQueue, encoded)

	var lastID int64
	if err := f.db.NewRaw(`SELECT max(id) FROM river_job`).Scan(ctx, &lastID); err != nil {
		t.Fatal(err)
	}
	wake := func(ctx context.Context, tx bun.Tx) error {
		return library.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{releaseID: f.release})
	}
	for range 2 {
		if err := f.db.RunInTx(ctx, nil, wake); err != nil {
			t.Fatal(err)
		}
	}
	var freshCount int
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE id>?`, lastID).Scan(ctx, &freshCount); err != nil || freshCount != 1 {
		t.Fatalf("new wake rows = %d, err=%v; want one", freshCount, err)
	}
	var attributed bool
	if err := f.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM scan_pipeline_album s JOIN river_job j ON j.id=s.job_id
		WHERE s.apply_operation_id=? AND j.id>? AND j.kind=? AND j.queue=? AND j.args=?::jsonb
			AND j.state='available' AND j.attempt=0 AND j.attempted_at IS NULL)`,
		args.ApplyOperationID, lastID, args.Kind(), PublicationAutoAlbumQueue, encoded).Scan(ctx, &attributed); err != nil || !attributed {
		t.Fatalf("scan not attributed to the new exact wake: err=%v", err)
	}
}

func TestCoverFactWakeConcurrentClaimAndRollbackPostgreSQL(t *testing.T) {
	f, library, args := newCoverFactWakeFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wake := func(tx bun.Tx) error {
		return library.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{releaseID: f.release})
	}
	var available int
	countAvailable := func() int {
		t.Helper()
		if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args=?::jsonb AND state='available'`,
			args.Kind(), string(mustJSON(args))).Scan(ctx, &available); err != nil {
			t.Fatal(err)
		}
		return available
	}
	attributedJob := func() int64 {
		t.Helper()
		var id int64
		if err := f.db.NewRaw(`SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, args.ApplyOperationID).Scan(ctx, &id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.exec(`INSERT INTO release_publication_cover(release_id) VALUES (?)`, f.release)
	// Force competing producers to choose under one another's commit.
	first, pid := beginPublicationNamespaceBlocker(t, ctx, f.db)
	defer func() { _ = first.Rollback() }()
	if err := wake(first); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- f.db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error { return wake(tx) })
	}()
	defer func() {
		_ = first.Rollback()
		// The producer can always return even if an earlier assertion fails.
		select {
		case <-done:
		case <-ctx.Done():
		}
	}()
	waitCoverFactWakeBlocked(t, ctx, f.db, pid, done)
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	original := attributedJob()
	if got := countAvailable(); got != 1 {
		t.Fatalf("racing producers left %d available jobs", got)
	}

	producer, _ := beginPublicationNamespaceBlocker(t, ctx, f.db)
	defer func() { _ = producer.Rollback() }()
	if err := wake(producer); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := f.db.NewRaw(`SELECT id FROM river_job WHERE id=? FOR UPDATE SKIP LOCKED`, original).Scan(ctx, &id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("River could select the reused wake before commit: id=%d err=%v", id, err)
	}
	if err := producer.Commit(); err != nil {
		t.Fatal(err)
	}

	claim, _ := beginPublicationNamespaceBlocker(t, ctx, f.db)
	defer func() { _ = claim.Rollback() }()
	if err := claim.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now()
		WHERE id=? AND state='available' RETURNING id`, original).Scan(ctx, &id); err != nil {
		t.Fatal(err)
	}
	// The running state is uncommitted: a plain read would see the old
	// available row. The cover commit instead skips it and writes a successor.
	write := func(tx bun.Tx) error {
		if _, err := tx.NewRaw(`UPDATE release_publication_cover SET revision=revision+1 WHERE release_id=?`, f.release).Exec(ctx); err != nil {
			return err
		}
		return wake(tx)
	}
	var revision int64
	readRevision := func() int64 {
		t.Helper()
		if err := f.db.NewRaw(`SELECT revision FROM release_publication_cover WHERE release_id=?`, f.release).Scan(ctx, &revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	before := readRevision()
	abort := errors.New("abort fact write")
	if err := f.db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error {
		if err := write(tx); err != nil {
			return err
		}
		return abort
	}); !errors.Is(err, abort) {
		t.Fatalf("fact transaction did not roll back: %v", err)
	}
	if got := readRevision(); got != before || attributedJob() != original {
		t.Fatalf("rollback changed fact or scan attribution: revision=%d", got)
	}
	if got := countAvailable(); got != 1 {
		t.Fatalf("rollback leaked a successor: %d available jobs", got)
	}
	if err := f.db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error { return write(tx) }); err != nil {
		t.Fatal(err)
	}
	if err := claim.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := readRevision(); got != before+1 || attributedJob() == original {
		t.Fatalf("fact did not commit with an attributed successor: revision=%d", got)
	}
	if got := countAvailable(); got != 1 {
		t.Fatalf("expected one durable successor after rollback and retry; got %d", got)
	}
}

func TestCoverFactWakeFollowsReturnedDeliveryPostgreSQL(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		started, noDemand bool
		noScan            bool
	}{
		{name: "started planner needs a successor", started: true},
		{name: "ready planner is reused"},
		{name: "no demand does not wake", started: true, noDemand: true},
		{name: "no scan still wakes a visible returned demand", started: true, noScan: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			testCoverFactWakeFollowsReturnedDelivery(t, scenario.started, scenario.noDemand, scenario.noScan)
		})
	}
}

func testCoverFactWakeFollowsReturnedDelivery(t *testing.T, started, noDemand, noScan bool) {
	t.Helper()
	f, library, args := newCoverFactWakeFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := automaticFirstCoverDemandKey{releaseID: f.release}
	f.exec(`INSERT INTO release_publication_cover(release_id) VALUES (?)`, f.release)
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return library.wakeAutomaticFirstCoverDemandTx(ctx, tx, key)
	}); err != nil {
		t.Fatal(err)
	}
	if noScan {
		f.exec(`DELETE FROM scan_pipeline_album WHERE apply_operation_id=?`, args.ApplyOperationID)
	}

	cover, _ := beginPublicationNamespaceBlocker(t, ctx, f.db)
	defer func() { _ = cover.Rollback() }()
	if _, err := cover.ExecContext(ctx, `UPDATE release_publication_cover SET revision=revision+1 WHERE release_id=?`, f.release); err != nil {
		t.Fatal(err)
	}

	gate, gatePID := beginPublicationNamespaceBlocker(t, ctx, f.db)
	defer func() { _ = gate.Rollback() }()
	returnAlbum := func(ctx context.Context, tx bun.Tx) error {
		return resumeAutomaticAlbumDispatcher(ctx, tx, library.firstCoverWakes, args.ApplyOperationID, args.Delivery)
	}
	if started {
		// Pause after demand discovery so the return can commit and its
		// dispatcher can start before the producer reaches the scan row.
		if err := lockAutomaticAlbumCoverFactWake(ctx, gate, args.ApplyOperationID); err != nil {
			t.Fatal(err)
		}
	} else {
		// Pause on the scan row itself, exercising the fresh snapshot
		// after a return that was uncommitted when the scan lock began.
		if err := returnAlbum(ctx, gate); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- library.wakeAutomaticFirstCoverDemandTx(ctx, cover, key)
	}()
	defer func() {
		_ = gate.Rollback()
		<-done
	}()
	waitCoverFactWakeBlocked(t, ctx, f.db, gatePID, done)
	if started {
		if err := f.db.RunInTx(ctx, nil, returnAlbum); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := gate.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	current := PublicationAutoAlbumArgs{ApplyOperationID: args.ApplyOperationID}
	if err := f.db.NewRaw(`SELECT album_delivery FROM publication_automatic_album WHERE apply_operation_id=?`,
		args.ApplyOperationID).Scan(ctx, &current.Delivery); err != nil || current.Delivery == args.Delivery {
		t.Fatalf("return did not rotate the delivery: %+v, %v", current, err)
	}
	currentJSON := string(mustJSON(current))
	var returnedJob int64
	if err := f.db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args=?::jsonb AND state='available'`,
		args.Kind(), currentJSON).Scan(ctx, &returnedJob); err != nil {
		t.Fatal(err)
	}
	if noDemand {
		f.exec(`DELETE FROM publication_automatic_album_cover_demand WHERE apply_operation_id=? AND album_delivery=?`,
			args.ApplyOperationID, current.Delivery)
	}
	if started {
		f.exec(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp() WHERE id=?`, returnedJob)
		var observed int64
		if err := f.db.NewRaw(`SELECT cover.revision FROM release_publication_cover cover
			JOIN river_job j ON j.id=? AND j.state='running' AND j.attempt=1 AND j.attempted_at IS NOT NULL AND j.args=?::jsonb
			WHERE cover.release_id=?`, returnedJob, currentJSON, f.release).Scan(ctx, &observed); err != nil || observed != 1 {
			t.Fatalf("rotated planner did not read the previous cover while running: revision=%d err=%v", observed, err)
		}
		if err := gate.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := cover.Commit(); err != nil {
		t.Fatal(err)
	}
	wantSuccessor := started && !noDemand
	wantCurrentRows := 1
	if wantSuccessor {
		wantCurrentRows++
	}
	var ok bool
	if err := f.db.NewRaw(`SELECT cover.revision=2 AND
		(SELECT count(*) FROM river_job WHERE kind=? AND args=?::jsonb)=2 AND
		(SELECT count(*) FROM river_job WHERE kind=? AND args=?::jsonb)=? AND
		(NOT ? OR EXISTS (SELECT 1 FROM river_job WHERE id<>? AND kind=? AND args=?::jsonb
			AND state='available' AND attempt=0 AND attempted_at IS NULL)) AND
		CASE WHEN ? THEN NOT EXISTS (SELECT 1 FROM scan_pipeline_album WHERE apply_operation_id=?)
		ELSE EXISTS (SELECT 1 FROM scan_pipeline_album s JOIN river_job j ON j.id=s.job_id
			WHERE s.apply_operation_id=? AND j.args=?::jsonb AND (j.id<>?)=?) END
		FROM release_publication_cover cover WHERE cover.release_id=?`,
		args.Kind(), string(mustJSON(args)), args.Kind(), currentJSON, wantCurrentRows,
		wantSuccessor, returnedJob, args.Kind(), currentJSON, noScan, args.ApplyOperationID,
		args.ApplyOperationID, currentJSON, returnedJob, wantSuccessor, f.release).Scan(ctx, &ok); err != nil || !ok {
		t.Fatalf("expected committed fact and exact returned wake/attribution, new successor=%t: %t, %v", wantSuccessor, ok, err)
	}
}

func waitCoverFactWakeBlocked(t *testing.T, ctx context.Context, db *bun.DB, pid int, done <-chan error) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		var waiting bool
		if err := db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid)))`,
			pid).Scan(ctx, &waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("cover producer did not wait: %v", err)
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("cover producer never reached the lock")
		}
	}
}

func newCoverFactWakeFixture(t *testing.T) (publicationWorkloadFixture, *LibraryRepository, PublicationAutoAlbumArgs) {
	t.Helper()
	f := newPublicationWorkloadFixture(t)
	album := f.album(f.positions...)
	f.exec(`INSERT INTO publication_automatic_album_cover_demand(apply_operation_id,album_delivery,position_id,edition_id)
		VALUES (?,?,?,?)`, album.parent, album.delivery, f.positions[0], uuid.New())
	client, err := river.NewClient(riverdatabasesql.New(f.db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return f, NewLibraryRepository(f.db).WithAutomaticFirstCoverWakes(client),
		PublicationAutoAlbumArgs{ApplyOperationID: album.parent, Delivery: album.delivery}
}
