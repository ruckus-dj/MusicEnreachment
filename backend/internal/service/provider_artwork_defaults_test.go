package service

import (
	"bytes"
	"context"
	"image/color"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type editionDefaultStoreFixture struct {
	*artworkPublicationStoreFixture
	releaseIDs []uuid.UUID
	linked     bool
	linkedMBID string
}

func (store *editionDefaultStoreFixture) ReadLibraryReleaseIDsForMusicBrainzRelease(context.Context, string) ([]uuid.UUID, error) {
	return append([]uuid.UUID(nil), store.releaseIDs...), nil
}

func (store *editionDefaultStoreFixture) ReadReleaseMusicBrainzReleaseID(context.Context, uuid.UUID) (string, bool, error) {
	return store.linkedMBID, store.linked, nil
}

func newEditionDefaultFixture(mbid string, releaseID uuid.UUID, data []byte) *editionDefaultStoreFixture {
	return &editionDefaultStoreFixture{
		artworkPublicationStoreFixture: &artworkPublicationStoreFixture{
			providerArtworkStoreFixture: newProviderArtworkStoreFixture(),
			mbid:                        mbid,
			cover:                       persistence.ReleaseCover{ReleaseID: releaseID, Revision: 1, Mode: "automatic"},
		},
		releaseIDs: []uuid.UUID{releaseID},
		linked:     true,
		linkedMBID: mbid,
	}
}

func TestProviderArtworkSelectEditionDefaultsPreparesWithoutGallery(t *testing.T) {
	ctx := context.Background()
	mbid, releaseID := uuid.NewString(), uuid.New()
	data := providerArtworkPNG(t, color.White)
	store := newEditionDefaultFixture(mbid, releaseID, data)
	client := newProviderArtworkClientFixture()
	if err := store.SaveCoverArtArchiveFront(ctx, mbid, "front", data, "image/png"); err != nil {
		t.Fatal(err)
	}
	derivatives := &publicationCoverDerivativeTriggerFixture{}
	artwork := newProviderArtwork(store, client)
	artwork.acquisition = NewReleaseCoverAcquisition(store, NewReleaseCoverResolver(store, artwork))
	artwork.WithPublicationCoverDerivatives(derivatives)

	if err := artwork.SelectEditionDefaults(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	if store.cover.SelectedGeneration == nil || !bytes.Equal(store.cover.SelectedBytes, data) {
		t.Fatalf("default selection = %+v", store.cover)
	}
	if len(derivatives.calls) == 0 {
		t.Fatal("default selection did not prepare the selected front")
	}
	for _, call := range derivatives.calls {
		if !bytes.Equal(call, data) {
			t.Fatal("default selection prepared different bytes")
		}
	}
	if client.listCallCount() != 0 || client.frontCallCount() != 0 {
		t.Fatal("edition default selection contacted the archive")
	}
	if len(store.candidatesCalls) != 0 || len(store.completeCalls) != 0 {
		t.Fatalf("edition default selection requested gallery: candidates=%v complete=%v", store.candidatesCalls, store.completeCalls)
	}
}

func TestProviderArtworkSelectEditionDefaultsSkipsReboundRelease(t *testing.T) {
	ctx := context.Background()
	mbid, otherMBID, releaseID := uuid.NewString(), uuid.NewString(), uuid.New()
	store := newEditionDefaultFixture(mbid, releaseID, providerArtworkPNG(t, color.White))
	store.linkedMBID = otherMBID
	derivatives := &publicationCoverDerivativeTriggerFixture{}
	artwork := newProviderArtwork(store, newProviderArtworkClientFixture())
	artwork.acquisition = NewReleaseCoverAcquisition(store, NewReleaseCoverResolver(store, artwork))
	artwork.WithPublicationCoverDerivatives(derivatives)

	if err := artwork.SelectEditionDefaults(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	if store.cover.SelectedGeneration != nil || len(derivatives.calls) != 0 {
		t.Fatalf("rebound release received a default cover: %+v, calls=%d", store.cover, len(derivatives.calls))
	}
}

func TestProviderArtworkPrepareForPublicationEnsuresLegacySelectedDerivative(t *testing.T) {
	ctx := context.Background()
	mbid, releaseID, generation := uuid.NewString(), uuid.New(), uuid.New()
	data := providerArtworkPNG(t, color.Black)
	mime := "image/png"
	size := int64(len(data))
	store := newEditionDefaultFixture(mbid, releaseID, data)
	store.cover.SelectedGeneration = &generation
	store.cover.SelectedBytes = data
	store.cover.SelectedMIME = &mime
	store.cover.SelectedSize = &size
	if err := store.SaveCoverArtArchiveFront(ctx, mbid, "front", data, "image/png"); err != nil {
		t.Fatal(err)
	}
	derivatives := &publicationCoverDerivativeTriggerFixture{}
	artwork := newProviderArtwork(store, newProviderArtworkClientFixture())
	artwork.acquisition = NewReleaseCoverAcquisition(store, NewReleaseCoverResolver(store, artwork))
	artwork.WithPublicationCoverDerivatives(derivatives)

	if err := artwork.PrepareForPublication(ctx, releaseID); err != nil {
		t.Fatal(err)
	}
	if len(derivatives.calls) != 1 || !bytes.Equal(derivatives.calls[0], data) {
		t.Fatalf("legacy selected derivative calls = %d, want current selected original", len(derivatives.calls))
	}
}
