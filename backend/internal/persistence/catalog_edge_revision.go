package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type catalogEdgeObservation struct {
	Scope    string
	OwnerID  uuid.UUID
	Revision int64
}

// advanceCatalogEdgeRevisions must run in the same transaction as the move.
// The move itself can change several edges of one owner. In that case compare
// the revision before this transaction's first write, not the new revision:
// otherwise an intervening committed change could hide behind our own update.
// An incomplete batch requires rollback of the entire transaction.
func advanceCatalogEdgeRevisions(ctx context.Context, tx bun.Tx, observed []catalogEdgeObservation) error {
	if len(observed) == 0 {
		return nil
	}
	scopes := make([]string, len(observed))
	ids := make([]uuid.UUID, len(observed))
	revisions := make([]int64, len(observed))
	for i, edge := range observed {
		if edge.Scope == "" || edge.OwnerID == uuid.Nil || edge.Revision < 1 {
			return fmt.Errorf("incomplete catalog edge observation: %w", errMusicBrainzMergeStale)
		}
		scopes[i], ids[i], revisions[i] = edge.Scope, edge.OwnerID, edge.Revision
	}
	result, err := tx.ExecContext(ctx, `UPDATE catalog_edge_revision AS r
		SET revision=nextval('public.catalog_edge_revision_seq'),
			base_revision=expected.revision, last_writer=pg_current_xact_id()
		FROM unnest(ARRAY[?]::text[], ARRAY[?]::uuid[], ARRAY[?]::bigint[]) AS expected(scope,owner_id,revision)
		WHERE (r.scope,r.owner_id)=(expected.scope,expected.owner_id)
			AND CASE WHEN r.last_writer=pg_current_xact_id() THEN r.base_revision
				ELSE r.revision END=expected.revision`, bun.List(scopes), bun.List(ids), bun.List(revisions))
	if err != nil {
		return fmt.Errorf("advance catalog edge revisions: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count catalog edge revisions: %w", err)
	}
	if n != int64(len(observed)) {
		return fmt.Errorf("matched %d of %d catalog edge revisions: %w", n, len(observed), errMusicBrainzMergeStale)
	}
	return nil
}
