package service

import (
	"bytes"
	"context"
	"testing"
	"time"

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

	if err := service.preserveArtworkResume(context.Background(), "release", nil, result, false); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 0 || len(store.deleted) != 0 {
		t.Fatalf("empty transfer changed a previous checkpoint: saved=%d deleted=%v", len(store.saved), store.deleted)
	}

	if err := service.preserveArtworkResume(context.Background(), "release", bytes.Repeat([]byte{0x42}, 600), result, false); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 1 || len(store.saved[0].Data) != 600 {
		t.Fatalf("usable prefix was not saved: %#v", store.saved)
	}

	if err := service.preserveArtworkResume(context.Background(), "release", bytes.Repeat([]byte{0x42}, 1000), result, false); err != nil {
		t.Fatal(err)
	}
	if len(store.saved) != 1 || len(store.deleted) != 0 {
		t.Fatalf("unvalidated full bytes changed a checkpoint: saved=%d deleted=%v", len(store.saved), store.deleted)
	}

	if err := service.preserveArtworkResume(context.Background(), "release", bytes.Repeat([]byte{0x42}, 600), result, true); err != nil {
		t.Fatal(err)
	}
	if len(store.deleted) != 1 || store.deleted[0] != "42" {
		t.Fatalf("deterministic validation failure did not discard prefix: %v", store.deleted)
	}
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
