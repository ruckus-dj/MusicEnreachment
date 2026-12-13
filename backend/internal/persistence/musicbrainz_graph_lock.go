package persistence

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func musicBrainzGraphKey(kind, mbid string) string { return kind + ":" + strings.ToLower(mbid) }

// Take this after the provider source lock, before touching registry rows.
// Both endpoints of an accepted alias must be held: this also freezes the
// set of inbound aliases being flattened. Graph writers reserve the exact keys
// even when a parent row does not yet exist.
func lockMusicBrainzGraphKeys(ctx context.Context, tx bun.Tx, providerID uuid.UUID, shared bool, keys ...string) error {
	return lockMusicBrainzGraphKeysMode(ctx, tx, providerID, shared, false, keys)
}

func lockMusicBrainzGraphKeysMode(ctx context.Context, tx bun.Tx, providerID uuid.UUID, shared, try bool, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	// Order the actual lock IDs; a hash collision cannot invert the order.
	const lockIDs = `(SELECT DISTINCT hashtextextended('musicbrainz-graph:' || ? || ':' || key,0) AS id
		FROM unnest(ARRAY[?]::text[]) AS keys(key) ORDER BY id) AS locks`
	if try {
		function := "pg_try_advisory_xact_lock"
		if shared {
			function = "pg_try_advisory_xact_lock_shared"
		}
		var locked bool
		if err := tx.NewRaw(`SELECT bool_and(`+function+`(id)) FROM `+lockIDs, providerID.String(), bun.List(keys)).
			Scan(ctx, &locked); err != nil {
			return fmt.Errorf("try MusicBrainz graph locks: %w", err)
		}
		if !locked {
			return fmt.Errorf("MusicBrainz graph changed concurrently: %w", errMusicBrainzMergeStale)
		}
		return nil
	}
	query := `SELECT pg_advisory_xact_lock(id) FROM ` + lockIDs
	if shared {
		query = `SELECT pg_advisory_xact_lock_shared(id) FROM ` + lockIDs
	}
	if _, err := tx.ExecContext(ctx, query, providerID.String(), bun.List(keys)); err != nil {
		return fmt.Errorf("lock MusicBrainz graph: %w", err)
	}
	return nil
}

// The graph keys protect source evidence and the application alias graph.
// Canonical eligibility of binding and alias writes is enforced by the DB.
func lockMusicBrainzBindingScope(ctx context.Context, tx bun.Tx, providerID uuid.UUID, kind, oldMBID, targetMBID string) error {
	if kind != "artist" && kind != "recording" && kind != "release" {
		return errors.New("unsupported MusicBrainz graph kind")
	}
	return lockMusicBrainzGraphKeys(ctx, tx, providerID, false,
		musicBrainzGraphKey(kind, oldMBID), musicBrainzGraphKey(kind, targetMBID))
}

// Lock every touched graph identity before locking or modifying response and
// projection rows. Overlapping multi-entity responses take the same sorted
// locks, while independent cards do not serialize on the provider source row.
func lockProviderGraphWriteKeys(ctx context.Context, tx bun.Tx, providerID uuid.UUID, cacheKey string, graph ProviderGraph) error {
	keys := make([]string, 0, 1+len(graph.Entities)+len(graph.Artists)+len(graph.Releases)+len(graph.Recordings))
	if kind, mbid, ok := musicBrainzDirectLookupKey(cacheKey); ok {
		keys = append(keys, musicBrainzGraphKey(kind, mbid))
	}
	for _, entity := range graph.Entities {
		keys = append(keys, musicBrainzGraphKey(entity.Kind, entity.ProviderKey))
	}
	for _, artist := range graph.Artists {
		keys = append(keys, musicBrainzGraphKey("artist", artist.ProviderKey))
	}
	for _, release := range graph.Releases {
		keys = append(keys, musicBrainzGraphKey("release", release.ProviderKey))
	}
	for _, recording := range graph.Recordings {
		keys = append(keys, musicBrainzGraphKey("recording", recording.ProviderKey))
	}
	return lockMusicBrainzGraphKeys(ctx, tx, providerID, false, keys...)
}
