//go:build integration

package service

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type releaseURLFixture func(context.Context, string) ([]musicbrainz.URLRelation, error)

func (lookup releaseURLFixture) LookupReleaseURLRelations(ctx context.Context, mbid string) ([]musicbrainz.URLRelation, error) {
	return lookup(ctx, mbid)
}

type appleMusicAlbumFixture func(context.Context, string) (applemusic.Image, error)

func (download appleMusicAlbumFixture) DownloadAlbum(ctx context.Context, url string) (applemusic.Image, error) {
	return download(ctx, url)
}

func TestProviderArtworkPrefersConfirmedAppleMusicAlbum(t *testing.T) {
	t.Parallel()
	const appleURL = "https://music.apple.com/gb/album/42"
	for _, test := range []struct {
		name        string
		hasLink     bool
		downloadErr error
	}{
		{name: "apple success", hasLink: true},
		{name: "missing confirmed link"},
		{name: "apple unavailable", hasLink: true, downloadErr: errors.New("unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigrated(t)
			repository := persistence.NewLibraryRepository(db)
			mbid := uuid.NewString()
			seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)
			caaFront := providerArtworkPNG(t, color.RGBA{R: 255, A: 255})
			appleFront := providerArtworkPNG(t, color.RGBA{B: 255, A: 255})
			if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
				ImageID: "1001", MIME: "image/png", ETag: `"caa"`, TotalSizeBytes: int64(len(caaFront)), Data: caaFront[:24],
			}); err != nil {
				t.Fatal(err)
			}
			checkpoint, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "1001", "image/png")
			if err != nil || !found {
				t.Fatalf("seeded CAA checkpoint found=%v, error=%v", found, err)
			}
			transport := newProviderArtworkIntegrationTransport(t, mbid, `{"images":[{"id":1001,"front":true}]}`)
			transport.frontImageID = "1001"
			transport.addArchive("1001", caaFront, false)
			lookup := releaseURLFixture(func(_ context.Context, requested string) ([]musicbrainz.URLRelation, error) {
				if requested != mbid {
					t.Fatalf("looked up unrelated edition %s", requested)
				}
				relations := []musicbrainz.URLRelation{
					{URL: "https://music.apple.com/gb/artist/77"},
					{URL: "https://music.apple.com/gb/album/99", Ended: true},
				}
				if test.hasLink {
					relations = append(relations, musicbrainz.URLRelation{URL: appleURL})
				}
				return relations, nil
			})
			appleCalls := 0
			download := appleMusicAlbumFixture(func(_ context.Context, url string) (applemusic.Image, error) {
				appleCalls++
				if url != appleURL {
					t.Fatalf("downloaded an unconfirmed album: %s", url)
				}
				return applemusic.Image{Data: appleFront, MIME: "image/png", SourceURL: url}, test.downloadErr
			})
			provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil).WithAppleMusic(lookup, download)
			if err := provider.EnsureFront(ctx, mbid); err != nil {
				t.Fatal(err)
			}
			if (appleCalls == 1) != test.hasLink {
				t.Fatalf("Apple download called %d times", appleCalls)
			}
			want := caaFront
			preferredApple := test.hasLink && test.downloadErr == nil
			if preferredApple {
				want = appleFront
			}
			if called := transport.countURL(transport.frontURL()) > 0; called == preferredApple {
				t.Fatalf("CAA front called=%v; preferred Apple=%v", called, preferredApple)
			}
			afterFront, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "1001", "image/png")
			if err != nil || found != preferredApple || found && afterFront.Generation != checkpoint.Generation {
				t.Fatalf("CAA checkpoint after front found=%v, error=%v; preferred Apple=%v", found, err, preferredApple)
			}
			// Gallery entries still come from CAA and cannot replace the Apple front.
			if err := provider.EnsureGallery(ctx, mbid); err != nil {
				t.Fatal(err)
			}
			if preferredApple {
				if err := repository.LinkCoverArtArchiveFront(ctx, mbid, "1001", "image/png"); err != nil {
					t.Fatal(err)
				}
				if err := repository.MarkCoverArtArchiveFrontAbsent(ctx, mbid); err != nil {
					t.Fatal(err)
				}
			}
			front, err := repository.ReadCoverArtArchiveFront(ctx, mbid)
			if err != nil || !front.Found || !bytes.Equal(front.Data, want) {
				t.Fatalf("front found=%v, unexpected bytes or error: %v", front.Found, err)
			}
			gallery, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "1001")
			if err != nil || !bytes.Equal(gallery.Data, caaFront) {
				t.Fatalf("CAA gallery did not retain the CAA original: %v", err)
			}
		})
	}
}

func TestProviderArtworkRequiresResolvedAppleCheckBeforeCachingAbsence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	mbid := uuid.NewString()
	transport := newProviderArtworkIntegrationTransport(t, mbid, `{"images":[]}`)
	lookup := releaseURLFixture(func(context.Context, string) ([]musicbrainz.URLRelation, error) {
		return []musicbrainz.URLRelation{{URL: "https://music.apple.com/gb/album/42"}}, nil
	})
	outage := errors.New("temporary Apple Music outage")
	result := outage
	download := appleMusicAlbumFixture(func(context.Context, string) (applemusic.Image, error) {
		return applemusic.Image{}, result
	})
	provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil).WithAppleMusic(lookup, download)
	if _, err := db.ExecContext(ctx, `INSERT INTO cover_art_archive_release(release_mbid,front_status,front_checked_at)
		VALUES (?,'absent',now())`, mbid); err != nil {
		t.Fatal(err)
	}
	if err := provider.EnsureFront(ctx, mbid); !errors.Is(err, outage) {
		t.Fatalf("cached legacy negative or provider outage accepted as absence: %v", err)
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.FrontAbsenceVerified || state.FrontError == nil {
		t.Fatalf("unresolved provider check was certified: %+v, %v", state, err)
	}
	result = applemusic.ErrArtworkNotFound
	if err := provider.EnsureFront(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	state, err = repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.FrontStatus != persistence.CoverArtArchiveFrontAbsent || !state.FrontAbsenceVerified || state.FrontError != nil {
		t.Fatalf("definitive absence not saved: %+v, %v", state, err)
	}
}
