package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/google/uuid"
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

// Permit writers use the unique endpoint index as the admission fence. This
// read only classifies conflicts visible in the current snapshot.
func readPublicationInstallEndpointConflictsTx(
	ctx context.Context, tx bun.Tx, epoch, operationID uuid.UUID, endpoints ...publicationInstallEndpoint,
) error {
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
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='output_directory'`).Scan(ctx, &scope.Root); err != nil {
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
	if err := readPublicationInstallPredecessorClaim(ctx, tx, previous, old); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return scope, ErrPublicationAdmissionConflict
		}
		return scope, err
	}
	scope.Predecessor = old
	return scope, nil
}

func readPublicationInstallPredecessorClaim(ctx context.Context, tx bun.Tx, previous *TrackPublication, old *publicationInstallPredecessor) error {
	return tx.NewRaw(`SELECT c.id,c.canonical_key FROM publication_namespace_claim c
		JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
		WHERE c.epoch=? AND c.owner_position_id=? AND c.relative_path=? AND c.node_kind='file'
			AND r.position_id=c.owner_position_id AND r.generation=?`, previous.Epoch, previous.PositionID, previous.RelativePath, previous.Generation).
		Scan(ctx, &old.ClaimID, &old.CanonicalKey)
}

// Start the durable exposure phase before writing file custody. The attempt
// CAS orders a fresh permit against P3 planning/handoff writes; the River CAS
// orders it against a successor execution even when the attempt didn't change.
func beginPublicationInstallWrite(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot, token uuid.UUID) error {
	if delivery.ordinaryRow != nil {
		return ErrOrdinaryPublicationInstallPending
	}
	if delivery.preparedRow != nil {
		return ErrPreparedPublicationInstallPending
	}
	if delivery.Attempt.Phase != "exposing" {
		if err := delivery.writeAttempt(ctx, tx, `phase='exposing'`); err != nil {
			return err
		}
		delivery.Attempt.Phase = "exposing"
	}
	return delivery.writeRiver(ctx, tx, "install_admitted:"+token.String())
}

func checkPublicationInstallDeliveryWrite(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot) error {
	if err := delivery.checkScope(ctx, tx); err != nil {
		return err
	}
	var live bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_execution_claim c WHERE operation_id=? AND application_attempt=? AND to_jsonb(c)=?::jsonb
	)`, delivery.guard.OperationID, delivery.guard.ApplicationAttempt, delivery.claimRow).Scan(ctx, &live); err != nil {
		return err
	}
	if !live {
		return errPublicationDeliveryChanged
	}
	return nil
}

// Recheck file authority after the delivery and endpoint writes, so a change
// that committed while acquiring the CAS targets is not hidden by their waits.
// Catalog freshness is validated separately by result admission.
func checkPublicationInstallFileScope(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot, scope publicationInstallScope) error {
	g := delivery.guard
	if scope.Target.PositionID != g.ExpectedPositionID {
		return ErrPublicationAdmissionConflict
	}
	if err := checkPublicationTargetNamespace(ctx, tx, &delivery.Attempt, scope.Target.CanonicalKey, scope.Target.RelativePath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPublicationAdmissionConflict
		}
		return err
	}
	var rootMatches bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM app_setting WHERE setting_name='output_directory' AND setting_value=?)`,
		scope.Root).Scan(ctx, &rootMatches); err != nil {
		return err
	}
	if !rootMatches {
		return ErrPublicationAdmissionConflict
	}
	if old := scope.Predecessor; old != nil {
		var matches bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM track_publication p
			JOIN publication_namespace_reservation r ON r.position_id=p.position_id AND r.generation=p.generation
			JOIN publication_namespace_claim c ON c.id=r.namespace_claim_id AND c.epoch=p.epoch AND c.owner_position_id=p.position_id
			WHERE p.position_id=? AND p.epoch=? AND p.generation=? AND p.relative_path=? AND p.ownership=?::jsonb
			AND c.id=? AND c.node_kind='file' AND c.canonical_key=? AND c.relative_path=p.relative_path
		)`, old.PositionID, g.Epoch, old.Generation, old.RelativePath, string(mustPublicationJSON(old.Ownership)),
			old.ClaimID, old.CanonicalKey).Scan(ctx, &matches); err != nil {
			return err
		}
		if !matches {
			return ErrPublicationAdmissionConflict
		}
	}
	return nil
}

