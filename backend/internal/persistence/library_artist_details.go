package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type LibraryArtistDetails struct {
	ID               uuid.UUID
	Name             string
	Disambiguation   *string
	Revision         int64
	MusicBrainzIssue *MusicBrainzLookupIssue
}

func (repository *LibraryRepository) ReadLibraryArtistDetails(ctx context.Context, artistID uuid.UUID) (LibraryArtistDetails, error) {
	var result LibraryArtistDetails
	var disambiguation sql.NullString
	var hasDisambiguation bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		err := tx.NewRaw(`SELECT id,name,metadata->'disambiguation' IS NOT NULL,metadata->>'disambiguation',metadata_revision
		FROM local_artist WHERE id=?`, artistID).Scan(ctx, &result.ID, &result.Name, &hasDisambiguation, &disambiguation, &result.Revision)
		if err != nil {
			return err
		}
		mbids, err := loadMusicBrainzArtistMBIDs(ctx, tx, []uuid.UUID{artistID})
		if err != nil {
			return err
		}
		if mbid := mbids[artistID]; mbid != nil && *mbid != uuid.Nil {
			result.MusicBrainzIssue, err = readLibraryMusicBrainzIssue(ctx, tx, "artist", mbid.String())
		}
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return LibraryArtistDetails{}, ErrLibraryMetadataNotFound
	}
	if err != nil {
		return LibraryArtistDetails{}, fmt.Errorf("read library artist details: %w", err)
	}
	if hasDisambiguation {
		value := disambiguation.String
		result.Disambiguation = &value
	}
	return result, nil
}
