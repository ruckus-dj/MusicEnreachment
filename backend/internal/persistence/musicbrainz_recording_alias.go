package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// acceptedRecordingAliasIDsEqual compares the terminal accepted MusicBrainz
// identities without changing either recording's historical provider key.
func acceptedRecordingAliasIDsEqual(ctx context.Context, tx bun.Tx, providerID, leftID, rightID uuid.UUID) (bool, error) {
	var equal bool
	err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM provider p
		JOIN provider_recording l ON l.provider_id=p.id AND l.id=?
		JOIN provider_recording r ON r.provider_id=p.id AND r.id=?
		LEFT JOIN musicbrainz_accepted_alias la ON la.provider_id=p.id AND la.entity_kind='recording' AND la.old_mbid::text=l.provider_key
		LEFT JOIN musicbrainz_accepted_alias ra ON ra.provider_id=p.id AND ra.entity_kind='recording' AND ra.old_mbid::text=r.provider_key
		WHERE p.id=? AND p.code='musicbrainz'
		  AND COALESCE(la.target_mbid::text,l.provider_key)=COALESCE(ra.target_mbid::text,r.provider_key)
	)`, leftID, rightID, providerID).Scan(ctx, &equal)
	if err != nil {
		return false, fmt.Errorf("compare accepted MusicBrainz recording aliases: %w", err)
	}
	return equal, nil
}
