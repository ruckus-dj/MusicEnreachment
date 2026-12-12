package persistence

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

type AutomaticAlbumFirstLyricsArgs struct {
	ApplyOperationID uuid.UUID `json:"apply_operation_id"`
	Delivery         uuid.UUID `json:"delivery"`
	PositionID       uuid.UUID `json:"position_id"`
	LookupKey        string    `json:"lookup_key"`
}

func (AutomaticAlbumFirstLyricsArgs) Kind() string { return "automatic_album_first_lyrics_v1" }

func (AutomaticAlbumFirstLyricsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: publication.AssetsQueue}
}

// PublicationFirstLyricsResult is the provider's definitive answer for a
// publication position. It is not a cache of earlier queries.
type PublicationFirstLyricsResult struct {
	Outcome      lrclib.LookupOutcome `bun:"outcome"`
	Lyrics       *string              `bun:"lyrics"`
	LyricsSHA256 []byte               `bun:"lyrics_sha256"`
}

func (result PublicationFirstLyricsResult) Prepared() (PublicationPreparedLyrics, error) {
	switch result.Outcome {
	case lrclib.LookupFound:
		if result.Lyrics == nil {
			return PublicationPreparedLyrics{}, errors.New("found first lyrics result has no synced text")
		}
		prepared := PublicationPreparedLyrics{
			Source: "lrclib", Lyrics: *result.Lyrics, SHA256: hex.EncodeToString(result.LyricsSHA256),
		}
		if err := prepared.Validate(); err != nil {
			return PublicationPreparedLyrics{}, err
		}
		return prepared, nil
	case lrclib.LookupNotFound, lrclib.LookupNoSyncedLyrics, lrclib.LookupInstrumental:
		if result.Lyrics != nil || len(result.LyricsSHA256) != 0 {
			return PublicationPreparedLyrics{}, errors.New("absent first lyrics result contains synced text evidence")
		}
		return PublicationPreparedLyrics{Source: "none"}, nil
	default:
		return PublicationPreparedLyrics{}, errors.New("first lyrics lookup has no definitive outcome")
	}
}

func (repository *SetupManagerRepository) ReadPublicationFirstLyricsResult(ctx context.Context, positionID uuid.UUID) (*PublicationFirstLyricsResult, error) {
	return readPublicationFirstLyricsResult(ctx, repository.db, positionID)
}

func readPublicationFirstLyricsResult(ctx context.Context, db bun.IDB, positionID uuid.UUID) (*PublicationFirstLyricsResult, error) {
	if positionID == uuid.Nil {
		return nil, errors.New("read first publication lyrics: missing position")
	}
	var result PublicationFirstLyricsResult
	err := db.NewRaw(`SELECT outcome, lyrics, lyrics_sha256 FROM publication_first_lyrics_result
		WHERE position_id=?`, positionID).Scan(ctx, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read first publication lyrics: %w", err)
	}
	return &result, nil
}

// PublicationFirstLyricsWriteWitness is sampled after the provider request.
// The write checks the position and linked source facts, not a stored query key.
type PublicationFirstLyricsWriteWitness struct {
	ReleaseID        uuid.UUID
	OutputEpoch      uuid.UUID
	MetadataRevision int64
	AssociationID    uuid.UUID
	MediaVariantID   uuid.UUID
	DecisionMethod   string
	SourceMetadata   PublicationAnalysedMetadata
}

