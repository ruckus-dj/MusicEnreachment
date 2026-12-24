//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReadLibraryReleaseIDsForMusicBrainzReleaseWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	ctx := context.Background()
	providerID := uuid.New()
	targetMBID, otherMBID := uuid.NewString(), uuid.NewString()
	hiddenMBID, noSourceMBID := uuid.NewString(), uuid.NewString()
	visibleReleaseID, otherEditionReleaseID := uuid.New(), uuid.New()
	hiddenArtistReleaseID, noSourceReleaseID := uuid.New(), uuid.New()
	visibleArtistID, hiddenArtistID := uuid.New(), uuid.New()

	if _, err := db.NewRaw(`INSERT INTO provider(id,code) VALUES (?, 'musicbrainz')`, providerID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO local_artist(id,name,catalog_visible) VALUES (?, 'Visible', true), (?, 'Hidden', false)`,
		visibleArtistID, hiddenArtistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	providerReleaseIDs := map[string]uuid.UUID{}
	for _, mbid := range []string{targetMBID, otherMBID, hiddenMBID, noSourceMBID} {
		providerReleaseID := uuid.New()
		providerReleaseIDs[mbid] = providerReleaseID
		if _, err := db.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Release')`,
			providerReleaseID, providerID, mbid).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	insertRelease := func(releaseID, artistID uuid.UUID, providerReleaseID uuid.UUID, withSource bool) {
		t.Helper()
		err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?, 'Release')`, releaseID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?)`, releaseID, artistID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(testpostgres.ManualBindingSQL("release", 1),
				providerID, providerReleaseID, releaseID).Exec(ctx); err != nil {
				return err
			}
			if !withSource {
				return nil
			}
			trackID, variantID := uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
			if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?, 'Track')`, trackID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,medium,position,displayed_number) VALUES (?,?,?,0,0,'A1') RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`,
				uuid.New(), releaseID, trackID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256')`, variantID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method) VALUES (?,?,?,false,true,'manual')`,
				uuid.New(), trackID, variantID).Exec(ctx); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	insertRelease(visibleReleaseID, visibleArtistID, providerReleaseIDs[targetMBID], true)
	insertRelease(hiddenArtistReleaseID, hiddenArtistID, providerReleaseIDs[hiddenMBID], true)
	insertRelease(noSourceReleaseID, visibleArtistID, providerReleaseIDs[noSourceMBID], false)
	insertRelease(otherEditionReleaseID, visibleArtistID, providerReleaseIDs[otherMBID], true)

	got, err := repository.ReadLibraryReleaseIDsForMusicBrainzRelease(ctx, targetMBID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != visibleReleaseID {
		t.Fatalf("edition local releases = %v, want only the visible source-linked release", got)
	}
	for _, mbid := range []string{hiddenMBID, noSourceMBID} {
		got, err = repository.ReadLibraryReleaseIDsForMusicBrainzRelease(ctx, mbid)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("ineligible edition %s local releases = %v, want none", mbid, got)
		}
	}
	got, err = repository.ReadLibraryReleaseIDsForMusicBrainzRelease(ctx, otherMBID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != otherEditionReleaseID {
		t.Fatalf("other edition local releases = %v, want exact binding only", got)
	}
	if _, err := repository.ReadLibraryReleaseIDsForMusicBrainzRelease(ctx, "not-an-mbid"); err == nil {
		t.Fatal("invalid edition MBID was accepted")
	}
}
