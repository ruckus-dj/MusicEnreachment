//go:build integration

package jobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestArtworkWorkersSnoozeLostOriginalClaimPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, worker := range []struct {
		name        string
		independent bool
	}{
		{name: "edition front retry"},
		{name: "independent first cover on final attempt", independent: true},
	} {
		t.Run(worker.name, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			edition := uuid.New()
			repository := persistence.NewLibraryRepository(db)
			_, frontBytes, _, _ := independentFrontArchive(t, edition.String())
			var requests atomic.Int32
			archive := coverart.NewClient(&http.Client{Transport: testArchiveTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "coverartarchive.org" || req.URL.Path != "/release/"+edition.String()+"/front" {
					return nil, errors.New("unexpected cover request")
				}
				requests.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}},
					Body: io.NopCloser(bytes.NewReader(frontBytes)), ContentLength: int64(len(frontBytes)), Request: req,
				}, nil
			})})
			provider := service.NewProviderArtwork(repository, archive, nil).
				WithPublicationCoverDerivatives(service.NewPublicationCoverDerivatives(repository))
			firstCover := &busyFirstCoverFixture{provider: provider}
			var args river.JobArgs = service.LibraryEditionArtworkArgs{ReleaseMBID: edition.String(), FrontOnly: true}
			if worker.independent {
				apply := uuid.New()
				release, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, apply, edition.String())
				args = persistence.AutomaticAlbumFirstCoverArgs{
					ApplyOperationID: apply, Delivery: delivery, ReleaseID: release, EditionID: edition, PositionID: uuid.New(),
				}
			}

			// A dispatched reservation whose owner disappeared must not be
			// refunded by another worker or consume that job's final attempt.
			const target = persistence.CoverArtOriginalUnresolvedFront
			if err := repository.ReserveCoverArtOriginalRequest(ctx, edition, target, uuid.New()); err != nil {
				t.Fatal(err)
			}
			var expiry time.Time
			if err := db.NewRaw(`SELECT claim_expires_at FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id=?`, edition, target).Scan(ctx, &expiry); err != nil {
				t.Fatal(err)
			}
			client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, NewLibraryEditionArtworkWorker(provider))
				river.AddWorker(workers, NewAutomaticAlbumFirstCoverWorker(firstCover, firstCover, nil))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			events, unsubscribe := client.Subscribe(river.EventKindJobSnoozed, river.EventKindJobCompleted, river.EventKindJobFailed)
			defer unsubscribe()
			queue := service.LibraryReleaseCoversQueue
			if worker.independent {
				queue = persistence.LibraryFirstCoversQueue
			}
			insert, err := client.Insert(ctx, args, &river.InsertOpts{Queue: queue, MaxAttempts: 1})
			if err != nil {
				t.Fatal(err)
			}
			if a, ok := args.(persistence.AutomaticAlbumFirstCoverArgs); ok {
				if _, err := db.ExecContext(ctx, `UPDATE publication_automatic_album SET scope=jsonb_build_array(jsonb_build_object('position_id',?::text))
					WHERE apply_operation_id=?;
					INSERT INTO publication_automatic_album_cover_demand(apply_operation_id,album_delivery,position_id,edition_id,job_id)
					VALUES (?,?,?,?,?)`, a.PositionID, a.ApplyOperationID, a.ApplyOperationID, a.Delivery, a.PositionID, edition, insert.Job.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := client.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer stopRiverClient(t, client)
			receive := func(want river.EventKind) *rivertype.JobRow {
				t.Helper()
				select {
				case event := <-events:
					if event.Kind != want || event.Job.ID != insert.Job.ID {
						t.Fatalf("got River event %v for %d; want %v on job %d", event.Kind, event.Job.ID, want, insert.Job.ID)
					}
					return event.Job
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nil
				}
			}
			assertClaim := func(want int, wantState string, wantActive bool) {
				t.Helper()
				var count int
				var state string
				var active bool
				err := db.NewRaw(`SELECT request_count, state, claim_expires_at IS NOT NULL FROM cover_art_original_request_budget
					WHERE release_mbid=? AND original_id=?`, edition, target).Scan(ctx, &count, &state, &active)
				if err != nil || count != want || state != wantState || active != wantActive {
					t.Fatalf("claim = %d/%s/%v, %v; want %d/%s/%v", count, state, active, err, want, wantState, wantActive)
				}
			}
			job := receive(river.EventKindJobSnoozed)
			if job.State != rivertype.JobStateScheduled || job.Attempt != 0 || len(job.Errors) != 0 ||
				job.ScheduledAt.Before(expiry) || job.ScheduledAt.After(expiry.Add(3*time.Second)) {
				t.Fatalf("expected unspent attempt snoozed to lease expiry %v, got %+v", expiry, job)
			}
			front, err := repository.ReadCoverArtArchiveFront(ctx, edition.String())
			if err != nil || front.Checked || front.LastError != nil || requests.Load() != 0 ||
				firstCover.fallbacks.Load() != 0 || firstCover.settlements.Load() != 0 {
				t.Fatalf("busy claim dispatched or changed readiness: front=%+v err=%v requests=%d", front, err, requests.Load())
			}
			assertClaim(1, "pending", true)

			// Simulate the claimant expiring just now. Its debit is still
			// spent, and the next execution observes the cooldown, not a
			// denial that should trigger the final-attempt fallback.
			if err := db.NewRaw(`UPDATE cover_art_original_request_budget SET claim_expires_at=clock_timestamp()-interval '1 second'
				WHERE release_mbid=? AND original_id=? RETURNING claim_expires_at`, edition, target).Scan(ctx, &expiry); err != nil {
				t.Fatal(err)
			}
			if _, err := client.JobRetry(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			job = receive(river.EventKindJobSnoozed)
			var retryAt time.Time
			if err := db.NewRaw(`SELECT retry_at FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id=?`, edition, target).Scan(ctx, &retryAt); err != nil {
				t.Fatal(err)
			}
			if !retryAt.Equal(expiry.Add(5*time.Second)) || job.Attempt != 0 || len(job.Errors) != 0 ||
				job.ScheduledAt.Before(retryAt) || requests.Load() != 0 ||
				firstCover.fallbacks.Load() != 0 || firstCover.settlements.Load() != 0 {
				t.Fatalf("cooldown %v after expired lease %v did not defer the same job: %+v", retryAt, expiry, job)
			}
			assertClaim(1, "pending", false)

			// Release that same durable delivery once the cooldown has
			// elapsed, without a wall-clock sleep in the integration test.
			if _, err := db.NewRaw(`UPDATE cover_art_original_request_budget SET retry_at=clock_timestamp()-interval '1 minute'
				WHERE release_mbid=? AND original_id=?`, edition, target).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := client.JobRetry(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			job = receive(river.EventKindJobCompleted)
			if job.Attempt != 1 || requests.Load() != 1 || firstCover.fallbacks.Load() != 0 {
				t.Fatalf("retry attempt=%d, requests=%d, fallbacks=%d", job.Attempt, requests.Load(), firstCover.fallbacks.Load())
			}
			front, err = repository.ReadCoverArtArchiveFront(ctx, edition.String())
			if err != nil || !bytes.Equal(front.Data, frontBytes) {
				t.Fatalf("retry did not cache the front: found=%v err=%v", front.Found, err)
			}
			assertClaim(2, "succeeded", false)
			cached, err := repository.ReadCoverArtArchiveRelease(ctx, edition.String())
			if err != nil || cached.GalleryStatus != persistence.CoverArtArchiveUnchecked {
				t.Fatalf("front-only retry changed gallery state to %q: %v", cached.GalleryStatus, err)
			}
		})
	}
}

type busyFirstCoverFixture struct {
	provider    *service.ProviderArtwork
	fallbacks   atomic.Int32
	settlements atomic.Int32
}

func (fixture *busyFirstCoverFixture) PrepareAutomaticAlbumFirstCover(ctx context.Context, args persistence.AutomaticAlbumFirstCoverArgs) error {
	return fixture.provider.AcquireAutomaticFirstCover(ctx, args.ReleaseID, args.EditionID)
}

func (fixture *busyFirstCoverFixture) FallbackAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs) error {
	fixture.fallbacks.Add(1)
	return errors.New("live claim spent the final cover fallback")
}

func (fixture *busyFirstCoverFixture) FinishAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs, persistence.AutomaticAlbumJobExecution, bool, persistence.RiverInserter, *deliverydiagnostic.DeliveryOutput) error {
	fixture.settlements.Add(1)
	return nil
}
