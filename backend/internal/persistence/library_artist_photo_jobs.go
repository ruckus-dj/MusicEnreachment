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

// LibraryArtistPhotoInsertOpts is shared by immediate admission and backfill.
func LibraryArtistPhotoInsertOpts() *river.InsertOpts {
	return &river.InsertOpts{
		Queue: LibraryArtistPhotoQueue, MaxAttempts: 5,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true, ByPeriod: LibraryArtistPhotoNoPhotoTTL,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStateCompleted,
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

// enqueueReleaseArtistPhotosTx admits jobs for eligible release artists before
// the transaction exposing them commits. Recording-only credits do not add
// artists to the library list.
func enqueueReleaseArtistPhotosTx(ctx context.Context, tx bun.Tx, client RiverInserter, releaseID uuid.UUID) error {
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
		if _, err := client.InsertTx(ctx, tx.Tx, LibraryArtistPhotoArgs{ArtistID: artist.ID, ArtistMBID: mbid}, LibraryArtistPhotoInsertOpts()); err != nil {
			return fmt.Errorf("enqueue library artist photo for %s: %w", artist.ID, err)
		}
	}
	return nil
}
