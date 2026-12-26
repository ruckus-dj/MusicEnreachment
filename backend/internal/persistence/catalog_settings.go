package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type CatalogPolicy struct {
	Code     string `json:"code" enum:"musicbrainz,local"`
	Priority int    `json:"priority"`
	Enabled  bool   `json:"enabled"`
}

const catalogPoliciesSQL = `SELECT d.code,COALESCE(c.priority,d.priority) AS priority,COALESCE(c.enabled,true) AS enabled
        FROM (VALUES ('musicbrainz',10),('local',20)) d(code,priority)
        LEFT JOIN catalog_policy c USING(code)`

func (repository *SetupManagerRepository) ReadCatalogPolicies(ctx context.Context) ([]CatalogPolicy, error) {
	return readCatalogPolicies(ctx, repository.db)
}

func (repository *IncomingMatchCandidateRepository) ReadCatalogPolicies(ctx context.Context) ([]CatalogPolicy, error) {
	return readCatalogPolicies(ctx, repository.db)
}

func readCatalogPolicies(ctx context.Context, db bun.IDB) ([]CatalogPolicy, error) {
	var policies []CatalogPolicy
	err := db.NewRaw(catalogPoliciesSQL+` ORDER BY priority,d.code='local'`).Scan(ctx, &policies)
	if err != nil {
		return nil, fmt.Errorf("read catalog policies: %w", err)
	}
	return policies, nil
}

type BoundMetadataEdition struct {
	Code              string    `json:"code"`
	ProviderReleaseID uuid.UUID `json:"provider_release_id"`
	Title             string    `json:"title"`
}

type MetadataEditionSettings struct {
	Editions    []BoundMetadataEdition `json:"editions"`
	Selected    *uuid.UUID             `json:"selected_provider_release_id,omitempty"`
	AlbumPin    *uuid.UUID             `json:"album_pin,omitempty"`
	PositionPin *uuid.UUID             `json:"position_pin,omitempty"`
	Disabled    bool                   `json:"disabled"`
}

// ReadMetadataEditionSettings reports the same decision as first publication.
// The album selection can be inherited even when this track has no binding.
func (repository *SetupManagerRepository) ReadMetadataEditionSettings(ctx context.Context, releaseID, positionID uuid.UUID) (MetadataEditionSettings, error) {
	result := MetadataEditionSettings{Editions: []BoundMetadataEdition{}}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var pins struct{ AlbumPin, PositionPin *uuid.UUID }
		if err := tx.NewRaw(`SELECT a.provider_release_id AS album_pin,t.provider_release_id AS position_pin
			FROM local_release r
			LEFT JOIN metadata_edition a ON a.release_id=r.id AND a.position_id IS NULL AND a.pinned
			LEFT JOIN metadata_edition t ON t.release_id=r.id AND t.position_id=? AND t.pinned
			WHERE r.id=? AND (?::uuid=?::uuid OR EXISTS (SELECT 1 FROM release_track WHERE release_id=r.id AND id=?))`, positionID, releaseID, positionID, uuid.Nil, positionID).Scan(ctx, &pins); err != nil {
			return err
		}
		result.AlbumPin, result.PositionPin = pins.AlbumPin, pins.PositionPin
		choice, err := readMetadataEdition(ctx, tx, releaseID, positionID)
		if err != nil {
			return err
		}
		result.Disabled = choice.Disabled
		if choice.ProviderReleaseID != uuid.Nil {
			result.Selected = &choice.ProviderReleaseID
		}
		if err := tx.NewRaw(boundEditionsSQL+` ORDER BY p.code,r.id`, releaseID, positionID, uuid.Nil, positionID).Scan(ctx, &result.Editions); err != nil {
			return err
		}
		for i := range result.Editions {
			edition := &result.Editions[i]
			if edition.Code != "musicbrainz" {
				continue
			}
			accepted, err := readAcceptedProviderReleaseFields(ctx, tx, releaseID)
			if err != nil {
				return err
			}
			if accepted != nil {
				if title := accepted.title(); title != "" {
					edition.Title = title
				}
			}
		}
		return nil
	})
	if err != nil {
		return MetadataEditionSettings{}, fmt.Errorf("read metadata edition settings: %w", err)
	}
	return result, nil
}
