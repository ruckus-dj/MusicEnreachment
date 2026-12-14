package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

type publicationInstallEndpoint struct {
	PositionID   uuid.UUID
	CanonicalKey string
	RelativePath string
}

type publicationInstallPredecessor struct {
	publicationInstallEndpoint
	Generation uuid.UUID
	ClaimID    uuid.UUID
	Ownership  PublicationCurrentOwnership
}

type publicationInstallScope struct {
	Root        string
	Target      publicationInstallEndpoint
	Predecessor *publicationInstallPredecessor
}

const publicationInstallEndpointLockNamespace int32 = 0x4d544550 // "MTEP"

// Call under the position/namespace locks used to validate the endpoints, with
// all affected endpoints together. Only the exact owning permit may exclude
// its operation. The endpoint locks order this check with concurrent admission
// even for different positions that refer to the same physical path.
func checkPublicationInstallEndpointConflictsTx(
	ctx context.Context, tx bun.Tx, epoch, operationID uuid.UUID, endpoints ...publicationInstallEndpoint,
) error {
	var locks []int32
	for _, endpoint := range endpoints {
		add := func(kind, value string) {
			if value != "" {
				digest := sha256.Sum256([]byte(epoch.String() + ":" + kind + ":" + value))
				locks = append(locks, int32(binary.BigEndian.Uint32(digest[:])))
			}
		}
		if endpoint.PositionID != uuid.Nil {
			add("position", endpoint.PositionID.String())
		}
		add("canonical", endpoint.CanonicalKey)
		add("path", endpoint.RelativePath)
	}
	slices.Sort(locks)
	for _, key := range slices.Compact(locks) {
		if err := advisoryXactLock(ctx, tx, false, publicationInstallEndpointLockNamespace, key); err != nil {
			return fmt.Errorf("lock publication installation endpoint: %w", err)
		}
	}
	for _, endpoint := range endpoints {
		position := ""
		if endpoint.PositionID != uuid.Nil {
			position = endpoint.PositionID.String()
		}
		var ordinary, prepared bool
		err := tx.NewRaw(`SELECT COALESCE(bool_or(permit_kind='ordinary'),false), COALESCE(bool_or(permit_kind='prepared'),false)
			FROM publication_install_endpoint WHERE epoch=? AND operation_id<>? AND (
				(endpoint_kind='position' AND endpoint_digest=sha256(convert_to(?, 'UTF8')) AND endpoint_value=?) OR
				(endpoint_kind='canonical' AND endpoint_digest=sha256(convert_to(?, 'UTF8')) AND endpoint_value=?) OR
				(endpoint_kind='path' AND endpoint_digest=sha256(convert_to(?, 'UTF8')) AND endpoint_value=?))`,
			epoch, operationID, position, position, endpoint.CanonicalKey, endpoint.CanonicalKey,
			endpoint.RelativePath, endpoint.RelativePath).Scan(ctx, &ordinary, &prepared)
		if err != nil {
			return fmt.Errorf("check publication installation endpoints: %w", err)
		}
		if ordinary && prepared {
			return errors.Join(ErrOrdinaryPublicationInstallPending, ErrPreparedPublicationInstallPending)
		}
		if ordinary {
			return ErrOrdinaryPublicationInstallPending
		}
		if prepared {
			return ErrPreparedPublicationInstallPending
		}
	}
	return nil
}

