package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const (
	obsoleteOutputInstallParked = "The obsolete file was not removed. Retry the interrupted publication if available, then contact support to review the retained cleanup. Do not remove the file manually."
	obsoleteOutputInstallStuck  = "The obsolete file was not removed. Contact support to resolve the retained publication installation and cleanup. Do not remove the file manually."
)

// obsoleteOutputInstallBlock classifies the exact endpoint owners while the
// caller holds the install endpoint locks. Read permit and owner state in one
// snapshot, without taking cross-position row locks in the installer's lock
// order. This decision never grants native authority.
func obsoleteOutputInstallBlock(
	ctx context.Context, tx bun.Tx, epoch uuid.UUID, endpoint publicationInstallEndpoint,
) (string, error) {
	var active, parked, stuck bool
	position := endpoint.PositionID.String()
	err := tx.NewRaw(`
		WITH conflicts AS (
			SELECT DISTINCT operation_id, permit_kind, epoch
			FROM publication_install_endpoint
			WHERE epoch=? AND (
				(endpoint_kind='position' AND endpoint_digest=sha256(convert_to(?, 'UTF8')) AND endpoint_value=?) OR
				(endpoint_kind='canonical' AND endpoint_digest=sha256(convert_to(?, 'UTF8')) AND endpoint_value=?) OR
				(endpoint_kind='path' AND endpoint_digest=sha256(convert_to(?, 'UTF8')) AND endpoint_value=?))
		), owners AS (
			SELECT CASE
				WHEN o.id IS NULL THEN 'stuck'
				WHEN o.state IN ('queued','running') THEN 'active'
				WHEN c.permit_kind='ordinary' AND o.state='failed' AND o.stage='native_install_recovery_required' THEN 'parked'
				ELSE 'stuck'
			END AS status
			FROM conflicts c
			LEFT JOIN publication_ordinary_install_permit i
				ON c.permit_kind='ordinary' AND i.operation_id=c.operation_id AND i.epoch=c.epoch
			LEFT JOIN publication_prepared_install_permit p
				ON c.permit_kind='prepared' AND p.operation_id=c.operation_id AND p.epoch=c.epoch
			LEFT JOIN track_publication_attempt a ON a.operation_id=c.operation_id AND a.epoch=c.epoch
				AND a.position_id=COALESCE(i.position_id,p.position_id)
				AND a.candidate_generation=COALESCE(i.candidate_generation,p.candidate_generation)
			LEFT JOIN operation o ON o.id=a.operation_id AND o.kind='publish_track_v1'
				AND o.attempt=COALESCE(i.application_attempt,p.application_attempt)
				AND o.river_job_id=COALESCE(i.recovery_river_job_id,i.river_job_id,p.river_job_id)
		)
		SELECT COALESCE(bool_or(status='active'),false), COALESCE(bool_or(status='parked'),false),
		       COALESCE(bool_or(status='stuck'),false)
		FROM owners`,
		epoch, position, position, endpoint.CanonicalKey, endpoint.CanonicalKey, endpoint.RelativePath, endpoint.RelativePath,
	).Scan(ctx, &active, &parked, &stuck)
	if err != nil {
		return "", fmt.Errorf("classify obsolete output installation owners: %w", err)
	}
	switch {
	case stuck:
		// Prepared permits currently have no explicit retry once parked.
		return obsoleteOutputInstallStuck, nil
	case parked && !active:
		return obsoleteOutputInstallParked, nil
	default:
		// At least one owner can still progress, or custody settled between
		// the two reads. In either case recheck on a later delivery.
		return "", nil
	}
}
