package service

import (
	"context"
	"errors"
	"image/color"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type releaseURLFixture func(context.Context, string) ([]musicbrainz.URLRelation, error)

func (lookup releaseURLFixture) LookupReleaseURLRelations(ctx context.Context, mbid string) ([]musicbrainz.URLRelation, error) {
	return lookup(ctx, mbid)
}

type appleMusicAlbumFixture func(context.Context, string) (applemusic.Image, error)

func (appleMusicAlbumFixture) FindCovers(_ context.Context, url string) ([]domain.Cover, error) {
	return []domain.Cover{{ReleaseID: url, Front: true}}, nil
}

func (download appleMusicAlbumFixture) DownloadCover(ctx context.Context, cover domain.Cover) (applemusic.Image, error) {
	return download(ctx, cover.ReleaseID)
}

type imagePolicyFixture struct {
	*artistPhotoSettingsFixture
	policy domain.MediaPolicy
}

func (f *imagePolicyFixture) GetMediaPolicy(context.Context) (domain.MediaPolicy, error) {
	return f.policy, nil
}

type imageStoreFixture struct {
	*artworkPublicationStoreFixture
	decision persistence.AutomaticSourceCoverDecision
}

func (f *imageStoreFixture) SelectAutomaticFirstSourceCover(_ context.Context, _, _ uuid.UUID, _ int64, decision persistence.AutomaticSourceCoverDecision, _ []byte, _ string) error {
	f.decision = decision
	f.cover.FallbackEdition = decision.EditionMBID.String()
	return nil
}

func (f *imageStoreFixture) SaveAppleMusicReleaseFront(ctx context.Context, mbid, url string, data []byte, mime string) error {
	return f.SaveCoverArtArchiveFront(ctx, mbid, url, data, mime)
}

func TestDisabledCoversAllowPublicationWithoutCertifyingAbsence(t *testing.T) {
	ctx := t.Context()
	release, edition := uuid.New(), uuid.New()
	store := &imageStoreFixture{artworkPublicationStoreFixture: &artworkPublicationStoreFixture{
		providerArtworkStoreFixture: newProviderArtworkStoreFixture(),
		mbid:                        edition.String(),
		cover:                       persistence.ReleaseCover{ReleaseID: release, Mode: "automatic", Revision: 1},
	}}
	store.eligible[store.mbid] = true
	client := newProviderArtworkClientFixture()
	policy := &imagePolicyFixture{policy: domain.MediaPolicy{Covers: []string{}, ArtistImages: []string{"apple_music"}}}
	service := newProviderArtwork(store, client)
	service.policy = policy
	service.acquisition = NewReleaseCoverAcquisition(store, NewReleaseCoverResolver(store, service))
	if err := service.AcquireAutomaticFirstCover(ctx, release, edition); err != nil {
		t.Fatal(err)
	}
	if !store.decision.ProvidersDisabled || store.decision.Version != persistence.AutomaticSourceCoverProviderFallback {
		t.Fatalf("missing release fallback: %+v", store.decision)
	}
	if err := service.PrepareForPublication(ctx, release); err != nil {
		t.Fatal(err)
	}
	if err := service.EnsureGallery(ctx, store.mbid); err != nil {
		t.Fatal(err)
	}
	if len(store.markAbsent()) != 0 || client.frontCallCount()+client.listCallCount() != 0 {
		t.Fatal("disabled providers were queried or certified absent")
	}
	policy.policy.Covers = []string{"caa"}
	client.setFront(store.mbid, providerArtworkDownload{data: providerArtworkPNG(t, color.White), mime: "image/png"})
	if err := service.EnsureFront(ctx, store.mbid); err != nil || client.frontCallCount() != 1 {
		t.Fatalf("front after re-enable: %v", err)
	}
	if err := service.PrepareForPublication(ctx, release); err != nil || store.cover.SelectedGeneration != nil {
		t.Fatalf("late front blocked or changed the next position: %+v, %v", store.cover, err)
	}
}

func TestCoverOrderKeepsBackgroundGalleryIndependent(t *testing.T) {
	ctx := t.Context()
	png := providerArtworkPNG(t, color.White)
	for _, first := range []string{"apple_music", "caa"} {
		t.Run(first, func(t *testing.T) {
			store := &imageStoreFixture{artworkPublicationStoreFixture: &artworkPublicationStoreFixture{
				providerArtworkStoreFixture: newProviderArtworkStoreFixture(), mbid: uuid.NewString(),
			}}
			store.eligible[store.mbid] = true
			client := newProviderArtworkClientFixture()
			client.list = []coverart.Image{{ID: "7", Back: true}}
			download := providerArtworkDownload{data: png, mime: "image/png"}
			client.setFront(store.mbid, download)
			client.setImage("7", download)
			order := []string{"apple_music", "caa"}
			if first == "caa" {
				slices.Reverse(order)
			}
			var appleCalls int
			service := newProviderArtwork(store, client).WithAppleMusic(
				releaseURLFixture(func(context.Context, string) ([]musicbrainz.URLRelation, error) {
					appleCalls++
					return []musicbrainz.URLRelation{{URL: "https://music.apple.com/us/album/42"}}, nil
				}),
				appleMusicAlbumFixture(func(context.Context, string) (applemusic.Image, error) {
					return applemusic.Image{Data: png, MIME: "image/png"}, nil
				}),
			)
			service.policy = &imagePolicyFixture{policy: domain.MediaPolicy{Covers: order, ArtistImages: []string{"apple_music"}}}
			if err := service.EnsureFront(ctx, store.mbid); err != nil {
				t.Fatal(err)
			}
			if (appleCalls == 1) != (first == "apple_music") || appleCalls+client.frontCallCount() != 1 || client.imageCallCount() != 0 {
				t.Fatal("front acquisition ignored priority or fetched gallery originals")
			}
			if err := service.EnsureGallery(ctx, store.mbid); err != nil || client.imageCallCount() != 1 {
				t.Fatalf("background gallery: %v", err)
			}
		})
	}
}

func TestArtistOrderScopesNegativeCacheAndFallsBackOnFailure(t *testing.T) {
	ctx := t.Context()
	artist := uuid.New()
	policy := &imagePolicyFixture{
		artistPhotoSettingsFixture: &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "test"}},
		policy:                     domain.MediaPolicy{Covers: []string{"apple_music"}, ArtistImages: []string{}},
	}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoResolverFixture{
		photos: []*LibraryArtistPhoto{nil, nil, photoFixture()},
		errs:   []error{nil, errors.New("temporary"), nil},
	}
	photos := NewLibraryArtistPhotos(&artistPhotoRepositoryFixture{binding: artistPhotoBinding(uuid.NewString())}, policy, factory, resolver)
	if _, err := photos.Resolve(ctx, artist); err != nil || factory.calls.Load() != 0 {
		t.Fatalf("disabled lookup: %v", err)
	}
	policy.policy.ArtistImages = []string{"apple_music"}
	if result, err := photos.Resolve(ctx, artist); err != nil || result.Photo != nil {
		t.Fatalf("single provider: %+v, %v", result, err)
	}
	policy.policy.ArtistImages = []string{"wikimedia", "apple_music"}
	result, err := photos.Resolve(ctx, artist)
	if err != nil || result.Photo == nil || !slices.Equal(resolver.codes, []string{"apple_music", "wikimedia", "apple_music"}) {
		t.Fatalf("photo = %+v, providers = %v, error = %v", result, resolver.codes, err)
	}
}

