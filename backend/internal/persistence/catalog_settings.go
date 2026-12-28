package persistence

import (
	"context"
	"database/sql"
	"errors"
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

type CatalogSearchInterval struct {
	Code                string `json:"code" enum:"local,musicbrainz"`
	SearchIntervalHours int    `json:"search_interval_hours" minimum:"1" maximum:"2562047"`
}

var ErrCatalogSearchIntervalConflict = errors.New("catalog search interval changed")

const catalogSearchIntervalsSQL = `SELECT p.*,COALESCE(c.search_interval_hours,720) AS search_interval_hours
	FROM (` + catalogPoliciesSQL + `) p LEFT JOIN catalog_policy c USING(code)`

func (repository *SetupManagerRepository) ReadCatalogSearchIntervals(ctx context.Context) ([]CatalogSearchInterval, error) {
	var intervals []CatalogSearchInterval
	err := repository.db.NewRaw(`SELECT code,search_interval_hours FROM (`+catalogSearchIntervalsSQL+`) p ORDER BY code`).Scan(ctx, &intervals)
	if err != nil {
		return nil, fmt.Errorf("read catalog search intervals: %w", err)
	}
	return intervals, nil
}

func (repository *SetupManagerRepository) SetCatalogSearchInterval(ctx context.Context, code string, expectedHours, hours int) error {
	// Check the effective default on insert and recheck the locked row after a concurrent write.
	var saved string
	err := repository.db.NewRaw(`INSERT INTO catalog_policy(code,priority,enabled,search_interval_hours)
		SELECT code,priority,enabled,? FROM (`+catalogSearchIntervalsSQL+`) p
		WHERE code=? AND search_interval_hours=?
		ON CONFLICT (code) DO UPDATE SET search_interval_hours=excluded.search_interval_hours
		WHERE catalog_policy.search_interval_hours=?
		RETURNING code`, hours, code, expectedHours, expectedHours).Scan(ctx, &saved)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCatalogSearchIntervalConflict
	}
	if err != nil {
		return fmt.Errorf("set catalog search interval: %w", err)
	}
	return nil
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

type metadataEditionSnapshot struct {
	MetadataEditionSettings
	Admitted     bool
	AlbumVersion string
	DecisionID   uuid.UUID
	Current      *BoundMetadataEdition
	EdgeVersion  string
}

// ReadMetadataEditionSettings reports the same decision as first publication.
// The album selection can be inherited even when this track has no binding.
func (repository *SetupManagerRepository) ReadMetadataEditionSettings(ctx context.Context, releaseID, positionID uuid.UUID) (MetadataEditionSettings, error) {
	var result metadataEditionSnapshot
	result.Editions = []BoundMetadataEdition{}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		return result.read(ctx, tx, releaseID, positionID)
	})
	if err != nil {
		return MetadataEditionSettings{}, fmt.Errorf("read metadata edition settings: %w", err)
	}
	return result.MetadataEditionSettings, nil
}

func (result *metadataEditionSnapshot) read(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID) error {
	var pins struct {
		AlbumPin, PositionPin *uuid.UUID
		Admitted              bool
		AlbumVersion          string
		EdgeVersion           string
	}
	if err := tx.NewRaw(`SELECT CASE WHEN a.pinned THEN a.provider_release_id END AS album_pin,
		t.provider_release_id AS position_pin,COALESCE(a.admitted,false) AS admitted,
		COALESCE(a.xmin::text,'') AS album_version,
		(SELECT `+metadataGraphVersionSQL+` FROM local_release owner WHERE owner.id=r.id) AS edge_version
		FROM local_release r
		LEFT JOIN metadata_edition a ON a.release_id=r.id AND a.position_id IS NULL
		LEFT JOIN metadata_edition t ON t.release_id=r.id AND t.position_id=? AND t.pinned
		WHERE r.id=? AND (?::uuid=?::uuid OR EXISTS (SELECT 1 FROM release_track WHERE release_id=r.id AND id=?))`, positionID, releaseID, positionID, uuid.Nil, positionID).Scan(ctx, &pins); err != nil {
		return err
	}
	result.AlbumPin, result.PositionPin = pins.AlbumPin, pins.PositionPin
	result.Admitted, result.AlbumVersion = pins.Admitted, pins.AlbumVersion
	choice, err := readMetadataEdition(ctx, tx, releaseID, positionID)
	if err != nil {
		return err
	}
	result.Disabled = choice.Disabled
	result.DecisionID, result.EdgeVersion = choice.DecisionID, pins.EdgeVersion
	if choice.ProviderReleaseID != uuid.Nil {
		result.Selected = &choice.ProviderReleaseID
	}
	if err := tx.NewRaw(boundEditionsSQL+` ORDER BY p.code,r.id`, releaseID, positionID, uuid.Nil, positionID).Scan(ctx, &result.Editions); err != nil {
		return err
	}
	for i := range result.Editions {
		edition := &result.Editions[i]
		if err := edition.readTitle(ctx, tx); err != nil {
			return err
		}
		if edition.ProviderReleaseID == choice.ProviderReleaseID {
			result.Current = edition
		}
	}
	if result.Selected != nil && result.Current == nil {
		result.Current = &BoundMetadataEdition{Code: choice.Code, ProviderReleaseID: *result.Selected}
		if err := tx.NewRaw(`SELECT title FROM provider_release WHERE id=?`, *result.Selected).Scan(ctx, &result.Current.Title); err != nil {
			return err
		}
		return result.Current.readTitle(ctx, tx)
	}
	return nil
}

func (edition *BoundMetadataEdition) readTitle(ctx context.Context, tx bun.Tx) error {
	if edition.Code != "musicbrainz" {
		return nil
	}
	accepted, err := readMusicBrainzEditionFields(ctx, tx, edition.ProviderReleaseID)
	if err != nil {
		return err
	}
	if accepted != nil && accepted.title() != "" {
		edition.Title = accepted.title()
	}
	return nil
}
