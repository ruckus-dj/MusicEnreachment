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

func TestPreserveArtworkResumeKeepsOlderCheckpointWithoutNewBytes(t *testing.T) {
	store := &artworkResumeStoreFixture{}
	service := &ProviderArtwork{store: store}
	result := coverart.Result{OriginalID: "42", MIME: "image/png", ETag: `"strong"`, Total: 1000}

	if err := service.finishArtworkDownloadFailure(context.Background(), "release", nil, result, false); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 0 || len(store.deleted) != 0 {
		t.Fatalf("empty transfer changed a previous checkpoint: saved=%d deleted=%v", len(store.saved), store.deleted)
	}

	if err := service.finishArtworkDownloadFailure(context.Background(), "release", bytes.Repeat([]byte{0x42}, 600), result, false); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 1 || len(store.saved[0].Data) != 600 {
		t.Fatalf("usable prefix was not saved: %#v", store.saved)
	}

	if err := service.finishArtworkDownloadFailure(context.Background(), "release", bytes.Repeat([]byte{0x42}, 1000), result, false); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 1 || len(store.deleted) != 0 {
		t.Fatalf("unvalidated full bytes changed a checkpoint: saved=%d deleted=%v", len(store.saved), store.deleted)
	}

	if err := service.finishArtworkDownloadFailure(context.Background(), "release", bytes.Repeat([]byte{0x42}, 600), result, true); err != nil {
		t.Fatal(err)
	}
	if len(store.deleted) != 1 || store.deleted[0] != "42" {
		t.Fatalf("deterministic validation failure did not discard prefix: %v", store.deleted)
	}
}

func TestFinishArtworkDownloadFailureBindsUsablePrefixToClaim(t *testing.T) {
	t.Parallel()
	ambiguous := errors.New("injected ambiguous settlement")
	for _, tt := range []struct {
		name        string
		id          string
		noClaim     bool
		writeErr    error
		wantErr     error
		wantJoint   int
		wantConsume int
	}{
		{name: "exact claim after shutdown", id: "42", wantJoint: 1},
		{name: "ambiguous result not separately consumed", id: "42", writeErr: ambiguous, wantErr: ambiguous, wantJoint: 1},
		{name: "wrong original", id: "43", wantConsume: 1},
		{name: "blank original", wantConsume: 1},
		{name: "production claim missing", id: "42", noClaim: true, wantErr: errArtworkOriginalBudgetUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release, token := uuid.New(), uuid.New()
			resumes := &artworkResumeStoreFixture{}
			budget := &artworkPrefixSettlementFixture{t: t, release: release, token: token, writeErr: tt.writeErr}
			service := &ProviderArtwork{store: resumes, originals: budget}
			data := bytes.Repeat([]byte{0x42}, 600)
			result := coverart.Result{OriginalID: tt.id, MIME: "image/png", ETag: `"strong"`, Total: 1000}
			if !tt.noClaim {
				result.OriginalRequest = &artworkOriginalRequest{
					store: budget, releaseID: release, originalID: "42", token: token, settleBy: time.Now().Add(time.Minute),
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := service.finishArtworkDownloadFailure(ctx, release.String(), data, result, false); !errors.Is(err, tt.wantErr) {
				t.Fatalf("settlement error = %v, want %v", err, tt.wantErr)
			}
			if budget.joint != tt.wantJoint || budget.consumed != tt.wantConsume || len(resumes.saved) != 0 {
				t.Fatalf("joint=%d, consumed=%d, unbound saves=%d", budget.joint, budget.consumed, len(resumes.saved))
			}
		})
	}
}

type artworkPrefixSettlementFixture struct {
	providerArtworkOriginalStore
	t               *testing.T
	release, token  uuid.UUID
	writeErr        error
	joint, consumed int
}

func (store *artworkPrefixSettlementFixture) FinishCoverArtOriginalRequestWithPrefix(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID, prefix persistence.CoverArtArchiveResume) error {
	store.joint++
	if ctx.Err() != nil || release != store.release || originalID != "42" || token != store.token ||
		prefix.ImageID != "42" || prefix.MIME != "image/png" || prefix.ETag != `"strong"` || prefix.TotalSizeBytes != 1000 ||
		!bytes.Equal(prefix.Data, bytes.Repeat([]byte{0x42}, 600)) {
		store.t.Fatalf("joint settlement ctx=%v, release=%v, original=%q, token=%v, prefix=%+v", ctx.Err(), release, originalID, token, prefix)
	}
	return store.writeErr
}

func (store *artworkPrefixSettlementFixture) FinishCoverArtOriginalRequest(_ context.Context, release uuid.UUID, originalID string, token uuid.UUID, disposition persistence.CoverArtOriginalRequestDisposition) error {
	store.consumed++
	if release != store.release || originalID != "42" || token != store.token || disposition != persistence.CoverArtOriginalRequestConsumed {
		store.t.Fatalf("ordinary settlement release=%v, original=%q, token=%v, disposition=%q", release, originalID, token, disposition)
	}
	return nil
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
