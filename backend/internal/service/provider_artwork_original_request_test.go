package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artwork"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestProviderArtworkFrontCacheReadFailureIsNotAnAdmissionWait(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(time.Minute)
	for _, tt := range []struct {
		name string
		wait error
	}{
		{name: "busy", wait: persistence.CoverArtOriginalRequestBusyError{ExpiresAt: deadline}},
		{name: "not due", wait: persistence.CoverArtOriginalRequestNotDueError{RetryAt: deadline}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := newProviderArtworkStoreFixture()
			client := newProviderArtworkClientFixture()
			readErr := errors.New("injected front cache read failure")
			client.frontHook = func(io.Writer) (coverart.Result, error) {
				store.mu.Lock()
				defer store.mu.Unlock()
				store.readReleaseErr = readErr
				return coverart.Result{}, tt.wait
			}
			service := newProviderArtwork(store, client)
			err := service.EnsureFront(t.Context(), uuid.NewString())
			if !errors.Is(err, readErr) || artworkOriginalAdmissionDenied(err) {
				t.Fatalf("front returned %v, want ordinary retry for the cache read failure", err)
			}
		})
	}
}

func TestProviderArtworkRejectedFrontWithIdenticalBytes(t *testing.T) {
	ctx, edition := t.Context(), uuid.New()
	data := providerArtworkPNG(t, color.White)
	store := &originalDeadlineStore{providerArtworkStoreFixture: newProviderArtworkStoreFixture()}
	if err := store.SaveCoverArtArchiveFront(ctx, edition.String(), "", data, "image/png"); err != nil {
		t.Fatal(err)
	}
	service := newProviderArtwork(store, newProviderArtworkClientFixture())
	result := coverart.Result{OriginalID: "42", MIME: "image/png", OriginalRequest: &artworkOriginalRequest{
		store: store, releaseID: edition, originalID: "42", token: uuid.New(), settleBy: time.Now().Add(time.Minute),
	}}
	for _, tt := range []struct{ writeErr, want error }{
		{nil, errArtworkOriginalNotApplied},
		{persistence.ErrCoverFrontStale, persistence.ErrCoverFrontStale},
	} {
		store.write = func(context.Context) error { return tt.writeErr }
		if err := service.commitArtworkDownload(ctx, edition.String(), "", data, result); !errors.Is(err, tt.want) {
			t.Fatalf("identical front returned %v, want %v", err, tt.want)
		}
	}
}

func TestProviderArtworkOriginalWorkExpiresBeforeClaimLease(t *testing.T) {
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, artwork.MaxOriginalDimension+1, 1))); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		front       bool
		duringFetch bool
	}{
		{name: "front write", front: true},
		{name: "gallery write"},
		{name: "expired before front write", front: true, duringFetch: true},
		{name: "expired before gallery write", duringFetch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				waitForDeadline := func(ctx context.Context) error {
					deadline, ok := ctx.Deadline()
					if !ok || !deadline.Before(started.Add(persistence.CoverArtOriginalRequestLease)) {
						t.Fatalf("original work deadline = %v, present=%v", deadline, ok)
					}
					<-ctx.Done()
					return ctx.Err()
				}

				mbid := uuid.NewString()
				client := newProviderArtworkClientFixture()
				client.list = []coverart.Image{{ID: "1"}, {ID: "2"}}
				store := &originalDeadlineStore{
					providerArtworkStoreFixture: newProviderArtworkStoreFixture(),
					write:                       waitForDeadline,
					t:                           t,
				}
				store.eligible[mbid] = true
				provider := newProviderArtwork(store, originalDeadlineClient{
					providerArtworkClientFixture: client,
					body:                         pngData.Bytes(),
					beforeReturn: func(ctx context.Context) {
						if test.duringFetch {
							_ = waitForDeadline(ctx)
						}
					},
				})
				provider.originals = store

				run := provider.EnsureGallery
				if test.front {
					run = provider.EnsureFront
				}
				if err := run(t.Context(), mbid); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("original work error = %v, want deadline exceeded", err)
				}
				wantWrites := 1
				if test.duringFetch {
					wantWrites = 0
				}
				if store.writes != wantWrites || len(store.completeCalls) != 0 || store.reserved != 1 {
					t.Fatalf("cache writes=%d, completions=%v, reservations=%d", store.writes, store.completeCalls, store.reserved)
				}
				if store.settled != test.duringFetch {
					t.Fatalf("failed download settlement = %v, want %v", store.settled, test.duringFetch)
				}
			})
		})
	}
}

type originalDeadlineStore struct {
	*providerArtworkStoreFixture
	write    func(context.Context) error
	t        *testing.T
	writes   int
	reserved int
	claimed  time.Time
	settled  bool
}

