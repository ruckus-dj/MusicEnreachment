//go:build integration

package jobs

import (
	"bytes"
	"context"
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
	releaseID, _ := seedAutomaticAlbumArtworkRequest(t, ctx, db, uuid.New(), edition)
	if _, err := db.ExecContext(ctx, `WITH track AS (
		INSERT INTO local_track(id,title) VALUES (?,'Gallery track') RETURNING id
	), position AS (
		INSERT INTO release_track(id,release_id,track_id,position) SELECT ?,?,id,0 FROM track
	), variant AS (
		INSERT INTO media_variant(id,size_bytes) VALUES (?,1) RETURNING id
	)
	INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method)
	SELECT ?,track.id,variant.id,false,true,'manual' FROM track,variant`,
		uuid.New(), uuid.New(), releaseID, uuid.New(), uuid.New()); err != nil {
		t.Fatal(err)
	}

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