func insertPublicationInstallEndpoints(
	ctx context.Context, tx bun.Tx, epoch, operationID uuid.UUID, kind string, scope publicationInstallScope,
) error {
	var predecessorPosition, predecessorKey, predecessorPath any
	if old := scope.Predecessor; old != nil {
		predecessorPosition, predecessorKey, predecessorPath = old.PositionID.String(), old.CanonicalKey, old.RelativePath
	}
	var insertedAll bool
	err := tx.NewRaw(`WITH wanted AS (
		SELECT endpoint_kind, endpoint_value, sha256(convert_to(endpoint_value, 'UTF8')) AS endpoint_digest
		FROM (VALUES ('position', ?::text), ('position', ?::text), ('canonical', ?::text),
			('canonical', ?::text), ('path', ?::text), ('path', ?::text)) AS endpoints(endpoint_kind, endpoint_value)
		WHERE endpoint_value IS NOT NULL GROUP BY endpoint_kind, endpoint_value
	), inserted AS (
		INSERT INTO publication_install_endpoint
		(epoch, operation_id, permit_kind, endpoint_kind, endpoint_value, endpoint_digest)
		SELECT ?, ?, ?, endpoint_kind, endpoint_value, endpoint_digest FROM wanted
		ORDER BY endpoint_kind, endpoint_digest, endpoint_value
		ON CONFLICT (epoch, endpoint_kind, endpoint_digest) DO NOTHING RETURNING 1
	)
	SELECT (SELECT count(*) FROM inserted)=(SELECT count(*) FROM wanted)`,
		scope.Target.PositionID.String(), predecessorPosition, scope.Target.CanonicalKey, predecessorKey,
		scope.Target.RelativePath, predecessorPath, epoch, operationID, kind).Scan(ctx, &insertedAll)
	if err != nil {
		return fmt.Errorf("reserve publication installation endpoints: %w", err)
	}
	if !insertedAll {
		endpoints := []publicationInstallEndpoint{scope.Target}
		if scope.Predecessor != nil {
			endpoints = append(endpoints, scope.Predecessor.publicationInstallEndpoint)
		}
		return errors.Join(ErrPublicationAdmissionConflict, readPublicationInstallEndpointConflictsTx(ctx, tx, epoch, operationID, endpoints...))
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

// Destructive callbacks use the same unique custody as permit writers. Their
// rows never commit: on success the caller releases them in its transaction,
// and on error the transaction rolls back. The kind exists only to satisfy
// the endpoint schema; other transactions never see a committed permit for it.
const publicationRemovalEndpointKind = "ordinary"

func reservePublicationRemovalEndpoint(ctx context.Context, tx bun.Tx, epoch, operationID uuid.UUID, endpoint publicationInstallEndpoint) error {
	return insertPublicationInstallEndpoints(ctx, tx, epoch, operationID, publicationRemovalEndpointKind, publicationInstallScope{Target: endpoint})
}

// Check the OLD current row, as custody covers either its position or its
// physical output path.
const publicationCurrentWithoutInstall = `NOT EXISTS (
	SELECT 1 FROM publication_install_endpoint e
	WHERE e.epoch=track_publication.epoch AND (
		(e.endpoint_kind='position' AND e.endpoint_digest=sha256(convert_to(track_publication.position_id::text,'UTF8'))
			AND e.endpoint_value=track_publication.position_id::text)
		OR (e.endpoint_kind='path' AND e.endpoint_digest=sha256(convert_to(track_publication.relative_path,'UTF8'))
			AND e.endpoint_value=track_publication.relative_path))
)`
