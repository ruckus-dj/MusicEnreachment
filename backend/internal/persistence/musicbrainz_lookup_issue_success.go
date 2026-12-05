package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/uptrace/bun"
)

// The caller holds the exact response reservation. Success and an issue
// cannot both settle it. Only a newer authoritative card clears an issue.
func reconcileMusicBrainzLookupIssueOnSuccess(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, canonical bool) error {
	kind, mbid, ok := musicBrainzDirectLookupKey(ticket.CacheKey)
	if !ok {
		return nil
	}
	var conflict, cleared bool
	err := tx.NewRaw(`WITH previous AS (
		SELECT fetch_order FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND configuration_identity=? AND entity_kind=? AND mbid=?
	), removed AS (
		DELETE FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND configuration_identity=? AND entity_kind=? AND mbid=?
		AND fetch_order<? AND ?
		RETURNING 1
	)
	SELECT EXISTS (SELECT 1 FROM previous WHERE fetch_order>=?), EXISTS (SELECT 1 FROM removed)`,
		ticket.ProviderSourceID, ticket.ConfigurationIdentity, kind, mbid,
		ticket.ProviderSourceID, ticket.ConfigurationIdentity, kind, mbid,
		ticket.FetchOrder, canonical, ticket.FetchOrder).Scan(ctx, &conflict, &cleared)
	if err != nil {
		return fmt.Errorf("apply successful provider response: verify lookup issue: %w", err)
	}
	if conflict {
		return errors.New("apply successful provider response: reservation already settled with a lookup issue")
	}
	if cleared {
		return notifyMusicBrainzLookupIssueChange(ctx, tx, ticket.ProviderID, kind, mbid)
	}
	return nil
}
