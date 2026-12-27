package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const musicbrainzMetadataReconciliationScope = "musicbrainz_metadata"

// PublicationMusicBrainzDelta is the bounded provider authority captured for
// one current position. Missing keys and explicitly empty tag values differ.
type PublicationMusicBrainzDelta struct {
	CatalogSwitch         bool                `json:"catalog_switch,omitempty"`
	ProviderSourceID      uuid.UUID           `json:"provider_source_id"`
	Endpoint              string              `json:"endpoint"`
	ConfigurationIdentity string              `json:"configuration_identity"`
	BeforeTags            map[string][]string `json:"before_tags"`
	AfterTags             map[string][]string `json:"after_tags"`
	BeforePathTokens      map[string]string   `json:"before_path_tokens"`
	AfterPathTokens       map[string]string   `json:"after_path_tokens"`
	PathTemplate          string              `json:"path_template,omitempty"`
	ReleaseKey            string              `json:"release_key,omitempty"`
	TrackKey              string              `json:"track_key,omitempty"`
}

// Digest identifies the complete evidence, including missing and empty values.
func (delta *PublicationMusicBrainzDelta) Digest() string {
	if delta == nil {
		return ""
	}
	data, err := json.Marshal(delta)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readPublicationMusicBrainzDeltaTx(ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate) (*PublicationMusicBrainzDelta, error) {
	if tx.Tx == nil {
		return nil, fmt.Errorf("read MusicBrainz publication delta: transaction is required")
	}
	current, err := pendingPublicationUpdateCurrent(ctx, tx, guard)
	if err != nil || !current {
		return nil, err
	}
	return readPublicationMusicBrainzDeltaForGeneration(ctx, tx, guard)
}

// The caller must have validated the exact pending generation in this transaction.
func readPublicationMusicBrainzDeltaForGeneration(ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate) (*PublicationMusicBrainzDelta, error) {
	var data []byte
	err := tx.NewRaw(`SELECT d.provider_delta FROM publication_reconciliation_dirty_scope d
		JOIN release_track r ON r.id=d.position_id JOIN local_release album ON album.id=r.release_id
		WHERE d.output_epoch=? AND d.position_id=? AND d.scope=? AND d.generation<=? AND NOT (`+activeAlbumReviewSQL+`)`,
		guard.OutputEpoch, guard.PositionID, musicbrainzMetadataReconciliationScope, guard.ObservedGeneration).Scan(ctx, &data)
	if err == sql.ErrNoRows || (err == nil && len(data) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz publication delta: %w", err)
	}
	var delta PublicationMusicBrainzDelta
	if err := json.Unmarshal(data, &delta); err != nil {
		return nil, fmt.Errorf("decode MusicBrainz publication delta: %w", err)
	}
	return &delta, nil
}
