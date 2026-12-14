package persistence

import (
	"context"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Retry does not acquire a native install grant. The existing permit keeps
// custody of its endpoints, and the worker checks them again before native I/O.
func readPublicationRetryInstallScope(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt,
	target publicationInstallEndpoint, input PublicationInputs, previous *TrackPublication, root string,
) (publicationInstallScope, error) {
	scope := publicationInstallScope{Root: root, Target: target}
	var persistedRoot string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='output_directory'`).Scan(ctx, &persistedRoot); err != nil {
		return scope, err
	}
	if persistedRoot != root || !filepath.IsAbs(root) || filepath.Clean(root) != root ||
		attempt.ExecutionStart != nil && attempt.ExecutionStart.OutputRoot != root ||
		attempt.ManualRewriteStart != nil && attempt.ManualRewriteStart.OutputRoot != root ||
		attempt.CurrentFirstScope != nil && attempt.CurrentFirstScope.Namespace.OutputRoot != root ||
		input.SourceRepublish != nil && input.SourceRepublish.OutputRoot != "" && input.SourceRepublish.OutputRoot != root {
		return scope, ErrPublicationAdmissionConflict
	}
	if previous == nil {
		return scope, nil
	}
	old := &publicationInstallPredecessor{
		publicationInstallEndpoint: publicationInstallEndpoint{PositionID: previous.PositionID, RelativePath: previous.RelativePath},
		Generation:                 previous.Generation,
	}
	if previous.Epoch != attempt.Epoch || previous.Generation == uuid.Nil || !frozenPublicationRelativePath(previous.RelativePath) ||
		decodeStrictJSON(previous.Ownership, &old.Ownership) != nil || !validInstalledPublicationOwnership(old.Ownership) {
		return scope, ErrPublicationAdmissionConflict
	}
	if err := tx.NewRaw(`SELECT c.id,c.canonical_key FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.epoch=? AND c.owner_position_id=? AND c.relative_path=? AND c.node_kind='file'
			AND r.position_id=c.owner_position_id AND r.generation=?`,
		previous.Epoch, previous.PositionID, previous.RelativePath, previous.Generation).Scan(ctx, &old.ClaimID, &old.CanonicalKey); err != nil {
		return scope, err
	}
	scope.Predecessor = old
	return scope, nil
}
