package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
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

// PublicationLyricsKey includes the mode because it controls whether
// the provider tries the fallback artist after the first response.
func PublicationLyricsKey(lookup lrclib.Metadata, mode string) string {
	if mode == "" {
		mode = domain.DefaultLyricsMode
	}
	digest := sha256.Sum256([]byte(lookup.ExactLookupKey() + ":" + mode))
	return hex.EncodeToString(digest[:])
}

// PublicationFirstLyricsResult is the provider's definitive answer for a
// publication position. It is not a cache of earlier queries.
type PublicationFirstLyricsResult struct {
	LookupKey    string               `bun:"lookup_key"`
	Version      int64                `bun:"result_version"`
	PlainLyrics  *string              `bun:"plain_lyrics"`
	PlainSHA256  []byte               `bun:"plain_sha256"`
	Outcome      lrclib.LookupOutcome `bun:"outcome"`
	Lyrics       *string              `bun:"lyrics"`
	LyricsSHA256 []byte               `bun:"lyrics_sha256"`
}

// Prepared selects from the matching answer at publication time. A
// preference change never turns a plain-only match into a synced lyric.
func (result PublicationFirstLyricsResult) Prepared(mode string) (PublicationPreparedLyrics, error) {
	empty := PublicationPreparedLyrics{Source: "none", LookupKey: result.LookupKey}
	if err := empty.Validate(); err != nil {
		return empty, err
	}
	var synced, plain PublicationPreparedLyrics
	switch result.Outcome {
	case lrclib.LookupFound:
		if result.Lyrics == nil {
			return empty, errors.New("found first lyrics result has no synced text")
		}
		synced = PublicationPreparedLyrics{
			Source: "lrclib", Mode: "synced", Lyrics: *result.Lyrics, SHA256: hex.EncodeToString(result.LyricsSHA256),
		}
		if err := synced.Validate(); err != nil {
			return empty, err
		}
	case lrclib.LookupNotFound, lrclib.LookupNoSyncedLyrics, lrclib.LookupInstrumental:
		if result.Lyrics != nil || len(result.LyricsSHA256) != 0 {
			return empty, errors.New("absent first lyrics result contains synced text evidence")
		}
		if result.Outcome == lrclib.LookupInstrumental {
			empty.WarningCode = "lyrics_instrumental"
		}
	default:
		return empty, errors.New("first lyrics lookup has no definitive outcome")
	}
	if result.PlainLyrics != nil || len(result.PlainSHA256) != 0 {
		if result.PlainLyrics == nil || result.Outcome != lrclib.LookupFound && result.Outcome != lrclib.LookupNoSyncedLyrics {
			return empty, errors.New("unexpected plain text in first lyrics result")
		}
		plain = PublicationPreparedLyrics{
			Source: "lrclib", Mode: "plain", Lyrics: *result.PlainLyrics, SHA256: hex.EncodeToString(result.PlainSHA256),
		}
		if err := plain.Validate(); err != nil {
			return empty, err
		}
	}
	if synced.Lyrics != "" && lrclib.AllowedFormat(mode, "lrc") {
		synced.LookupKey = result.LookupKey
		return synced, nil
	}
	if plain.Lyrics != "" && lrclib.AllowedFormat(mode, "plain") {
		plain.LookupKey = result.LookupKey
		return plain, nil
	}
	return empty, nil
}

func (result *PublicationFirstLyricsResult) forKey(key string) *PublicationFirstLyricsResult {
	if result == nil || result.LookupKey != key {
		return nil
	}
	return result
}

// ReadPublicationFirstLyricsResult returns only a matching answer. Even on
// a miss the worker needs the observed row version before starting HTTP.
func (repository *SetupManagerRepository) ReadPublicationFirstLyricsResult(ctx context.Context, positionID uuid.UUID, key string) (*PublicationFirstLyricsResult, int64, error) {
	result, err := readPublicationFirstLyricsResult(ctx, repository.db, positionID)
	if err != nil || result == nil {
		return nil, 0, err
	}
	return result.forKey(key), result.Version, nil
}

func readPublicationFirstLyricsResult(ctx context.Context, db bun.IDB, positionID uuid.UUID) (*PublicationFirstLyricsResult, error) {
	if positionID == uuid.Nil {
		return nil, errors.New("read first publication lyrics: missing position")
	}
	var result PublicationFirstLyricsResult
	err := db.NewRaw(`SELECT lookup_key, result_version, outcome, lyrics, lyrics_sha256, plain_lyrics, plain_sha256 FROM publication_first_lyrics_result
		WHERE position_id=?`, positionID).Scan(ctx, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read first publication lyrics: %w", err)
	}
	return &result, nil
}

// PublicationFirstLyricsWriteWitness pairs the version observed before HTTP
// with source authority re-read after HTTP.
type PublicationFirstLyricsWriteWitness struct {
	LyricsMode      string
	ReleaseID       uuid.UUID
	OutputEpoch     uuid.UUID
	ExpectedVersion int64
	AssociationID   uuid.UUID
	MediaVariantID  domain.MediaVariantID
	DecisionMethod  string
	SourceMetadata  PublicationAnalysedMetadata
}

