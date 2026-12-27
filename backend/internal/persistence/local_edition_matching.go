package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Compare the persisted edition, including position identities. Replacing
// relations temporarily retires rows even when the final order is unchanged.
const localEditionContentSQL = `SELECT jsonb_build_array(r.title, r.metadata,
	(SELECT jsonb_agg(jsonb_build_array(c.position, c.artist_id, c.credit_name, c.name_join_phrase)
		ORDER BY c.position)
	 FROM provider_release_artist_credit c
	 WHERE c.release_id=r.id AND c.provider_id=r.provider_id AND c.present),
	(SELECT jsonb_agg(jsonb_build_array(t.id, t.recording_id, t.medium, t.position, t.displayed_number, t.metadata)
		ORDER BY t.medium, t.position, t.id)
	 FROM provider_release_track t
	 WHERE t.release_id=r.id AND t.provider_id=r.provider_id AND t.present)
) FROM provider_release r WHERE r.id=?`

func requestLocalEditionMatchingTx(ctx context.Context, tx bun.Tx, releaseID, excludeGroupID uuid.UUID) error {
	// The enabled default may have no policy row yet.
	if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
		return fmt.Errorf("lock Local edition catalog policy: %w", err)
	}
	if err := requestPublishedLocalChanges(ctx, tx, releaseID); err != nil {
		return fmt.Errorf("register published Local edition: %w", err)
	}
	if err := requestPublishedEditionPairs(ctx, tx, releaseID, ProviderRefreshTicket{ProviderID: localProviderID}, "", 0); err != nil {
		return fmt.Errorf("register published Local pairs: %w", err)
	}
	if err := CheckCatalogEnabled(ctx, tx, "local"); err != nil {
		if errors.Is(err, ErrCatalogDisabled) {
			return nil
		}
		return err
	}

	// Collapse all location witnesses before testing activity, as in
	// ReadIncomingMembershipActivity. A dormant member can still establish
	// a Local binding or a manual decision for the group.
	// This does not invalidate the current artist search or request a new generation.
	result, err := tx.NewRaw(`UPDATE incoming_matching_generation target
		SET pending_local_editions=target.pending_local_editions || jsonb_build_object(?::text, ?::text)
		FROM (
		WITH linked AS (
			SELECT w.group_id, w.variant_id,
				bool_or(s.decision_method='manual' OR lt.local_track_id IS NOT NULL OR lr.local_release_id IS NOT NULL) AS protected
			FROM incoming_group_member_media w
			JOIN track_source s ON s.media_variant_id=w.media_variant_id
			LEFT JOIN provider_local_track lt ON lt.local_track_id=s.track_id AND lt.provider_id=?
			LEFT JOIN release_track rt ON rt.track_id=s.track_id
			LEFT JOIN provider_local_release lr ON lr.local_release_id=rt.release_id AND lr.provider_id=?
			GROUP BY w.group_id, w.variant_id
		)
		SELECT g.id
		FROM incoming_group g
		JOIN incoming_group_member m ON m.group_id=g.id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		JOIN incoming_matching_generation gen ON gen.group_id=g.id
		LEFT JOIN linked l ON l.group_id=g.id AND l.variant_id=m.variant_id
		WHERE gen.requested_generation>0 AND NOT g.manual AND COALESCE(a.mode,'automatic')='automatic' AND g.id<>?
		GROUP BY g.id
		HAVING bool_or(l.group_id IS NULL AND m.ready)
			AND NOT bool_or(COALESCE(l.protected,false))
			AND NOT bool_or(l.group_id IS NULL AND COALESCE(m.variant_id=ANY(gen.review_member_ids),false))
		) eligible WHERE eligible.id=target.group_id`, releaseID.String(), uuid.NewString(), localProviderID, localProviderID, excludeGroupID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("register Local edition matching: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count Local edition matching requests: %w", err)
	}
	if count == 0 {
		return nil
	}
	return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
}
