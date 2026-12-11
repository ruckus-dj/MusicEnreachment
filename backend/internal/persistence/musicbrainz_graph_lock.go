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
// set of inbound aliases being flattened. Registry writers take shared locks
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
	if try && shared {
		var locked bool
		if err := tx.NewRaw(`SELECT bool_and(pg_try_advisory_xact_lock_shared(id)) FROM `+lockIDs, providerID.String(), bun.List(keys)).
			Scan(ctx, &locked); err != nil {
			return fmt.Errorf("try MusicBrainz graph read locks: %w", err)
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

// The provider parent locks exclude new binding FKs; the binding row locks
// also exclude deletes and updates away from the locked parent. Acquire both
// before any binding read, in separate statements to observe prior commits.
func lockMusicBrainzBindingScope(ctx context.Context, tx bun.Tx, providerID uuid.UUID, kind, oldMBID, targetMBID string) error {
	entity, binding, _, providerColumn, _, ok := manualEntityTables(kind)
	if kind == "release" {
		entity, binding, providerColumn, ok = "provider_release", "provider_local_release", "provider_release_id", true
	}
	if !ok {
		return errors.New("unsupported MusicBrainz graph kind")
	}
	if err := lockMusicBrainzGraphKeys(ctx, tx, providerID, false,
		musicBrainzGraphKey(kind, oldMBID), musicBrainzGraphKey(kind, targetMBID)); err != nil {
		return err
	}
	// Reserve the ordinary UPDATE relation lock before taking any tuple locks.
	// Legacy publication readers still take SHARE on these relations before
	// reading bindings and locking the epoch. This is compatible with every
	// other binding writer; removing it while those readers remain can deadlock
	// on the later implicit write lock.
	tables := binding
	if kind == "release" {
		tables += ", provider_local_track"
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE `+tables+` IN ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("reserve MusicBrainz binding write mode: %w", err)
	}
	var entityIDs []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM `+entity+` WHERE provider_id=? AND provider_key IN (?,?)
		ORDER BY id FOR UPDATE NOWAIT`, providerID, oldMBID, targetMBID).Scan(ctx, &entityIDs); err != nil {
		return fmt.Errorf("lock MusicBrainz binding parents: %w", err)
	}
	if len(entityIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `SELECT `+providerColumn+` FROM `+binding+` WHERE provider_id=? AND `+providerColumn+` IN (?)
			ORDER BY `+providerColumn+` FOR UPDATE NOWAIT`, providerID, bun.List(entityIDs)); err != nil {
			return fmt.Errorf("lock MusicBrainz binding rows: %w", err)
		}
	}
	if kind != "release" || len(entityIDs) == 0 {
		return nil
	}
	var trackIDs []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM provider_release_track WHERE provider_id=? AND release_id IN (?)
		ORDER BY id FOR UPDATE NOWAIT`, providerID, bun.List(entityIDs)).Scan(ctx, &trackIDs); err != nil {
		return fmt.Errorf("lock MusicBrainz track binding parents: %w", err)
	}
	if len(trackIDs) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT provider_track_id FROM provider_local_track WHERE provider_id=? AND provider_track_id IN (?)
		ORDER BY provider_track_id FOR UPDATE NOWAIT`, providerID, bun.List(trackIDs)); err != nil {
		return fmt.Errorf("lock MusicBrainz track binding rows: %w", err)
	}
	return nil
}

func lockMusicBrainzRegistryGraph(ctx context.Context, tx bun.Tx, providerID uuid.UUID, graph ProviderGraph) error {
	keys := make([]string, 0, len(graph.Artists)+len(graph.Releases)+len(graph.Recordings))
	for _, artist := range graph.Artists {
		keys = append(keys, musicBrainzGraphKey("artist", artist.ProviderKey))
	}
	for _, release := range graph.Releases {
		keys = append(keys, musicBrainzGraphKey("release", release.ProviderKey))
	}
	for _, recording := range graph.Recordings {
		keys = append(keys, musicBrainzGraphKey("recording", recording.ProviderKey))
	}
	return lockMusicBrainzGraphKeys(ctx, tx, providerID, true, keys...)
}