// SavePublicationFirstLyricsResult checks that the position still needs
// provider lyrics. The winning write and its downstream signals are atomic.
func (repository *SetupManagerRepository) SavePublicationFirstLyricsResult(
	ctx context.Context,
	args AutomaticAlbumFirstLyricsArgs,
	witness PublicationFirstLyricsWriteWitness,
	result PublicationFirstLyricsResult,
	client RiverInserter,
) error {
	if args.ApplyOperationID == uuid.Nil || args.PositionID == uuid.Nil || !validSHA256(args.LookupKey) || client == nil ||
		witness.ReleaseID == uuid.Nil || witness.OutputEpoch == uuid.Nil || witness.AssociationID == uuid.Nil ||
		witness.SourceMetadata.MetadataResultID == uuid.Nil {
		return errors.New("save first publication lyrics: invalid inputs")
	}
	if _, err := result.Prepared("any"); err != nil {
		return fmt.Errorf("save first publication lyrics: %w", err)
	}
	// The effective query is already bound by LookupKey. Only embedded lyrics
	// can take precedence over this answer in the analysed tags.
	embedded := make(map[string][]string)
	for key, values := range witness.SourceMetadata.Tags {
		if strings.EqualFold(strings.TrimSpace(key), "LYRICS") {
			embedded[key] = values
		}
	}
	tags, err := json.Marshal(embedded)
	if err != nil {
		return fmt.Errorf("save first publication lyrics: encode source tags: %w", err)
	}
	var digest, plainDigest any
	if result.PlainSHA256 != nil {
		plainDigest = result.PlainSHA256
	}
	if result.LyricsSHA256 != nil {
		digest = result.LyricsSHA256
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Check the sampled input versions at the insert. A provider result is
		// a fallback fact, not authority to replace later manual metadata.
		var version int64
		err := tx.NewRaw(`INSERT INTO publication_first_lyrics_result AS saved
			(position_id,lookup_key,outcome,lyrics,lyrics_sha256,plain_lyrics,plain_sha256)
			SELECT position.id,?,?,?,?,?,?
			FROM release_track position
			JOIN publication_namespace_state ns ON ns.singleton AND ns.output_epoch=?
			JOIN track_source source ON source.id=? AND source.track_id=position.track_id
			JOIN media_metadata_result metadata ON metadata.id=source.source_metadata_result_id
			WHERE position.id=? AND position.release_id=?
				AND source.compatible AND source.media_variant_id=? AND source.decision_method=?
				AND metadata.id=? AND metadata.winning_result_id=?
				AND COALESCE((
					SELECT jsonb_object_agg(key,value) FROM jsonb_each(NULLIF(metadata.observed_tags,'null'::jsonb))
					WHERE key ~* '^[[:space:]]*lyrics[[:space:]]*$'
				), '{}'::jsonb)=?::jsonb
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
						AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
							WHERE p.apply_operation_id=album.apply_operation_id AND p.position_id=position.id
								AND (p.done OR p.album_delivery=album.album_delivery))
				)
			ON CONFLICT (position_id) DO UPDATE SET
				lookup_key=EXCLUDED.lookup_key, result_version=saved.result_version+1,
				outcome=EXCLUDED.outcome, lyrics=EXCLUDED.lyrics, lyrics_sha256=EXCLUDED.lyrics_sha256,
				plain_lyrics=EXCLUDED.plain_lyrics, plain_sha256=EXCLUDED.plain_sha256
			WHERE saved.result_version=? AND saved.lookup_key<>EXCLUDED.lookup_key
			RETURNING result_version`,
			args.LookupKey, result.Outcome, result.Lyrics, digest, result.PlainLyrics, plainDigest, witness.OutputEpoch, witness.AssociationID,
			args.PositionID, witness.ReleaseID, witness.MediaVariantID, witness.DecisionMethod,
			witness.SourceMetadata.MetadataResultID, witness.SourceMetadata.WinningResultID, string(tags), args.ApplyOperationID,
			witness.ExpectedVersion).Scan(ctx, &version)
		if errors.Is(err, sql.ErrNoRows) {
			// A parallel writer may already have signalled this version.
			current, err := readPublicationFirstLyricsResult(ctx, tx, args.PositionID)
			if err != nil {
				return err
			}
			if current.forKey(args.LookupKey) == nil {
				return ErrPublicationAdmissionConflict
			}
			return wakeFirstLyricsConsumers(ctx, tx, args.ApplyOperationID, args.PositionID, witness.OutputEpoch, current.Version, client)
		}
		if err != nil {
			return fmt.Errorf("save first publication lyrics: store position result: %w", err)
		}
		return wakeFirstLyricsConsumers(ctx, tx, uuid.Nil, args.PositionID, witness.OutputEpoch, version, client)
	})
	var dbErr *pgconn.PgError
	if errors.As(err, &dbErr) && dbErr.Code == "23503" && dbErr.ConstraintName == "publication_first_lyrics_result_position_id_fkey" {
		return nil
	}
	return err
}