func TestFrontAbsenceCoversOnlyCheckedProviders(t *testing.T) {
	ctx := t.Context()
	store := &imageStoreFixture{artworkPublicationStoreFixture: &artworkPublicationStoreFixture{
		providerArtworkStoreFixture: newProviderArtworkStoreFixture(), mbid: uuid.NewString(),
	}}
	client := newProviderArtworkClientFixture()
	policy := &imagePolicyFixture{policy: domain.MediaPolicy{Covers: []string{"caa"}}}
	var lookups int
	service := newProviderArtwork(store, client).WithAppleMusic(
		releaseURLFixture(func(context.Context, string) ([]musicbrainz.URLRelation, error) {
			lookups++
			return nil, nil
		}),
		appleMusicAlbumFixture(func(context.Context, string) (applemusic.Image, error) {
			t.Fatal("download without an exact link")
			return applemusic.Image{}, nil
		}),
	)
	service.policy = policy
	if err := service.EnsureFront(ctx, store.mbid); err != nil || lookups != 0 {
		t.Fatalf("CAA only: %v, Apple lookups %d", err, lookups)
	}
	policy.policy.Covers = []string{"apple_music", "caa"}
	if err := service.EnsureFront(ctx, store.mbid); err != nil || lookups != 1 {
		t.Fatalf("newly enabled Apple Music was skipped: %v, lookups %d", err, lookups)
	}
	slices.Reverse(policy.policy.Covers)
	if err := service.EnsureFront(ctx, store.mbid); err != nil || lookups != 1 || client.frontCallCount() != 2 {
		t.Fatalf("reordering invalidated complete evidence: %v", err)
	}
}
