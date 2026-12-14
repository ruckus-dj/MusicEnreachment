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
	return compareRecordingAliases(ctx, tx, providerID, leftID, rightID, nil)
}

// Read both registry identities and their outgoing aliases in one snapshot.
// The cache writer may already have inserted a recording in this transaction;
// its proof must compare the version before that insertion.
func compareRecordingAliases(ctx context.Context, tx bun.Tx, providerID, leftID, rightID uuid.UUID, graph *musicBrainzGraphCapture) (bool, error) {
	var rows []struct {
		ProviderKey string
		Canonical   string
		Revision    int64
	}
	err := tx.NewRaw(`SELECT r.binding_provider_key AS provider_key,
			COALESCE(a.target_mbid::text,r.provider_key) AS canonical,
			COALESCE(CASE WHEN g.last_writer=pg_current_xact_id_if_assigned()
				THEN g.base_revision ELSE g.revision END,0) AS revision
		FROM (VALUES (?::uuid),(?::uuid)) AS input(id)
		JOIN provider_recording r ON r.id=input.id
		JOIN provider p ON p.id=r.provider_id AND p.code='musicbrainz'
		LEFT JOIN musicbrainz_accepted_alias a ON a.provider_id=p.id AND a.entity_kind='recording' AND a.old_mbid::text=r.provider_key
		LEFT JOIN musicbrainz_graph_revision g ON g.provider_id=p.id AND g.entity_kind='recording' AND g.provider_key=r.binding_provider_key
		WHERE p.id=?`, leftID, rightID, providerID).Scan(ctx, &rows)
	if err != nil {
		return false, fmt.Errorf("compare accepted MusicBrainz recording aliases: %w", err)
	}
	if len(rows) != 2 || rows[0].Canonical != rows[1].Canonical {
		return false, nil
	}
	if graph != nil {
		for _, row := range rows {
			graph.remember(graphIdentity{"recording", row.ProviderKey}, row.Revision)
		}
	}
	return true, nil
}
