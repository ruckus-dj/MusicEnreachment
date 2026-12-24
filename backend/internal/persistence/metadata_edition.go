package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// A provider has at most one release binding per local album. Pick once at
// album scope, even when the chosen edition lacks a particular position.
// Binding method describes how the link was made, not an edition preference.
func readMetadataEdition(ctx context.Context, db bun.IDB, releaseID uuid.UUID) (string, error) {
	var code string
	err := db.NewRaw(`SELECT COALESCE((
		SELECT p.code FROM provider_local_release b
		JOIN provider p ON p.id=b.provider_id
		WHERE b.local_release_id=? AND p.code IN ('musicbrainz','local')
		ORDER BY p.code='local' LIMIT 1
	), '')`, releaseID).Scan(ctx, &code)
	if err != nil {
		return "", fmt.Errorf("read metadata edition: %w", err)
	}
	return code, nil
}
