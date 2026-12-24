//go:build integration

package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestLibraryEditionArtworkContinuesSameRiverDeliveryPastAttemptLimit(t *testing.T) {
	t.Parallel()
	t.Run("prepared front is not repeated", func(t *testing.T) {
		t.Parallel()
		testLibraryEditionArtworkContinuesSameRiverDelivery(t, false)
	})
	t.Run("failed front is rechecked only after gallery", func(t *testing.T) {
		t.Parallel()
		testLibraryEditionArtworkContinuesSameRiverDelivery(t, true)
	})
}

func testLibraryEditionArtworkContinuesSameRiverDelivery(t *testing.T, failFront bool) {
	t.Helper()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	edition := uuid.NewString()
	seedGalleryEligibleEdition(t, ctx, db, edition)

	const images = 8
	list := make([]string, images)
	for i := range list {
		list[i] = fmt.Sprintf(`{"id":%d}`, 1000+i)
	}
	listing := []byte(`{"images":[` + strings.Join(list, ",") + `]}`)
	_, pngBytes, _, _ := independentFrontArchive(t, edition)
	var originals, listings, fronts atomic.Int32
	archive := coverart.NewClient(&http.Client{Transport: testArchiveTransport(func(req *http.Request) (*http.Response, error) {
		data, mime := pngBytes, "image/png"
		switch path := strings.TrimPrefix(req.URL.Path, "/release/"+edition); {
		case path == "":
			listings.Add(1)
			data, mime = listing, "application/json"
		case path == "/front":
			fronts.Add(1)
		case strings.HasPrefix(path, "/100") && len(path) == 5:
			originals.Add(1)
		default:
			return nil, fmt.Errorf("unexpected CAA request %s", req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {mime}},
			Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)), Request: req,
		}, nil
	})})
	repository := persistence.NewLibraryRepository(db)
	provider := &editionGalleryTurnProviderProbe{
		ProviderArtwork: service.NewProviderArtwork(repository, archive, nil).
			WithPublicationCoverDerivatives(service.NewPublicationCoverDerivatives(repository)),
		failFirstSelection: failFront,
	}
	worker := NewLibraryEditionArtworkWorker(provider)
	type turnWork struct{ originals, selections int32 }
	turnSizes := make(chan turnWork, images+1)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, job *river.Job[service.LibraryEditionArtworkArgs]) error {
			before := originals.Load()
			err := worker.Work(ctx, job)
			turnSizes <- turnWork{originals: originals.Load() - before, selections: provider.selections.Load()}
			return err
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	events, unsubscribe := client.Subscribe(river.EventKindJobSnoozed, river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	delivery, err := client.Insert(ctx, service.LibraryEditionArtworkArgs{ReleaseMBID: edition}, persistence.ReleaseArtworkInsertOpts(3))
	if err != nil {
		t.Fatal(err)
	}
	var lastAttemptedAt time.Time
	snoozes := 0
turns:
	for {
		select {
		case event := <-events:
			row := event.Job
			if row.ID != delivery.Job.ID || row.MaxAttempts != 5 || len(row.Errors) != 0 ||
				row.AttemptedAt == nil || !row.AttemptedAt.After(lastAttemptedAt) {
				t.Fatalf("unexpected gallery turn on %s: %+v", event.Kind, row)
			}
			lastAttemptedAt = *row.AttemptedAt
			work := <-turnSizes
			if work.originals > 1 {
				t.Fatalf("one execution requested %d gallery originals", work.originals)
			}
			if event.Kind == river.EventKindJobCompleted {
				if row.State != rivertype.JobStateCompleted || row.Attempt != 1 {
					t.Fatalf("gallery completion spent ordinary retries: %+v", row)
				}
				break turns
			}
			if event.Kind != river.EventKindJobSnoozed || row.Attempt != 0 {
				t.Fatalf("gallery continuation was not an unspent snooze: %s %+v", event.Kind, row)
			}
			if work.selections != 1 {
				t.Fatalf("front/default preparation ran %d times before gallery completion", work.selections)
			}
			snoozes++
		case <-ctx.Done():
			t.Fatalf("did not finish gallery after %d handoffs: %v", snoozes, ctx.Err())
		}
	}

	wantSelections := int32(1)
	if failFront {
		wantSelections++
	}
	if snoozes <= 5 || originals.Load() != images || listings.Load() != 1 || fronts.Load() != 1 || provider.selections.Load() != wantSelections {
		t.Fatalf("gallery execution counts: handoffs=%d originals=%d listings=%d fronts=%d selection=%d",
			snoozes, originals.Load(), listings.Load(), fronts.Load(), provider.selections.Load())
	}
	cached, err := repository.ReadCoverArtArchiveRelease(ctx, edition)
	if err != nil || cached.GalleryStatus != persistence.CoverArtArchiveGalleryComplete || cached.GalleryError != nil {
		t.Fatalf("final gallery state: %+v, %v", cached, err)
	}
	for i := range images {
		image, err := repository.ReadCoverArtArchiveImage(ctx, edition, fmt.Sprint(1000+i))
		if err != nil || !bytes.Equal(image.Data, pngBytes) {
			t.Fatalf("original %d was not durable: size %d, %v", 1000+i, len(image.Data), err)
		}
	}
}

func seedGalleryEligibleEdition(t *testing.T, ctx context.Context, db *bun.DB, edition string) uuid.UUID {
	t.Helper()
	releaseID, _ := seedAutomaticAlbumArtworkRequest(t, ctx, db, uuid.New(), edition)
	if _, err := db.ExecContext(ctx, `WITH track AS (
		INSERT INTO local_track(id,title) VALUES (?,'Gallery track') RETURNING id
	), position AS (
		INSERT INTO release_track(id,release_id,track_id,position) SELECT ?,?,id,0 FROM track RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM position
		ON CONFLICT (release_id,medium) DO NOTHING
	), variant AS (
		INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256') RETURNING source_sha256 AS id
	)
	INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method)
	SELECT ?,track.id,variant.id,false,true,'manual' FROM track,variant`,
		uuid.New(), uuid.New(), releaseID, sha256.Sum256([]byte(uuid.NewString())), uuid.New()); err != nil {
		t.Fatal(err)
	}
	return releaseID
}

func TestLibraryEditionArtworkExplicitGalleryRetryRecoversAndResumesOnlyScopedOriginals(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	edition := uuid.New()
	mbid := edition.String()
	releaseID := seedGalleryEligibleEdition(t, ctx, db, mbid)
	repository := persistence.NewLibraryRepository(db)
	listing := []persistence.CoverArtArchiveImage{{ID: "100"}, {ID: "200"}, {ID: "300"}, {ID: "400"}, {ID: "500"}}
	if err := repository.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, listing); err != nil {
		t.Fatal(err)
	}
	_, pngBytes, _, _ := independentFrontArchive(t, mbid)
	if err := repository.SaveCoverArtArchiveImageData(ctx, mbid, "400", pngBytes, "image/png", true); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"100", "200", "500"} {
		for range persistence.CoverArtOriginalMaxRequests {
			claim := uuid.New()
			if err := repository.ReserveCoverArtOriginalRequest(ctx, edition, id, claim); err != nil {
				if errors.Is(err, persistence.ErrCoverArtOriginalRequestExhausted) {
					break
				}
				t.Fatal(err)
			}
			if err := repository.FinishCoverArtOriginalRequest(ctx, edition, id, claim, persistence.CoverArtOriginalRequestConsumed); err != nil {
				t.Fatal(err)
			}
		}
	}
	const offset = 24
	const etag = `"explicit-retry-original"`
	prefix := persistence.CoverArtArchiveResume{
		ImageID: "100", MIME: "image/png", ETag: etag, TotalSizeBytes: int64(len(pngBytes)), Data: pngBytes[:offset],
	}
	if err := repository.SaveCoverArtArchiveResume(ctx, mbid, prefix); err != nil {
		t.Fatal(err)
	}

	var exchanges atomic.Int32
	archivePath := fmt.Sprintf("/download/mbid-%s/mbid-%s-100.png", mbid, mbid)
	archive := coverart.NewClient(&http.Client{Transport: testArchiveTransport(func(req *http.Request) (*http.Response, error) {
		exchanges.Add(1)
		response := &http.Response{Header: make(http.Header), Body: http.NoBody, Request: req}
		switch {
		case req.URL.Host == "coverartarchive.org" && req.URL.Path == "/release/"+mbid+"/100":
			response.StatusCode = http.StatusTemporaryRedirect
			response.Header.Set("Location", "https://archive.org"+archivePath)
		case req.URL.Host == "archive.org" && req.URL.Path == archivePath:
			if req.Header.Get("Range") != "bytes=24-" || req.Header.Get("If-Range") != etag {
				return nil, fmt.Errorf("expected verified Range resume, got %v", req.Header)
			}
			response.StatusCode = http.StatusPartialContent
			response.Header.Set("Content-Type", "image/png")
			response.Header.Set("ETag", etag)
			response.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(pngBytes)-1, len(pngBytes)))
			response.ContentLength = int64(len(pngBytes) - offset)
			response.Body = io.NopCloser(bytes.NewReader(pngBytes[offset:]))
		default:
			return nil, fmt.Errorf("unexpected CAA request %s", req.URL)
		}
		return response, nil
	})})
	provider := &editionGalleryTurnProviderProbe{
		ProviderArtwork: service.NewProviderArtwork(repository, archive, nil),
	}
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewLibraryEditionArtworkWorker(provider))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	scheduler := service.NewReleaseArtworkScheduler(repository, client)
	if err := scheduler.EnqueueEdition(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	// A delayed ordinary delivery still owns its normal identity and must not
	// absorb the batch or gain front/gallery preparation from it.
	var ordinaryID int64
	if err := db.NewRaw(`UPDATE river_job SET state='scheduled', scheduled_at=now()+interval '1 hour'
		WHERE args->>'release_mbid'=? RETURNING id`, mbid).Scan(ctx, &ordinaryID); err != nil {
		t.Fatal(err)
	}
	gallery := service.NewReleaseCoverGallery(repository, client)
	status, err := gallery.Read(ctx, releaseID)
	if err != nil {
		t.Fatal(err)
	}
	targets := []service.ReleaseCoverGalleryTarget{
		{ImageID: "300", ExhaustedEpoch: "1"}, // Not exhausted.
		{ImageID: "400", ExhaustedEpoch: "1"}, // Already ready.
	}
	for _, item := range status.Items {
		if item.Status == "exhausted" {
			targets = append(targets, service.ReleaseCoverGalleryTarget{
				ImageID: item.ImageID, ExhaustedEpoch: item.ExhaustedEpoch,
			})
		}
		if item.ImageID == "100" && (item.SavedBytes != offset || item.TotalBytes == nil || *item.TotalBytes != int64(len(pngBytes))) {
			t.Fatalf("read-only progress lost resumable prefix: %+v", item)
		}
	}
	count, err := gallery.Retry(ctx, releaseID, mbid, targets)
	if err != nil || count != 3 || exchanges.Load() != 0 {
		t.Fatalf("admission: accepted=%d, exchanges=%d, error=%v", count, exchanges.Load(), err)
	}
	// This accepted target becomes ready before River starts. Neither ready
	// target (400 at admission, 200 at execution) may issue any requests.
	if err := repository.SaveCoverArtArchiveImageData(ctx, mbid, "200", pngBytes, "image/png", true); err != nil {
		t.Fatal(err)
	}
	// Recover a missing River row after a newer epoch has superseded another
	// target. Recovery must preserve the old scope, not take the newer epoch.
	if _, err := db.ExecContext(ctx, `UPDATE cover_art_original_request_budget SET epoch=epoch+1
		WHERE release_mbid=? AND original_id='500'`, mbid); err != nil {
		t.Fatal(err)
	}
	var missingID int64
	if err := db.NewRaw(`DELETE FROM river_job WHERE args->>'release_mbid'=? AND id<>? RETURNING id`,
		mbid, ordinaryID).Scan(ctx, &missingID); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverLibraryArtworkDeliveries(ctx, missingID, client); err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	select {
	case event := <-events:
		if event.Kind != river.EventKindJobCompleted || event.Job.ID == ordinaryID ||
			event.Job.ID == missingID || len(event.Job.Errors) != 0 {
			t.Fatalf("batch did not complete as a separate delivery: %s %+v", event.Kind, event.Job)
		}
	case <-ctx.Done():
		t.Fatalf("batch never completed: %v", ctx.Err())
	}
	ordinary, err := client.JobGet(ctx, ordinaryID)
	if err != nil || ordinary.State != rivertype.JobStateScheduled || ordinary.Attempt != 0 {
		t.Fatalf("batch changed the ordinary job: %+v, %v", ordinary, err)
	}
	image, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "100")
	if err != nil || !bytes.Equal(image.Data, pngBytes) {
		t.Fatalf("resumed cache bytes=%d, error=%v", len(image.Data), err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "100", "image/png"); err != nil || found {
		t.Fatalf("consumed checkpoint found=%v, error=%v", found, err)
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete ||
		state.FrontStatus != persistence.CoverArtArchiveUnchecked || exchanges.Load() != 2 || provider.selections.Load() != 0 {
		t.Fatalf("batch affected out-of-scope work: gallery=%s front=%s exchanges=%d defaults=%d error=%v",
			state.GalleryStatus, state.FrontStatus, exchanges.Load(), provider.selections.Load(), err)
	}
	var otherJobs, coverSelections int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM river_job WHERE queue<>?) AS other_jobs,
		(SELECT count(*) FROM release_publication_cover WHERE release_id=?) AS cover_selections`,
		persistence.LibraryReleaseCoversQueue, releaseID).Scan(ctx, &otherJobs, &coverSelections); err != nil {
		t.Fatal(err)
	}
	if otherJobs != 0 || coverSelections != 0 {
		t.Fatalf("batch leaked publication work: other jobs=%d, cover selections=%d", otherJobs, coverSelections)
	}
}

func TestLibraryEditionArtworkExplicitGalleryRetryParksUntilOwnerEligible(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		duringFetch bool
	}{
		{name: "lost before selection"},
		{name: "lost between redirect and original reservation", duringFetch: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			mbid := uuid.NewString()
			owner := seedGalleryEligibleEdition(t, ctx, db, mbid)
			other := uuid.New()
			if _, err := db.ExecContext(ctx, `WITH other AS (
				INSERT INTO local_release(id,title) VALUES (?,'Other album') RETURNING id
			) INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
				SELECT other.id, artist.position, artist.artist_id, artist.name, artist.name_join_phrase
				FROM other, release_artist artist WHERE artist.release_id=?`, other, owner); err != nil {
				t.Fatal(err)
			}
			moveSource := func(ctx context.Context, from, to uuid.UUID) error {
				return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO release_medium(release_id,medium)
						SELECT DISTINCT ?::uuid,medium FROM release_track WHERE release_id=?
						ON CONFLICT (release_id,medium) DO NOTHING`, to, from); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE release_track SET release_id=? WHERE release_id=?`, to, from); err != nil {
						return err
					}
					if tt.duringFetch {
						return nil
					}
					// Before selection, leave the edition eligible through
					// a different local owner. Edition-wide checks cannot
					// distinguish this from the accepted owner's binding.
					_, err := tx.ExecContext(ctx, `UPDATE provider_local_release SET local_release_id=? WHERE local_release_id=?`,
						to, from)
					return err
				})
			}
			repo := persistence.NewLibraryRepository(db)
			listing := []persistence.CoverArtArchiveImage{{ID: "100"}, {ID: "200"}}
			if err := repo.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, listing); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO cover_art_original_request_budget
				(release_mbid,original_id,epoch,state,request_count,reason) VALUES (?,'100',4,'exhausted',?,'request_limit')`,
				mbid, persistence.CoverArtOriginalMaxRequests); err != nil {
				t.Fatal(err)
			}
			_, pngBytes, _, _ := independentFrontArchive(t, mbid)
			archivePath := fmt.Sprintf("/download/mbid-%s/mbid-%s-100.png", mbid, mbid)
			var redirects, originals atomic.Int32
			archive := coverart.NewClient(&http.Client{Transport: testArchiveTransport(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.Host == "coverartarchive.org" && req.URL.Path == "/release/"+mbid+"/100":
					if redirects.Add(1) == 1 && tt.duringFetch {
						if err := moveSource(req.Context(), owner, other); err != nil {
							return nil, err
						}
					}
					return &http.Response{
						StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {"https://archive.org" + archivePath}},
						Body: http.NoBody, Request: req,
					}, nil
				case req.URL.Host == "archive.org" && req.URL.Path == archivePath:
					originals.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}},
						Body: io.NopCloser(bytes.NewReader(pngBytes)), ContentLength: int64(len(pngBytes)), Request: req,
					}, nil
				default:
					return nil, fmt.Errorf("unexpected CAA request %s", req.URL)
				}
			})})
			provider := &editionGalleryTurnProviderProbe{ProviderArtwork: service.NewProviderArtwork(repo, archive, nil)}
			client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, NewLibraryEditionArtworkWorker(provider))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			gallery := service.NewReleaseCoverGallery(repo, client)
			targets := []service.ReleaseCoverGalleryTarget{{ImageID: "100", ExhaustedEpoch: "4"}}
			if count, err := gallery.Retry(ctx, owner, mbid, targets); err != nil || count != 1 {
				t.Fatalf("admission accepted=%d, error=%v", count, err)
			}
			var jobID int64
			if err := db.NewRaw(`SELECT id FROM river_job WHERE args->>'release_mbid'=?`, mbid).Scan(ctx, &jobID); err != nil {
				t.Fatal(err)
			}
			if !tt.duringFetch {
				if err := moveSource(ctx, owner, other); err != nil {
					t.Fatal(err)
				}
				if eligible, err := repo.CoverArtArchiveGalleryEligible(ctx, mbid); err != nil || !eligible {
					t.Fatalf("the replacement owner must keep the edition gallery-eligible: %v, %v", eligible, err)
				}
			}
			events, unsubscribe := client.Subscribe(river.EventKindJobSnoozed, river.EventKindJobCompleted, river.EventKindJobFailed)
			defer unsubscribe()
			if err := client.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer stopRiverClient(t, client)
			awaitEvent := func(want river.EventKind) *rivertype.JobRow {
				t.Helper()
				select {
				case event := <-events:
					if event.Kind != want || event.Job.ID != jobID || len(event.Job.Errors) != 0 {
						t.Fatalf("expected %s on job %d, got %s %+v", want, jobID, event.Kind, event.Job)
					}
					return event.Job
				case <-ctx.Done():
					t.Fatalf("never received %s for explicit retry: %v", want, ctx.Err())
					return nil
				}
			}
			parked := awaitEvent(river.EventKindJobSnoozed)
			var wake time.Time
			var owed bool
			if err := db.NewRaw(`SELECT next_wake_at, continuation_owed FROM library_artwork_delivery WHERE river_job_id=?`,
				jobID).Scan(ctx, &wake, &owed); err != nil {
				t.Fatal(err)
			}
			var epoch int64
			var debits int
			if err := db.NewRaw(`SELECT epoch,request_count FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id='100'`, mbid).Scan(ctx, &epoch, &debits); err != nil {
				t.Fatal(err)
			}
			wantRedirects := int32(0)
			if tt.duringFetch {
				wantRedirects = 1
			}
			if parked.Attempt != 0 || parked.AttemptedAt == nil || !owed || !wake.After(*parked.AttemptedAt) ||
				wake.After(parked.AttemptedAt.Add(2*time.Minute)) ||
				!parked.ScheduledAt.After(*parked.AttemptedAt) || epoch != 5 || debits != 0 ||
				originals.Load() != 0 || redirects.Load() != wantRedirects {
				t.Fatalf("lost eligibility did not park without spending a debit: attempt=%d wake=%v owed=%v epoch=%d debits=%d redirects=%d originals=%d",
					parked.Attempt, wake, owed, epoch, debits, redirects.Load(), originals.Load())
			}
			if err := moveSource(ctx, other, owner); err != nil {
				t.Fatal(err)
			}
			// Advance both persisted clocks to simulate the bounded interval
			// elapsing without slowing the integration test.
			if _, err := db.ExecContext(ctx, `WITH wake AS (
				UPDATE library_artwork_delivery SET next_wake_at=clock_timestamp() WHERE river_job_id=?
			) UPDATE river_job SET scheduled_at=clock_timestamp(), state='available' WHERE id=?`, jobID, jobID); err != nil {
				t.Fatal(err)
			}
			completed := awaitEvent(river.EventKindJobCompleted)
			if err := db.NewRaw(`SELECT epoch,request_count FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id='100'`, mbid).Scan(ctx, &epoch, &debits); err != nil {
				t.Fatal(err)
			}
			image, err := repo.ReadCoverArtArchiveImage(ctx, mbid, "100")
			if err != nil || !bytes.Equal(image.Data, pngBytes) || completed.Attempt != 1 ||
				epoch != 5 || debits != 1 || originals.Load() != 1 || redirects.Load() != wantRedirects+1 ||
				provider.selections.Load() != 0 {
				t.Fatalf("restoration failed to resume only the same target epoch: attempt=%d epoch=%d debits=%d redirects=%d originals=%d error=%v",
					completed.Attempt, epoch, debits, redirects.Load(), originals.Load(), err)
			}
			unscoped, err := repo.ReadCoverArtArchiveImage(ctx, mbid, "200")
			if err != nil || unscoped.Cached {
				t.Fatalf("restored retry affected an unscoped original: cached=%v error=%v", unscoped.Cached, err)
			}
		})
	}
}

type editionGalleryTurnProviderProbe struct {
	*service.ProviderArtwork
	failFirstSelection bool
	selections         atomic.Int32
}

func (probe *editionGalleryTurnProviderProbe) SelectEditionDefaults(ctx context.Context, mbid string) error {
	if probe.selections.Add(1) == 1 && probe.failFirstSelection {
		return errors.New("front default preparation failed")
	}
	return probe.ProviderArtwork.SelectEditionDefaults(ctx, mbid)
}
