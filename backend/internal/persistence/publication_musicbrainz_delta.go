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

// ReadPublicationMusicBrainzDelta reads only the work visible to this delivery.
func (repository *SetupManagerRepository) ReadPublicationMusicBrainzDelta(ctx context.Context, guard PublicationReconciliationDeliveryGuard) (*PublicationMusicBrainzDelta, error) {
	var delta *PublicationMusicBrainzDelta
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		delta, err = readPublicationMusicBrainzDeltaTx(ctx, tx, guard)
		return err
	})
	return delta, err
}

func readPublicationMusicBrainzDeltaTx(ctx context.Context, tx bun.Tx, guard PublicationReconciliationDeliveryGuard) (*PublicationMusicBrainzDelta, error) {
	if tx.Tx == nil {
		return nil, fmt.Errorf("read MusicBrainz publication delta: transaction is required")
	}
	repository := &SetupManagerRepository{}
	event, err := repository.lockPublicationReconciliationDelivery(ctx, tx, guard)
	if err != nil || event == nil {
		return nil, err
	}
	var data []byte
	err = tx.NewRaw(`SELECT provider_delta FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=? AND generation<=?`,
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
