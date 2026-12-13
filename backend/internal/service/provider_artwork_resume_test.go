package service

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestResumeStoreContextAlwaysUsesBoundedUncancelledContext(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, cancelBounded := resumeStoreContext(parent)
	defer cancelBounded()
	if err := ctx.Err(); err != nil {
		t.Fatalf("bounded resume context is already cancelled: %v", err)
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > artworkResumeSaveTimeout {
		t.Fatalf("bounded resume context deadline = %v, present=%v", deadline, ok)
	}
	cancel()
	if err := ctx.Err(); err != nil {
		t.Fatalf("parent cancellation reached the bounded resume context: %v", err)
	}
}

func TestArtworkFailureWithoutClaimCannotChangeCheckpoint(t *testing.T) {
	t.Parallel()
	store := &artworkResumeStoreFixture{}
	service := &ProviderArtwork{store: store}
	result := coverart.Result{
		OriginalID: "42", MIME: "image/png", ETag: `"strong"`, Total: 1000,
		Witness: coverart.ResumeWitness{ImageID: "42", MIME: "image/png", Generation: uuid.NewString()},
	}
	for _, invalid := range []bool{false, true} {
		if err := service.finishArtworkDownloadFailure(t.Context(), "release", bytes.Repeat([]byte{0x42}, 600), result, invalid, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.saved) != 0 || len(store.deleted) != 0 {
		t.Fatalf("unclaimed transfer changed a previous checkpoint: saved=%d deleted=%v", len(store.saved), store.deleted)
	}
}

func TestArtworkCacheWriteWithoutClaimDoesNotDeleteCheckpoint(t *testing.T) {
	t.Parallel()
	cache := newProviderArtworkStoreFixture()
	store := &artworkResumeStoreFixture{providerArtworkStore: cache}
	service := &ProviderArtwork{store: store}
	edition := uuid.NewString()
	data := []byte("validated front bytes")
	result := coverart.Result{
		OriginalID: "42", MIME: "image/png",
		Witness: coverart.ResumeWitness{ImageID: "42", MIME: "image/png", Generation: uuid.NewString()},
	}
	if err := service.commitArtworkDownload(t.Context(), edition, "", data, result); err != nil {
		t.Fatal(err)
	}
	got, err := cache.ReadCoverArtArchiveFront(t.Context(), edition)
	if err != nil || !bytes.Equal(got.Data, data) || len(store.deleted) != 0 {
		t.Fatalf("cached bytes = %q, error=%v, checkpoint deletions=%v", got.Data, err, store.deleted)
	}
}

func TestFinishArtworkDownloadFailureBindsUsablePrefixToClaim(t *testing.T) {
	t.Parallel()
	ambiguous := errors.New("injected ambiguous settlement")
	for _, tt := range []struct {
		name       string
		id         string
		noClaim    bool
		stale      bool
		invalid    bool
		changed    bool
		writeErr   error
		wantErr    error
		wantJoint  int
		wantPrefix bool
	}{
		{name: "exact claim after shutdown", id: "42", wantJoint: 1, wantPrefix: true},
		{name: "changed 200 invalidates and settles partial", id: "42", changed: true, wantJoint: 1, wantPrefix: true},
		{name: "decode failure invalidates without partial", id: "42", invalid: true, wantJoint: 1},
		{name: "ambiguous result not separately consumed", id: "42", writeErr: ambiguous, wantErr: ambiguous, wantJoint: 1, wantPrefix: true},
		{name: "expired claim not applied", id: "42", stale: true, wantErr: errArtworkOriginalNotApplied, wantJoint: 1, wantPrefix: true},
		{name: "wrong original", id: "43", wantJoint: 1},
		{name: "blank original", wantJoint: 1},
		{name: "production claim missing", id: "42", noClaim: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release, token := uuid.New(), uuid.New()
			resumes := &artworkResumeStoreFixture{}
			budget := &artworkPrefixSettlementFixture{
				t: t, release: release, token: token, writeErr: tt.writeErr, stale: tt.stale,
				wantPrefix: tt.wantPrefix, wantInvalidate: tt.invalid || tt.changed,
			}
			service := &ProviderArtwork{store: resumes, originals: budget}
			data := bytes.Repeat([]byte{0x42}, 600)
			result := coverart.Result{OriginalID: tt.id, MIME: "image/png", ETag: `"strong"`, Total: 1000}
			if tt.changed || tt.invalid {
				generation := uuid.New()
				result.Witness = coverart.ResumeWitness{ImageID: "42", MIME: "image/png", Generation: generation.String()}
				budget.wantWitness = &persistence.CoverArtArchiveResumeWitness{ImageID: "42", MIME: "image/png", Generation: generation}
			}
			result.InvalidateResume = tt.changed
			if !tt.noClaim {
				result.OriginalRequest = &artworkOriginalRequest{
					store: budget, releaseID: release, originalID: "42", token: token, settleBy: time.Now().Add(time.Minute),
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := service.finishArtworkDownloadFailure(ctx, release.String(), data, result, tt.invalid, nil); !errors.Is(err, tt.wantErr) {
				t.Fatalf("settlement error = %v, want %v", err, tt.wantErr)
			}
			if budget.joint != tt.wantJoint || len(resumes.saved) != 0 || len(resumes.deleted) != 0 {
				t.Fatalf("joint=%d, unbound saves=%d, unbound deletions=%v", budget.joint, len(resumes.saved), resumes.deleted)
			}
		})
	}
}

type artworkPrefixSettlementFixture struct {
	providerArtworkOriginalStore
	t                          *testing.T
	release, token             uuid.UUID
	writeErr                   error
	stale                      bool
	joint                      int
	wantPrefix, wantInvalidate bool
	wantWitness                *persistence.CoverArtArchiveResumeWitness
}

func (store *artworkPrefixSettlementFixture) FinishCoverArtOriginalRequestFailure(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, observed *persistence.CoverArtArchiveResumeWitness, invalidate bool, prefix *persistence.CoverArtArchiveResume) (bool, error) {
	store.joint++
	if ctx.Err() != nil || release != store.release || originalID != "42" || token != store.token ||
		(prefix != nil) != store.wantPrefix || invalidate != store.wantInvalidate ||
		(observed == nil) != (store.wantWitness == nil) || observed != nil && *observed != *store.wantWitness {
		store.t.Fatalf("unexpected settlement intent: original=%q, invalidate=%v, witness=%+v, prefix present=%v", originalID, invalidate, observed, prefix != nil)
	}
	if prefix != nil && (prefix.ImageID != "42" || prefix.MIME != "image/png" || prefix.ETag != `"strong"` || prefix.TotalSizeBytes != 1000 ||
		!bytes.Equal(prefix.Data, bytes.Repeat([]byte{0x42}, 600))) {
		store.t.Fatal("incorrect partial payload")
	}
	return !store.stale && store.writeErr == nil, store.writeErr
}

type artworkResumeStoreFixture struct {
	providerArtworkStore
	saved   []persistence.CoverArtArchiveResume
	deleted []string
}

func (store *artworkResumeStoreFixture) ReadCoverArtArchiveResume(context.Context, string, string, string) (persistence.CoverArtArchiveResume, bool, error) {
	return persistence.CoverArtArchiveResume{}, false, nil
}

func (store *artworkResumeStoreFixture) SaveCoverArtArchiveResume(_ context.Context, _ string, resume persistence.CoverArtArchiveResume) error {
	store.saved = append(store.saved, resume)
	return nil
}

func (store *artworkResumeStoreFixture) DeleteCoverArtArchiveResume(_ context.Context, _ string, imageID string) error {
	store.deleted = append(store.deleted, imageID)
	return nil
}

func (store *artworkResumeStoreFixture) DeleteExpiredCoverArtArchiveResumes(context.Context, time.Time) error {
	return nil
}