// SavePublicationFirstLyricsResult checks that the position still needs
// provider lyrics. The winning insert and its downstream signals are atomic.
func (repository *SetupManagerRepository) SavePublicationFirstLyricsResult(
	ctx context.Context,
	args AutomaticAlbumFirstLyricsArgs,
	witness PublicationFirstLyricsWriteWitness,
	result PublicationFirstLyricsResult,
	client RiverInserter,
) error {
	if args.ApplyOperationID == uuid.Nil || args.PositionID == uuid.Nil || client == nil ||
		witness.ReleaseID == uuid.Nil || witness.OutputEpoch == uuid.Nil || witness.AssociationID == uuid.Nil ||
		witness.MediaVariantID == uuid.Nil || witness.SourceMetadata.MetadataResultID == uuid.Nil {
		return errors.New("save first publication lyrics: invalid inputs")
	}
	if _, err := result.Prepared(); err != nil {
		return fmt.Errorf("save first publication lyrics: %w", err)
	}
	tags, err := json.Marshal(witness.SourceMetadata.Tags)
	if err != nil {
		return fmt.Errorf("save first publication lyrics: encode source tags: %w", err)
	}
	var digest any
	if result.LyricsSHA256 != nil {
		digest = result.LyricsSHA256
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Serialize only the position's manual metadata row with the check
		// and insert. No album, source or planning guard is acquired.
		insert, err := tx.NewRaw(`INSERT INTO publication_first_lyrics_result(position_id,outcome,lyrics,lyrics_sha256)
			SELECT position.id,?,?,?
			FROM release_track position
			JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=?
			JOIN track_source source ON source.id=? AND source.track_id=position.track_id
			JOIN media_metadata_result metadata ON metadata.id=source.source_metadata_result_id
			WHERE position.id=? AND position.release_id=? AND position.metadata_revision=?
				AND source.compatible AND source.media_variant_id=? AND source.decision_method=?
				AND metadata.id=? AND metadata.winning_result_id=? AND metadata.observed_tags=?::jsonb
				AND NOT EXISTS (SELECT 1 FROM track_source other
					WHERE other.track_id=position.track_id AND other.selected AND other.id<>source.id)
				AND (position.metadata #>> '{local_metadata,desired,synced_lyrics,authority}') IS DISTINCT FROM 'manual'
				AND (position.metadata #>> '{local_metadata,desired,synced_lyrics,provenance,kind}') IS DISTINCT FROM 'manual'
				AND (position.metadata #>> '{local_metadata,desired,synced_lyrics,state}') IS DISTINCT FROM 'explicit_empty'
				AND NOT EXISTS (SELECT 1 FROM track_publication WHERE position_id=position.id)
				AND NOT EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=position.id)
				AND EXISTS (
					SELECT 1 FROM publication_automatic_album album, jsonb_array_elements(album.scope) AS scope(slot)
					WHERE album.apply_operation_id=? AND album.release_id=position.release_id AND album.output_epoch=ns.output_epoch
						AND slot->>'position_id'=position.id::text
						AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_legacy_position p
							WHERE p.apply_operation_id=album.apply_operation_id AND p.album_delivery=album.album_delivery
								AND p.position_id=position.id)
						AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
							WHERE p.apply_operation_id=album.apply_operation_id AND p.position_id=position.id
								AND (p.done OR p.album_delivery=album.album_delivery))
				)
			FOR NO KEY UPDATE OF position
			ON CONFLICT (position_id) DO NOTHING`,
			result.Outcome, result.Lyrics, digest, witness.OutputEpoch, witness.AssociationID,
			args.PositionID, witness.ReleaseID, witness.MetadataRevision, witness.MediaVariantID, witness.DecisionMethod,
			witness.SourceMetadata.MetadataResultID, witness.SourceMetadata.WinningResultID, string(tags), args.ApplyOperationID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("save first publication lyrics: store position result: %w", err)
		}
		inserted, err := insert.RowsAffected()
		if err != nil {
			return fmt.Errorf("save first publication lyrics: count inserted result: %w", err)
		}
		if inserted == 0 {
			// A second album may have registered demand after the writer's
			// signal. Check for a committed result, and ensure this demand
			// has a signal of its own if it is still pending.
			var ready bool
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM publication_first_lyrics_result WHERE position_id=?
			)`, args.PositionID).Scan(ctx, &ready); err != nil || !ready {
				return err
			}
			return wakeFirstLyricsConsumers(ctx, tx, args.ApplyOperationID, args.PositionID, witness.OutputEpoch, client)
		}
		// The committed fact belongs to the position, not this request. Wake
		// parallel demands as well, so a conflicting insert can be a no-op.
		return wakeFirstLyricsConsumers(ctx, tx, uuid.Nil, args.PositionID, witness.OutputEpoch, client)
	})
	var dbErr *pgconn.PgError
	if errors.As(err, &dbErr) && dbErr.Code == "23503" && dbErr.ConstraintName == "publication_first_lyrics_result_position_id_fkey" {
		return nil
	}
	return err
}
