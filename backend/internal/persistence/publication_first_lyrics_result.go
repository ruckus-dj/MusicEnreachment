package persistence

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/google/uuid"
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

// PublicationFirstLyricsResult is a definitive answer for one exact FIRST
// lookup, independent of the delivery that obtained it.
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

func (repository *SetupManagerRepository) ReadPublicationFirstLyricsResult(ctx context.Context, positionID uuid.UUID, key string) (*PublicationFirstLyricsResult, error) {
	return readPublicationFirstLyricsResult(ctx, repository.db, positionID, key)
}

func readPublicationFirstLyricsResult(ctx context.Context, db bun.IDB, positionID uuid.UUID, key string) (*PublicationFirstLyricsResult, error) {
	if positionID == uuid.Nil || !validSHA256(key) {
		return nil, errors.New("read first publication lyrics: invalid exact lookup key")
	}
	var result PublicationFirstLyricsResult
	err := db.NewRaw(`SELECT outcome, lyrics, lyrics_sha256 FROM publication_first_lyrics_result
		WHERE position_id=? AND lookup_key=?`, positionID, key).Scan(ctx, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read first publication lyrics: %w", err)
	}
	return &result, nil
}

// SavePublicationFirstLyricsResult commits the first definitive answer for
// the exact query and wakes the album dispatcher in the same transaction.
// Replacement writers need no prior job's permission or outcome. They cannot
// overwrite a committed fact for the same key.
func (repository *SetupManagerRepository) SavePublicationFirstLyricsResult(ctx context.Context, args AutomaticAlbumFirstLyricsArgs, result PublicationFirstLyricsResult, client RiverInserter) error {
	if args.PositionID == uuid.Nil || !validSHA256(args.LookupKey) || client == nil {
		return errors.New("save first publication lyrics: invalid inputs")
	}
	if _, err := result.Prepared(); err != nil {
		return fmt.Errorf("save first publication lyrics: %w", err)
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Album admission takes the request lock before the position lock.
		var applyID uuid.UUID
		err := tx.NewRaw(`SELECT apply_operation_id FROM publication_automatic_album
			WHERE apply_operation_id=? FOR UPDATE`, args.ApplyOperationID).Scan(ctx, &applyID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("save first publication lyrics: lock album demand: %w", err)
		}
		// Taking the position key lock makes a concurrent deletion either win
		// cleanly or cascade the cached fact after this transaction.
		var positionID uuid.UUID
		err = tx.NewRaw(`SELECT id FROM release_track WHERE id=? FOR KEY SHARE`, args.PositionID).Scan(ctx, &positionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("save first publication lyrics: lock position: %w", err)
		}
		var digest any
		if result.LyricsSHA256 != nil {
			digest = result.LyricsSHA256
		}
		if _, err := tx.NewRaw(`INSERT INTO publication_first_lyrics_result(position_id,lookup_key,outcome,lyrics,lyrics_sha256)
			VALUES (?,?,?,?,?) ON CONFLICT (position_id,lookup_key) DO NOTHING`,
			positionID, args.LookupKey, result.Outcome, result.Lyrics, digest).Exec(ctx); err != nil {
			return fmt.Errorf("save first publication lyrics: store exact result: %w", err)
		}
		return wakeAutomaticAlbumFirstLyricsDispatcher(ctx, tx, args, client)
	})
}
