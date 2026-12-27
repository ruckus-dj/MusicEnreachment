package persistence

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// Existing cards use row locks, not one advisory lock per recording. A missing
// card can still supply an independent credit or replace embedded evidence.
type catalogCardFence struct {
	sourceID uuid.UUID
	missing  map[graphIdentity]bool
}

func (fence *catalogCardFence) lock(ctx context.Context, tx bun.Tx, source catalogdb.Source, ids []uuid.UUID) error {
	keys, err := readAlbumCardKeys(ctx, tx, source, ids)
	if err != nil || keys.empty() {
		return err
	}
	var locked []struct{ Kind, Key string }
	if err := tx.NewRaw(`SELECT entity_kind AS kind,provider_key AS key FROM provider_source_entity
		WHERE provider_source_id=? AND ((entity_kind='release' AND provider_key IN (?))
			OR (entity_kind='artist' AND provider_key IN (?)) OR (entity_kind='recording' AND provider_key IN (?)))
		ORDER BY entity_kind,provider_key FOR SHARE NOWAIT`,
		source.ID, bun.List(keys.releases), bun.List(keys.artists), bun.List(keys.recordings)).Scan(ctx, &locked); err != nil {
		return err
	}
	present := make(map[graphIdentity]bool, len(locked))
	for _, row := range locked {
		present[graphIdentity{row.Kind, row.Key}] = true
	}
	for kind, list := range map[string][]string{"release": keys.releases, "artist": keys.artists, "recording": keys.recordings} {
		for _, key := range list {
			card := graphIdentity{kind, key}
			if !present[card] {
				fence.missing[card] = true
			}
		}
	}
	// A refresh between discovery and the locks can introduce other credits.
	current, err := readAlbumCardKeys(ctx, tx, source, ids)
	if err != nil {
		return err
	}
	if !slices.Equal(keys.releases, current.releases) || !slices.Equal(keys.artists, current.artists) ||
		!slices.Equal(keys.recordings, current.recordings) {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// Last step before commit. The immediate FK on (provider_id,provider_source_id)
// forces first inserts to take KEY SHARE. A writer already holding it makes
// NOWAIT fail. A writer arriving later waits only for the absence check.
func (fence catalogCardFence) verify(ctx context.Context, tx bun.Tx) error {
	if len(fence.missing) == 0 {
		return nil
	}
	kinds, keys := make([]string, 0, len(fence.missing)), make([]string, 0, len(fence.missing))
	for card := range fence.missing {
		kinds, keys = append(kinds, card.kind), append(keys, card.key)
	}
	var id uuid.UUID
	err := tx.NewRaw(`SELECT id FROM provider_source WHERE id=? FOR UPDATE NOWAIT`, fence.sourceID).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return err
	}
	var appeared bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM unnest(ARRAY[?]::text[],ARRAY[?]::text[]) AS missing(kind,key)
		JOIN provider_source_entity e ON e.provider_source_id=? AND e.entity_kind=missing.kind AND e.provider_key=missing.key)`,
		bun.List(kinds), bun.List(keys), id).Scan(ctx, &appeared); err != nil {
		return err
	}
	if appeared {
		return ErrPublicationAdmissionConflict
	}
	return nil
}