func loadPublicationInstallScope(
	ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, target publicationInstallEndpoint,
	input PublicationInputs, previous *TrackPublication, claimedRoot string,
) (publicationInstallScope, error) {
	var scope publicationInstallScope
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='output_directory' FOR SHARE`).Scan(ctx, &scope.Root); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return scope, ErrPublicationAdmissionConflict
		}
		return scope, err
	}
	if scope.Root != claimedRoot || !filepath.IsAbs(scope.Root) || filepath.Clean(scope.Root) != scope.Root {
		return scope, ErrPublicationAdmissionConflict
	}
	if start := attempt.ExecutionStart; start != nil && start.OutputRoot != scope.Root {
		return scope, ErrPublicationAdmissionConflict
	}
	if start := attempt.ManualRewriteStart; start != nil && start.OutputRoot != scope.Root {
		return scope, ErrPublicationAdmissionConflict
	}
	if first := attempt.CurrentFirstScope; first != nil && first.Namespace.OutputRoot != scope.Root {
		return scope, ErrPublicationAdmissionConflict
	}
	if republish := input.SourceRepublish; republish != nil && republish.OutputRoot != "" && republish.OutputRoot != scope.Root {
		return scope, ErrPublicationAdmissionConflict
	}
	scope.Target = target
	if previous == nil {
		return scope, nil
	}
	old := &publicationInstallPredecessor{
		publicationInstallEndpoint: publicationInstallEndpoint{
			PositionID: previous.PositionID, RelativePath: previous.RelativePath,
		},
		Generation: previous.Generation,
	}
	if previous.Epoch != attempt.Epoch || previous.Generation == uuid.Nil ||
		!frozenPublicationRelativePath(previous.RelativePath) ||
		decodeStrictJSON(previous.Ownership, &old.Ownership) != nil ||
		!validInstalledPublicationOwnership(old.Ownership) {
		return scope, ErrPublicationAdmissionConflict
	}
	if err := lockPublicationInstallPredecessorClaim(ctx, tx, previous, old); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return scope, ErrPublicationAdmissionConflict
		}
		return scope, err
	}
	scope.Predecessor = old
	return scope, nil
}

func lockPublicationInstallPredecessorClaim(ctx context.Context, tx bun.Tx, previous *TrackPublication, old *publicationInstallPredecessor) error {
	return tx.NewRaw(`SELECT c.id,c.canonical_key FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.epoch=? AND c.owner_position_id=? AND c.relative_path=? AND c.node_kind='file'
			AND r.position_id=c.owner_position_id AND r.generation=?
		FOR UPDATE OF c,r`, previous.Epoch, previous.PositionID, previous.RelativePath, previous.Generation).
		Scan(ctx, &old.ClaimID, &old.CanonicalKey)
}

func insertPublicationInstallEndpoints(
	ctx context.Context, tx bun.Tx, epoch, operationID uuid.UUID, kind string, scope publicationInstallScope,
) error {
	var predecessorPosition, predecessorKey, predecessorPath any
	if old := scope.Predecessor; old != nil {
		predecessorPosition, predecessorKey, predecessorPath = old.PositionID.String(), old.CanonicalKey, old.RelativePath
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO publication_install_endpoint
		(epoch, operation_id, permit_kind, endpoint_kind, endpoint_value, endpoint_digest)
		SELECT ?, ?, ?, endpoint_kind, endpoint_value, sha256(convert_to(endpoint_value, 'UTF8'))
		FROM (VALUES ('position', ?::text), ('position', ?::text), ('canonical', ?::text),
			('canonical', ?::text), ('path', ?::text), ('path', ?::text)) AS endpoints(endpoint_kind, endpoint_value)
		WHERE endpoint_value IS NOT NULL
		GROUP BY endpoint_kind, endpoint_value
		ORDER BY endpoint_kind, sha256(convert_to(endpoint_value, 'UTF8')), endpoint_value`,
		epoch, operationID, kind, scope.Target.PositionID.String(), predecessorPosition,
		scope.Target.CanonicalKey, predecessorKey, scope.Target.RelativePath, predecessorPath)
	if err != nil {
		return fmt.Errorf("reserve publication installation endpoints: %w", publicationInstallEndpointAdmissionError(err))
	}
	return nil
}

func deletePublicationInstallEndpoints(ctx context.Context, tx bun.Tx, epoch, operationID uuid.UUID, kind string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_install_endpoint
		WHERE epoch=? AND operation_id=? AND permit_kind=?`, epoch, operationID, kind); err != nil {
		return fmt.Errorf("release publication installation endpoints: %w", err)
	}
	return nil
}

// Check the OLD current row, as custody covers either its position or its
// physical output path. Writers also acquire the endpoint advisory fences
// before changing CURRENT, to order this check with concurrent admission.
const publicationCurrentWithoutInstall = `NOT EXISTS (
	SELECT 1 FROM publication_install_endpoint e
	WHERE e.epoch=track_publication.epoch AND (
		(e.endpoint_kind='position' AND e.endpoint_digest=sha256(convert_to(track_publication.position_id::text,'UTF8'))
			AND e.endpoint_value=track_publication.position_id::text)
		OR (e.endpoint_kind='path' AND e.endpoint_digest=sha256(convert_to(track_publication.relative_path,'UTF8'))
			AND e.endpoint_value=track_publication.relative_path))
)`

// The shared unique endpoint index also checks committed rows invisible to a
// repeatable-read snapshot. The precheck gives a kind-specific error for any
// visible permit; a collision at insertion still fails before native I/O.
func publicationInstallEndpointAdmissionError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "publication_install_endpoint_unique" {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return err
}
