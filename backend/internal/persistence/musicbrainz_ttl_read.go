package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// MusicBrainzCardCheckedAt returns only accepted versioned direct-card evidence
// for the pinned source and configuration.
func (repository *ProviderCacheRepository) MusicBrainzCardCheckedAt(ctx context.Context, source uuid.UUID, identity, kind, mbid string) (*time.Time, error) {
	var checked time.Time
	err := repository.db.NewRaw(`SELECT e.last_successful_check_at FROM provider_source_entity e
		JOIN provider_source s ON s.id=e.provider_source_id AND s.configuration_identity=?
		WHERE e.provider_source_id=? AND e.entity_kind=? AND e.provider_key=?
		AND e.content_revision IS NOT NULL AND e.last_successful_check_at IS NOT NULL`,
		identity, source, kind, mbid).Scan(ctx, &checked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz card freshness: %w", err)
	}
	return &checked, nil
}
