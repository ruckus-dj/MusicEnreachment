package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const releaseMusicBrainzEditionQuery = `SELECT lower(provider_release.provider_key) ` + releaseMusicBrainzEditionBindingQuery

const releaseMusicBrainzEditionBindingQuery = `FROM provider_local_release
	JOIN provider ON provider.id=provider_local_release.provider_id AND provider.code='musicbrainz'
	JOIN provider_release ON provider_release.id=provider_local_release.provider_release_id
		AND provider_release.provider_id=provider_local_release.provider_id
	WHERE provider_local_release.local_release_id=`

// ReadReleaseMusicBrainzReleaseID returns the exact MusicBrainz release MBID
// linked to a visible library release. A visible release without a MusicBrainz
// link returns an empty identity and linked=false. It never falls back to a
// release group or another provider.
func (repository *LibraryRepository) ReadReleaseMusicBrainzReleaseID(ctx context.Context, releaseID uuid.UUID) (string, bool, error) {
	if releaseID == uuid.Nil {
		return "", false, errors.New("release identity is required")
	}
	return readReleaseMusicBrainzReleaseID(ctx, repository.db, releaseID, false)
}

// ReadLibraryReleaseIDsForMusicBrainzRelease returns the visible local releases
// exactly bound to one MusicBrainz release that still have a live source
// position. It never falls back to the release group, another provider, or a
// title match. The result is deterministic for edition-worker fan-out.
func (repository *LibraryRepository) ReadLibraryReleaseIDsForMusicBrainzRelease(ctx context.Context, releaseMBID string) ([]uuid.UUID, error) {
	mbid, err := canonicalCoverArtArchiveMBID(releaseMBID)
	if err != nil {
		return nil, fmt.Errorf("read library release edition IDs: %w", err)
	}
	ids := make([]uuid.UUID, 0)
	err = repository.db.NewRaw(`SELECT DISTINCT binding.local_release_id
		FROM provider_release release
		JOIN provider ON provider.id=release.provider_id AND provider.code='musicbrainz'
		JOIN provider_local_release binding
			ON binding.provider_id=release.provider_id AND binding.provider_release_id=release.id
		JOIN local_release local ON local.id=binding.local_release_id
		WHERE lower(release.provider_key)=?
			AND EXISTS (
				SELECT 1 FROM release_track position
				JOIN track_source association ON association.track_id=position.track_id
				WHERE position.release_id=local.id
			)
			AND EXISTS (
				SELECT 1 FROM release_artist credit
				JOIN local_artist artist ON artist.id=credit.artist_id AND artist.catalog_visible IS TRUE
				WHERE credit.release_id=local.id
			)
		ORDER BY binding.local_release_id`, mbid).Scan(ctx, &ids)
	if err != nil {
		return nil, fmt.Errorf("read library release edition IDs: %w", err)
	}
	return ids, nil
}

func readReleaseMusicBrainzReleaseID(ctx context.Context, database bun.IDB, releaseID uuid.UUID, lock bool) (string, bool, error) {
	var exists bool
	if err := database.NewRaw(`SELECT EXISTS (SELECT 1 FROM local_release WHERE id=?)`, releaseID).Scan(ctx, &exists); err != nil {
		return "", false, fmt.Errorf("read library release identity: %w", err)
	}
	if !exists {
		return "", false, fmt.Errorf("read library release identity: %w", ErrLibraryReleaseNotFound)
	}
	var mbid sql.NullString
	query := releaseMusicBrainzEditionQuery + `?`
	if lock {
		// The pending write uses the same transaction; locking the binding row
		// makes a concurrent relink wait for the CAS decision.
		query += ` FOR UPDATE OF provider_local_release`
	}
	err := database.NewRaw(query, releaseID).Scan(ctx, &mbid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read library release identity: %w", err)
	}
	if !mbid.Valid || mbid.String == "" {
		return "", false, nil
	}
	return mbid.String, true, nil
}
