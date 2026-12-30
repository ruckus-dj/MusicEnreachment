package persistence

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
)

const (
	LibraryArtistPhotoQueue      = "library-artist-photo"
	LibraryArtistPhotoNoPhotoTTL = 6 * time.Hour
)

// LibraryArtistPhotoArgs binds the asynchronous lookup to one exact library artist.
type LibraryArtistPhotoArgs struct {
	ArtistID   uuid.UUID `json:"artist_id" river:"unique"`
	ArtistMBID string    `json:"artist_mbid" river:"unique"`
}

func (LibraryArtistPhotoArgs) Kind() string { return "library_artist_photo_v1" }

// LibraryArtistPhotoInsertOpts only coalesces unfinished deliveries. The photo
// cache certifies a result, not a completed job that may have skipped a stale
// binding or configuration.
func LibraryArtistPhotoInsertOpts() *river.InsertOpts {
	return &river.InsertOpts{
		Queue: LibraryArtistPhotoQueue, MaxAttempts: 5,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			},
		},
	}
}

// CanonicalMusicBrainzArtistMBID rejects ambiguous, invalid, and zero identities.
func CanonicalMusicBrainzArtistMBID(keys []string) string {
	var mbid string
	for _, key := range keys {
		id, err := uuid.Parse(key)
		if err != nil || id == uuid.Nil || !strings.EqualFold(key, id.String()) {
			continue
		}
		if mbid != "" && mbid != id.String() {
			return ""
		}
		mbid = id.String()
	}
	return mbid
}

// enqueueLibraryReleaseArtworkTx admits the exact edition and visible release
// artists in the transaction exposing them. It does not walk a discography.
func enqueueLibraryReleaseArtworkTx(ctx context.Context, tx bun.Tx, client RiverInserter, releaseID uuid.UUID) error {
	if client == nil {
		return nil
	}
	var artists []struct {
		ID   uuid.UUID `bun:"artist_id"`
		MBID string    `bun:"provider_key"`
	}
	if err := tx.NewRaw(`SELECT DISTINCT credit.artist_id, provider_artist.provider_key
		FROM release_artist credit
		JOIN local_artist artist ON artist.id=credit.artist_id AND artist.catalog_visible
		JOIN provider_local_artist binding ON binding.local_artist_id=artist.id
		JOIN provider ON provider.id=binding.provider_id AND provider.code='musicbrainz'
		JOIN provider_artist ON provider_artist.provider_id=binding.provider_id AND provider_artist.id=binding.provider_artist_id
		WHERE credit.release_id=?
		AND NOT EXISTS (
			SELECT 1 FROM library_artist_photo photo
			JOIN app_setting current ON current.setting_name='musicbrainz_config_identity' AND current.setting_value=photo.config_identity
			WHERE photo.artist_mbid::text=lower(provider_artist.provider_key)
		)
		ORDER BY credit.artist_id, provider_artist.provider_key`, releaseID).Scan(ctx, &artists); err != nil {
		return fmt.Errorf("read library artist photo targets: %w", err)
	}
	for _, artist := range artists {
		mbid := CanonicalMusicBrainzArtistMBID([]string{artist.MBID})
		if mbid == "" {
			continue
		}
		if err := insertLibraryArtistPhotoJobTx(ctx, tx, client, LibraryArtistPhotoArgs{ArtistID: artist.ID, ArtistMBID: mbid}); err != nil {
			return fmt.Errorf("enqueue library artist photo for %s: %w", artist.ID, err)
		}
	}
	edition, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, releaseID)
	if err != nil || !linked {
		return err
	}
	mbid, err := canonicalCoverArtArchiveMBID(edition)
	if err != nil {
		return err
	}
	var ready bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM cover_art_archive_release
		WHERE release_mbid=? AND gallery_status='complete' AND (front_status='present' OR (
			front_status='absent' AND front_error IS NULL AND front_absence_providers @> `+enabledCoverProvidersSQL+`
			AND front_checked_at > now() - (? * interval '1 second')))
	)`, mbid, int64(CoverArtArchiveFrontAbsentTTL/time.Second)).Scan(ctx, &ready); err != nil {
		return fmt.Errorf("read edition artwork readiness: %w", err)
	}
	if !ready {
		_, err = insertReleaseArtworkJobTx(ctx, tx, client, LibraryEditionArtworkArgs{ReleaseMBID: mbid}, ReleaseArtworkInsertOpts(4))
	}
	return err
}

func insertLibraryArtistPhotoJobTx(ctx context.Context, tx bun.Tx, client RiverInserter, args LibraryArtistPhotoArgs) error {
	opts := LibraryArtistPhotoInsertOpts()
	if joined, err := joinMediaDemand(ctx, tx, args, opts.Priority); err != nil || joined {
		return err
	}
	result, err := client.InsertTx(ctx, tx.Tx, args, opts)
	if err != nil {
		return err
	}
	return rememberLibraryArtworkDelivery(ctx, tx, args, opts.Priority, result)
}

// An explicit rematch or accepted provider alias changes the effective
// identity without necessarily creating a new release. Admit its exact photo
// in that binding transaction too.
func enqueueRematchedArtistPhotoTx(ctx context.Context, tx bun.Tx, client RiverInserter, artistID uuid.UUID, mbid string) error {
	if client == nil || artistID == uuid.Nil || CanonicalMusicBrainzArtistMBID([]string{mbid}) != mbid || mbid == "" {
		return nil
	}
	var eligible bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM local_artist WHERE id=? AND catalog_visible)
		AND NOT EXISTS (SELECT 1 FROM library_artist_photo photo
			JOIN app_setting current ON current.setting_name='musicbrainz_config_identity' AND current.setting_value=photo.config_identity
			WHERE photo.artist_mbid=?::uuid)`, artistID, mbid).Scan(ctx, &eligible); err != nil {
		return fmt.Errorf("read rematched library artist photo eligibility: %w", err)
	}
	if !eligible {
		return nil
	}
	return insertLibraryArtistPhotoJobTx(ctx, tx, client, LibraryArtistPhotoArgs{ArtistID: artistID, ArtistMBID: mbid})
}