func (store *originalDeadlineStore) ReserveCoverArtOriginalRequest(context.Context, uuid.UUID, string, uuid.UUID) error {
	store.reserved++
	store.claimed = time.Now()
	return nil
}

func (store *originalDeadlineStore) FinishCoverArtOriginalRequestFailure(ctx context.Context, _ uuid.UUID, _ string, _ uuid.UUID, _ *persistence.CoverArtArchiveResumeWitness, _ bool, _ *persistence.CoverArtArchiveResume) (bool, error) {
	deadline, ok := ctx.Deadline()
	if !ok || !deadline.Before(store.claimed.Add(persistence.CoverArtOriginalRequestLease)) || ctx.Err() != nil {
		store.t.Fatalf("settlement deadline = %v, present=%v, error=%v", deadline, ok, ctx.Err())
	}
	store.settled = true
	return true, nil
}

func (store *originalDeadlineStore) FinishCoverArtOriginalRequest(context.Context, uuid.UUID, string, uuid.UUID, persistence.CoverArtOriginalRequestDisposition) error {
	store.t.Fatal("deadline path performed a separate budget settlement")
	return nil
}

func (store *originalDeadlineStore) SaveClaimedCoverArtArchiveFront(ctx context.Context, _ uuid.UUID, _ string, _ uuid.UUID, _ []byte, _ string, _ *persistence.CoverArtArchiveResumeWitness) (bool, error) {
	store.writes++
	return false, store.write(ctx)
}

func (store *originalDeadlineStore) SaveClaimedCoverArtArchiveImageData(ctx context.Context, _ uuid.UUID, _ string, _ uuid.UUID, _ []byte, _ string, _ *persistence.CoverArtArchiveResumeWitness) (bool, error) {
	store.writes++
	return false, store.write(ctx)
}

func (store *originalDeadlineStore) SaveClaimedUnprovenCoverArtArchiveFront(ctx context.Context, _ uuid.UUID, _ string, _ uuid.UUID, _ []byte, _ string, _ *persistence.CoverArtArchiveResumeWitness) (bool, error) {
	store.writes++
	return false, store.write(ctx)
}

func (store *originalDeadlineStore) SaveClaimedUnprovenCoverArtArchiveImageData(ctx context.Context, _ uuid.UUID, _, _ string, _ uuid.UUID, _ []byte, _ string, _ *persistence.CoverArtArchiveResumeWitness) (bool, error) {
	store.writes++
	return false, store.write(ctx)
}

type originalDeadlineClient struct {
	*providerArtworkClientFixture
	body         []byte
	beforeReturn func(context.Context)
}

func (client originalDeadlineClient) DownloadFrontWithOptions(ctx context.Context, _ string, destination io.Writer, options coverart.Options) (coverart.Result, error) {
	return client.download(ctx, "", destination, options)
}

func (client originalDeadlineClient) DownloadImageWithOptions(ctx context.Context, _, id string, destination io.Writer, options coverart.Options) (coverart.Result, error) {
	return client.download(ctx, id, destination, options)
}

func (client originalDeadlineClient) download(ctx context.Context, id string, destination io.Writer, options coverart.Options) (coverart.Result, error) {
	claim, err := options.ReserveOriginal(ctx, id)
	if err != nil {
		return coverart.Result{}, err
	}
	size, err := destination.Write(client.body)
	client.beforeReturn(ctx)
	return coverart.Result{Found: true, OriginalID: id, MIME: "image/png", Size: int64(size), OriginalRequest: claim}, err
}

func TestArtworkOriginalFailureDistinguishesBodyWriteFromRead(t *testing.T) {
	t.Parallel()
	exchange := &coverart.OriginalExchange{HTTPStatus: http.StatusPartialContent, Elapsed: time.Second}
	for _, test := range []struct {
		name   string
		err    error
		action deliverydiagnostic.Action
		reason string
	}{
		{"destination write", errors.New("private writer error"), deliverydiagnostic.ActionWriteCoverBody, "write_error"},
		{"cancelled read", context.Canceled, deliverydiagnostic.ActionReadCoverBody, "cancelled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := artworkOriginalFailure(exchange, deliverydiagnostic.WithFacts(test.err, deliverydiagnostic.Facts{
				Stage: deliverydiagnostic.StageProcessingResponse, Action: test.action,
			}))
			if failure == nil || failure.Reason != test.reason || failure.Stage != "processing_response" ||
				failure.HTTPStatus == nil || *failure.HTTPStatus != http.StatusPartialContent {
				t.Fatalf("failure = %+v, want %s during partial response processing", failure, test.reason)
			}
		})
	}
	if failure := artworkOriginalFailure(nil, context.DeadlineExceeded); failure != nil {
		t.Fatalf("unobserved request produced a failure: %+v", failure)
	}
}
