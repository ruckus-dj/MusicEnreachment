//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type artworkHandoffRow struct {
	Delivery uuid.UUID     `bun:"album_delivery"`
	JobID    sql.NullInt64 `bun:"artwork_job_id"`
}

func startArtworkExecution(t *testing.T, ctx context.Context, db *bun.DB, id int64) persistence.AutomaticAlbumJobExecution {
	t.Helper()
	execution := persistence.AutomaticAlbumJobExecution{ID: id}
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=attempt+1,attempted_at=clock_timestamp(),finalized_at=NULL
		WHERE id=? RETURNING attempt,attempted_at`, id).Scan(ctx, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatalf("start artwork execution: %v", err)
	}
	return execution
}

func readArtworkHandoff(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID) artworkHandoffRow {
	t.Helper()
	var row artworkHandoffRow
	if err := db.NewRaw(`SELECT album_delivery,artwork_job_id
		FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).
		Scan(ctx, &row.Delivery, &row.JobID); err != nil {
		t.Fatalf("read album artwork handoff: %v", err)
	}
	return row
}

func countAutomaticAlbumJobs(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID) int {
	t.Helper()
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM river_job
		WHERE kind=? AND args->>'apply_operation_id'=?`,
		(persistence.PublicationAutoAlbumArgs{}).Kind(), applyID.String()).Scan(ctx, &count); err != nil {
		t.Fatalf("count automatic album jobs: %v", err)
	}
	return count
}

func readAutomaticAlbumJobDelivery(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID) uuid.UUID {
	t.Helper()
	var delivery uuid.UUID
	if err := db.NewRaw(`SELECT (args->>'delivery')::uuid FROM river_job
		WHERE kind=? AND args->>'apply_operation_id'=?
		ORDER BY id DESC LIMIT 1`,
		(persistence.PublicationAutoAlbumArgs{}).Kind(), applyID.String()).Scan(ctx, &delivery); err != nil {
		t.Fatalf("read resumed automatic album delivery: %v", err)
	}
	return delivery
}

func readArtworkJob(t *testing.T, ctx context.Context, db *bun.DB, jobID int64) (queue, mbid string) {
	t.Helper()
	var row struct {
		Queue string `bun:"queue"`
		MBID  string `bun:"release_mbid"`
	}
	if err := db.NewRaw(`SELECT queue,args->>'release_mbid' AS release_mbid
		FROM river_job WHERE id=?`, jobID).Scan(ctx, &row); err != nil {
		t.Fatalf("read artwork job %d: %v", jobID, err)
	}
	return row.Queue, row.MBID
}

// seedAutomaticAlbumArtworkRequest creates the synthetic automatic album row
// and gives its release_id the exact MusicBrainz binding the artwork handoff
// reads. The matching receipt chain is deliberately synthetic, but the cover
// identity path uses the same local release/provider rows as production.
func seedAutomaticAlbumArtworkRequest(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID, mbid string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	delivery := insertAutomaticAlbumRequest(t, ctx, db, applyID)
	releaseID := uuid.New()
	artistID := uuid.New()
	providerID := uuid.New()
	providerReleaseID := uuid.New()
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,'Artwork Artist')`, artistID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?,'Artwork Album')`, releaseID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
			VALUES (?,0,?,'Artwork Artist','')`, releaseID, artistID).Exec(ctx); err != nil {
			return err
		}
		if err := tx.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')
			ON CONFLICT (code) DO UPDATE SET code=EXCLUDED.code RETURNING id`, providerID).Scan(ctx, &providerID); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title)
			VALUES (?,?,?,'Artwork Album')`, providerReleaseID, providerID, mbid).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method)
			VALUES (?,?,?,'manual')`, providerID, providerReleaseID, releaseID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`UPDATE publication_automatic_album SET release_id=? WHERE apply_operation_id=?`,
			releaseID, applyID).Exec(ctx)
		return err
	})
	if err != nil {
		t.Fatalf("seed automatic album artwork binding: %v", err)
	}
	return releaseID, delivery
}

// TestAutomaticAlbumArtworkDoesNotBlockOtherPublicationWork keeps the shared
// cover pool occupied and proves a different automatic album delivery still
// starts in its own queue. The blocked album has no installation while its
// artwork owner is active.
func TestAutomaticAlbumArtworkDoesNotBlockOtherPublicationWork(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	coverStarted := make(chan int64, 1)
	albumStarted := make(chan int64, 2)
	releaseCover := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(releaseCover)
		}
	}()

	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, job *river.Job[service.LibraryEditionArtworkArgs]) error {
			coverStarted <- job.ID
			select {
			case <-releaseCover:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}))
		river.AddWorker(workers, river.WorkFunc(func(_ context.Context, job *river.Job[persistence.PublicationAutoAlbumArgs]) error {
			albumStarted <- job.ID
			return nil
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	repository := persistence.NewSetupManagerRepository(db)
	applyID := uuid.New()
	mbid := uuid.NewString()
	_, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, mbid)
	if err := repository.DeferAutomaticAlbumArtwork(ctx, applyID, delivery, mbid, client); err != nil {
		t.Fatal(err)
	}
	handoff := readArtworkHandoff(t, ctx, db, applyID)
	if !handoff.JobID.Valid {
		t.Fatalf("artwork handoff did not save an owner: %+v", handoff)
	}
	if queue, gotMBID := readArtworkJob(t, ctx, db, handoff.JobID.Int64); queue != service.LibraryReleaseCoversQueue || gotMBID != mbid {
		t.Fatalf("deferred artwork job = queue %q mbid %q; want %q/%q", queue, gotMBID, service.LibraryReleaseCoversQueue, mbid)
	}

	otherApply := uuid.New()
	other, err := client.Insert(ctx, persistence.PublicationAutoAlbumArgs{
		ApplyOperationID: otherApply, Delivery: uuid.New(),
	}, &river.InsertOpts{Queue: persistence.PublicationAutoAlbumQueue, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}

	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)

	select {
	case <-coverStarted:
	case <-ctx.Done():
		t.Fatalf("artwork job never started: %v", ctx.Err())
	}
	select {
	case id := <-albumStarted:
		if id != other.Job.ID {
			t.Fatalf("album queue started %d while artwork was blocked, want %d", id, other.Job.ID)
		}
	case <-ctx.Done():
		t.Fatal("other automatic album work was blocked by artwork")
	}
	if got := countAutomaticAlbumJobs(t, ctx, db, applyID); got != 0 {
		t.Fatalf("blocked artwork woke the album: %d jobs", got)
	}
	if current := readArtworkHandoff(t, ctx, db, applyID); !current.JobID.Valid || current.Delivery != delivery {
		t.Fatalf("blocked artwork handoff changed: %+v", current)
	}

	close(releaseCover)
	released = true
}

// TestAutomaticAlbumArtworkRecoveryAndStaleOwnerPostgreSQL verifies recovery
// resumes an orphaned handoff only after the exact edition has a definitive
// answer, and that a predecessor cover job can never wake or clear a newer
// owner. Duplicate completion is also a no-op.
func TestAutomaticAlbumArtworkRecoveryAndStaleOwnerPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	library := persistence.NewLibraryRepository(db)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[service.LibraryEditionArtworkArgs]) error {
			return nil
		}))
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error {
			return nil
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	applyID := uuid.New()
	mbid := uuid.NewString()
	_, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, mbid)
	if err := repository.DeferAutomaticAlbumArtwork(ctx, applyID, delivery, mbid, client); err != nil {
		t.Fatal(err)
	}
	first := readArtworkHandoff(t, ctx, db, applyID)
	if !first.JobID.Valid {
		t.Fatal("first artwork handoff has no owner")
	}

	// Exhausting a delivery while the archive is unavailable neither drops the
	// intent nor retries in a tight loop.
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now()
		WHERE id=?`, first.JobID.Int64); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverAutomaticAlbumArtwork(ctx, client); err != nil {
		t.Fatal(err)
	}
	if current := readArtworkHandoff(t, ctx, db, applyID); current != first || countAutomaticAlbumJobs(t, ctx, db, applyID) != 0 {
		t.Fatalf("recent unsuccessful cover delivery changed the parked album: %+v", current)
	}
	// A persisted answer overrides that cooldown. Recovery advances the exact
	// grant once.
	if err := library.MarkCoverArtArchiveFrontAbsent(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverAutomaticAlbumArtwork(ctx, client); err != nil {
		t.Fatalf("recover orphaned artwork handoff: %v", err)
	}
	if got := countAutomaticAlbumJobs(t, ctx, db, applyID); got != 1 {
		t.Fatalf("recovery created %d album jobs, want 1", got)
	}
	resumed := readAutomaticAlbumJobDelivery(t, ctx, db, applyID)
	if resumed == uuid.Nil || resumed == delivery {
		t.Fatalf("recovery delivery = %s; want a fresh delivery", resumed)
	}
	if after := readArtworkHandoff(t, ctx, db, applyID); after.JobID.Valid || after.Delivery != resumed {
		t.Fatalf("recovery did not clear and advance the exact owner: %+v", after)
	}
	if err := repository.RecoverAutomaticAlbumArtwork(ctx, client); err != nil {
		t.Fatalf("repeat artwork recovery: %v", err)
	}
	if got := countAutomaticAlbumJobs(t, ctx, db, applyID); got != 1 {
		t.Fatalf("repeated recovery created %d album jobs, want 1", got)
	}

	// Make the saved answer non-definitive again so a new handoff is required.
	// The predecessor cover job id must not affect this newer owner.
	if _, err := db.ExecContext(ctx, `DELETE FROM cover_art_archive_release WHERE release_mbid=?`, mbid); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeferAutomaticAlbumArtwork(ctx, applyID, resumed, mbid, client); err != nil {
		t.Fatal(err)
	}
	second := readArtworkHandoff(t, ctx, db, applyID)
	if !second.JobID.Valid || second.JobID == first.JobID || second.Delivery != resumed {
		t.Fatalf("second handoff = %+v; want a new owner on %s", second, resumed)
	}
	oldTime := time.Now()
	oldExecution := persistence.AutomaticAlbumJobExecution{ID: first.JobID.Int64, Attempt: 1, AttemptedAt: &oldTime}
	if err := repository.CompleteAutomaticAlbumArtwork(ctx, oldExecution, mbid, client); err != nil {
		t.Fatalf("complete stale predecessor: %v", err)
	}
	if got := countAutomaticAlbumJobs(t, ctx, db, applyID); got != 1 {
		t.Fatalf("stale predecessor woke the album: %d jobs", got)
	}
	if current := readArtworkHandoff(t, ctx, db, applyID); current.JobID != second.JobID || current.Delivery != resumed {
		t.Fatalf("stale predecessor changed the current owner: %+v", current)
	}

	// If the front commits but its wake is lost, the active gallery delivery
	// cannot prevent recovery from waking the album from the saved front.
	if err := library.MarkCoverArtArchiveFrontAbsent(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverAutomaticAlbumArtwork(ctx, client); err != nil {
		t.Fatalf("recover exact active artwork owner: %v", err)
	}
	if got := countAutomaticAlbumJobs(t, ctx, db, applyID); got != 2 {
		t.Fatalf("exact artwork owner created %d album jobs, want 2", got)
	}
	next := readAutomaticAlbumJobDelivery(t, ctx, db, applyID)
	if next == uuid.Nil || next == resumed {
		t.Fatalf("exact owner delivery = %s; want a fresh delivery", next)
	}
	if after := readArtworkHandoff(t, ctx, db, applyID); after.JobID.Valid || after.Delivery != next {
		t.Fatalf("exact owner was not cleared: %+v", after)
	}
	var artworkJobState string
	if err := db.NewRaw(`SELECT state FROM river_job WHERE id=?`, second.JobID.Int64).Scan(ctx, &artworkJobState); err != nil {
		t.Fatal(err)
	}
	if artworkJobState != "available" {
		t.Fatalf("album recovery disturbed the shared artwork job: %s", artworkJobState)
	}

	// Duplicate and stale completions must not wake again.
	for _, execution := range []persistence.AutomaticAlbumJobExecution{startArtworkExecution(t, ctx, db, second.JobID.Int64), oldExecution} {
		if err := repository.CompleteAutomaticAlbumArtwork(ctx, execution, mbid, client); err != nil {
			t.Fatalf("duplicate/stale completion %d: %v", execution.ID, err)
		}
	}
	if got := countAutomaticAlbumJobs(t, ctx, db, applyID); got != 2 {
		t.Fatalf("duplicate/stale completion created %d album jobs, want 2", got)
	}
}

// TestAutomaticAlbumArtworkRecoveryUnlinkedReleaseKeepsSharedJobPostgreSQL
// covers a parked album whose exact release loses its MusicBrainz binding while
// the shared cover job is still active. Recovery must advance the album to a
// fresh delivery without cancelling or mutating that shared job.
func TestAutomaticAlbumArtworkRecoveryUnlinkedReleaseKeepsSharedJobPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[service.LibraryEditionArtworkArgs]) error {
			return nil
		}))
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error {
			return nil
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	applyID := uuid.New()
	mbid := uuid.NewString()
	releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, mbid)
	if err := repository.DeferAutomaticAlbumArtwork(ctx, applyID, delivery, mbid, client); err != nil {
		t.Fatal(err)
	}
	owner := readArtworkHandoff(t, ctx, db, applyID)
	if !owner.JobID.Valid {
		t.Fatal("parked artwork handoff has no owner")
	}
	type riverJobSnapshot struct {
		State    string `bun:"state"`
		Attempt  int    `bun:"attempt"`
		Priority int    `bun:"priority"`
		Args     string `bun:"args"`
	}
	var before riverJobSnapshot
	if err := db.NewRaw(`SELECT state,attempt,priority,args::text AS args FROM river_job WHERE id=?`,
		owner.JobID.Int64).Scan(ctx, &before); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM provider_local_release WHERE local_release_id=?`, releaseID); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverAutomaticAlbumArtwork(ctx, client); err != nil {
		t.Fatalf("recover unlinked artwork handoff: %v", err)
	}
	if got := countAutomaticAlbumJobs(t, ctx, db, applyID); got != 1 {
		t.Fatalf("unlinked recovery created %d album jobs, want 1", got)
	}
	resumed := readAutomaticAlbumJobDelivery(t, ctx, db, applyID)
	if resumed == uuid.Nil || resumed == delivery {
		t.Fatalf("unlinked recovery delivery = %s; want a fresh delivery", resumed)
	}
	if after := readArtworkHandoff(t, ctx, db, applyID); after.JobID.Valid || after.Delivery != resumed {
		t.Fatalf("unlinked recovery did not retire the exact owner: %+v", after)
	}
	var after riverJobSnapshot
	if err := db.NewRaw(`SELECT state,attempt,priority,args::text AS args FROM river_job WHERE id=?`,
		owner.JobID.Int64).Scan(ctx, &after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("recovery mutated the shared artwork job: before=%+v after=%+v", before, after)
	}
}

// TestAutomaticAlbumArtworkRecoveryRetiresMissingReleasePostgreSQL covers a
// grant whose local release row disappeared. The stale grant must be retired
// without an error and must not block a different exact owner from completing
// after its persisted artwork answer becomes definitive.
func TestAutomaticAlbumArtworkRecoveryRetiresMissingReleasePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	library := persistence.NewLibraryRepository(db)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[service.LibraryEditionArtworkArgs]) error {
			return nil
		}))
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error {
			return nil
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	staleApply := uuid.New()
	staleMBID := uuid.NewString()
	staleReleaseID, staleDelivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, staleApply, staleMBID)
	if err := repository.DeferAutomaticAlbumArtwork(ctx, staleApply, staleDelivery, staleMBID, client); err != nil {
		t.Fatal(err)
	}
	if stale := readArtworkHandoff(t, ctx, db, staleApply); !stale.JobID.Valid {
		t.Fatal("stale artwork handoff has no owner")
	}

	exactApply := uuid.New()
	exactMBID := uuid.NewString()
	_, exactDelivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, exactApply, exactMBID)
	if err := repository.DeferAutomaticAlbumArtwork(ctx, exactApply, exactDelivery, exactMBID, client); err != nil {
		t.Fatal(err)
	}
	exactOwner := readArtworkHandoff(t, ctx, db, exactApply)
	if !exactOwner.JobID.Valid {
		t.Fatal("exact artwork handoff has no owner")
	}

	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The grant has no FK to local_release. Bypass the unrelated library
		// reachability triggers so this test can model a vanished local row.
		if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		for _, statement := range []string{
			`DELETE FROM provider_local_release WHERE local_release_id=?`,
			`DELETE FROM release_artist WHERE release_id=?`,
			`DELETE FROM local_release WHERE id=?`,
		} {
			if _, err := tx.ExecContext(ctx, statement, staleReleaseID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("remove stale local release: %v", err)
	}
	if err := repository.RecoverAutomaticAlbumArtwork(ctx, client); err != nil {
		t.Fatalf("recover missing-release handoff: %v", err)
	}
	var staleOwned bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_automatic_album
		WHERE apply_operation_id=? AND artwork_job_id IS NOT NULL)`, staleApply).Scan(ctx, &staleOwned); err != nil {
		t.Fatal(err)
	}
	if staleOwned {
		t.Fatal("stale grant kept its artwork owner")
	}
	if current := readArtworkHandoff(t, ctx, db, exactApply); current.JobID != exactOwner.JobID || current.Delivery != exactDelivery {
		t.Fatalf("stale recovery changed the exact owner: %+v", current)
	}
	if err := library.MarkCoverArtArchiveFrontAbsent(ctx, exactMBID); err != nil {
		t.Fatal(err)
	}
	staleAttempt := startArtworkExecution(t, ctx, db, exactOwner.JobID.Int64)
	execution := startArtworkExecution(t, ctx, db, exactOwner.JobID.Int64)
	staleTime := execution
	otherTime := execution.AttemptedAt.Add(time.Second)
	staleTime.AttemptedAt = &otherTime
	for _, stale := range []persistence.AutomaticAlbumJobExecution{staleAttempt, staleTime} {
		if err := repository.CompleteAutomaticAlbumArtwork(ctx, stale, exactMBID, client); err != nil {
			t.Fatalf("complete stale execution: %v", err)
		}
		if err := repository.FailAutomaticAlbumArtwork(ctx, stale, exactMBID); err != nil {
			t.Fatalf("fail stale execution: %v", err)
		}
	}
	if current := readArtworkHandoff(t, ctx, db, exactApply); current.JobID != exactOwner.JobID || current.Delivery != exactDelivery {
		t.Fatalf("stale execution changed current owner: %+v", current)
	}
	if err := repository.CompleteAutomaticAlbumArtwork(ctx, execution, exactMBID, client); err != nil {
		t.Fatalf("complete exact owner after stale recovery: %v", err)
	}
	if got := countAutomaticAlbumJobs(t, ctx, db, exactApply); got != 1 {
		t.Fatalf("exact owner after stale recovery created %d album jobs, want 1", got)
	}
	if after := readArtworkHandoff(t, ctx, db, exactApply); after.JobID.Valid || after.Delivery == exactDelivery {
		t.Fatalf("exact owner after stale recovery was not advanced: %+v", after)
	}
}

func insertAutomaticAlbumRequest(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID) uuid.UUID {
	t.Helper()
	delivery := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The test owns no matching receipt chain; disable FK enforcement only
		// for this synthetic durable album request row.
		if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope)
			VALUES(?,?,?,?,'[{}]'::jsonb)`, applyID, delivery, uuid.New(), uuid.New()).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id) VALUES(?,1)`, applyID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return delivery
}
