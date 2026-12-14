package persistence

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// PublicationStageObservation is the source-free readback for one artifact.
type PublicationStageObservation struct {
	Version              int               `json:"version"`
	RelativePath         string            `json:"relative_path"`
	Ownership            ArtifactOwnership `json:"ownership"`
	PayloadSHA256        string            `json:"payload_sha256,omitempty"`
	ActualAudio          json.RawMessage   `json:"actual_audio"`
	ActualMetadata       json.RawMessage   `json:"actual_metadata"`
	ActualAssets         json.RawMessage   `json:"actual_assets,omitempty"`
	QualityPolicyVersion int               `json:"quality_policy_version,omitempty"`
}

// Clone detaches JSON evidence and optional ownership pointers from caller-owned memory.
func (o PublicationStageObservation) Clone() PublicationStageObservation {
	o.ActualAudio = append(json.RawMessage(nil), o.ActualAudio...)
	o.ActualMetadata = append(json.RawMessage(nil), o.ActualMetadata...)
	o.ActualAssets = append(json.RawMessage(nil), o.ActualAssets...)
	if o.Ownership.ExpectedSize != nil {
		value := *o.Ownership.ExpectedSize
		o.Ownership.ExpectedSize = &value
	}
	if o.Ownership.ExpectedMTime != nil {
		value := *o.Ownership.ExpectedMTime
		o.Ownership.ExpectedMTime = &value
	}
	return o
}

// ArtifactOwnership captures the expected filesystem identity for an artifact.
type ArtifactOwnership struct {
	ExpectedSize  *int64 `json:"expected_size,omitempty"`
	ExpectedMTime *int64 `json:"expected_mtime,omitempty"`
}

// CheckPublicationDelivery confirms that the guarded delivery is still live.
func (repository *SetupManagerRepository) CheckPublicationDelivery(ctx context.Context, guard PublicationDeliveryGuard) (bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return false, err
	}
	snapshot, err := readLivePublicationDelivery(ctx, repository.db, guard, "check publication delivery", true)
	return snapshot != nil, err
}

// The legacy names are retained for callers being migrated. These helpers
// only read a snapshot; they do not authorize a subsequent unguarded write.
func lockAndValidatePublicationDelivery(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, action string) (*TrackPublicationAttempt, *Operation, *PublicationExecutionClaim, bool, error) {
	s, err := readLivePublicationDelivery(ctx, tx, guard, action, true)
	return s.models(err)
}

func lockPublicationDeliveryIdentity(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, action string) (*TrackPublicationAttempt, *Operation, *PublicationExecutionClaim, bool, error) {
	s, err := readLivePublicationDelivery(ctx, tx, guard, action, false)
	return s.models(err)
}

var errPublicationDeliveryChanged = fmt.Errorf("publication delivery authority changed: %w", ErrPublicationAdmissionConflict)

type publicationDeliverySnapshot struct {
	Attempt      TrackPublicationAttempt
	Operation    Operation
	Claim        *PublicationExecutionClaim
	Queue        string
	attemptedAt  *time.Time
	generation   *uuid.UUID
	attemptRow   string
	operationRow string
	claimRow     *string
	riverMarker  *string
	riverArgs    string
	ordinaryRow  *string
	recoveryJob  *int64
	preparedRow  *string
	guard        PublicationDeliveryGuard
	action       string
}

func (s *publicationDeliverySnapshot) models(err error) (*TrackPublicationAttempt, *Operation, *PublicationExecutionClaim, bool, error) {
	if s == nil || err != nil {
		return nil, nil, nil, false, err
	}
	return &s.Attempt, &s.Operation, s.Claim, true, nil
}

func readLivePublicationDelivery(ctx context.Context, db bun.IDB, guard PublicationDeliveryGuard, action string, requireCurrent bool) (*publicationDeliverySnapshot, error) {
	s, err := observePublicationDelivery(ctx, db, guard, action)
	if err != nil || s == nil {
		return nil, err
	}
	if s.Operation.State != "running" || s.Claim == nil || !publicationClaimMatches(*s.Claim, guard) ||
		!samePublicationExecutionTime(s.Claim.RiverAttemptedAt, s.attemptedAt) ||
		requireCurrent && (s.Claim.State != "executing" || !sameOptionalUUID(s.generation, s.Attempt.ExpectedGeneration)) {
		return nil, nil
	}
	return s, nil
}

func observePublicationDelivery(ctx context.Context, db bun.IDB, guard PublicationDeliveryGuard, action string) (*publicationDeliverySnapshot, error) {
	s := &publicationDeliverySnapshot{guard: guard, action: action}
	// Collect witnesses in one MVCC snapshot. Each typed model below must
	// still match its witness; a concurrent change cannot mix two snapshots.
	err := db.NewRaw(`SELECT to_jsonb(a)::text,to_jsonb(o)::text,to_jsonb(c)::text,
		j.queue,j.attempted_at,j.args::text,(j.metadata->'melotrove_publication_delivery')::text,
		p.generation,to_jsonb(ordinary)::text,ordinary.recovery_river_job_id,to_jsonb(prepared)::text
		FROM track_publication_attempt a
		JOIN release_track position ON position.id=a.position_id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=a.epoch
		JOIN operation o ON o.id=a.operation_id AND o.river_job_id=?
		JOIN river_job j ON j.id=o.river_job_id
		LEFT JOIN publication_execution_claim c ON c.operation_id=o.id AND c.application_attempt=o.attempt
		LEFT JOIN track_publication p ON p.position_id=a.position_id
		LEFT JOIN publication_ordinary_install_permit ordinary ON ordinary.position_id=a.position_id
		LEFT JOIN publication_prepared_install_permit prepared ON prepared.position_id=a.position_id
		WHERE a.operation_id=? AND a.position_id=? AND a.epoch=? AND a.candidate_generation=?
		AND o.kind=? AND o.state IN ('queued','running') AND o.attempt=?
		AND j.kind=o.kind AND j.state='running' AND j.attempt=?
		AND j.queue IN (?,?) AND (?='' OR j.queue=?)
		AND j.args=jsonb_build_object('operation_id',o.id::text)
		AND j.attempted_at IS NOT DISTINCT FROM ?`,
		guard.RiverJobID, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
		(publication.TrackArgs{}).Kind(), guard.ApplicationAttempt, guard.RiverAttempt, publication.Queue, publication.PreparationQueue,
		guard.RiverQueue, guard.RiverQueue, guard.RiverAttemptedAt).
		Scan(ctx, &s.attemptRow, &s.operationRow, &s.claimRow, &s.Queue, &s.attemptedAt, &s.riverArgs, &s.riverMarker,
			&s.generation, &s.ordinaryRow, &s.recoveryJob, &s.preparedRow)
	if err == nil {
		err = db.NewSelect().Model(&s.Attempt).Where("operation_id=? AND to_jsonb(track_publication_attempt)=?::jsonb", guard.OperationID, s.attemptRow).Scan(ctx)
	}
	if err == nil {
		err = db.NewSelect().Model(&s.Operation).Where("id=? AND to_jsonb(operation)=?::jsonb", guard.OperationID, s.operationRow).Scan(ctx)
	}
	if err == nil && s.claimRow != nil {
		s.Claim = new(PublicationExecutionClaim)
		err = db.NewSelect().Model(s.Claim).Where("operation_id=? AND application_attempt=? AND to_jsonb(publication_execution_claim)=?::jsonb",
			guard.OperationID, guard.ApplicationAttempt, s.claimRow).Scan(ctx)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: observe delivery: %w", action, err)
	}
	if !publicationAttemptReadyForTrackDelivery(&s.Attempt) {
		return nil, nil
	}
	return s, nil
}

// For a start or handoff, observe with readLivePublicationDelivery, then
// apply actual changes in attempt -> operation -> River -> claim order.
// Skip rows with no domain transition. A handoff changing the operation's
// River ID must defer the execution claim FK until its exact delete. Return
// any CAS miss to RunInTx so all earlier writes and River inserts roll back.
func (s *publicationDeliverySnapshot) writeAttempt(ctx context.Context, tx bun.Tx, set string, args ...any) error {
	args = append(args, s.guard.OperationID, s.attemptRow)
	return s.scanWrite(ctx, tx, "write attempt",
		`UPDATE track_publication_attempt SET `+set+`
		 WHERE operation_id=? AND to_jsonb(track_publication_attempt)=?::jsonb
		 RETURNING to_jsonb(track_publication_attempt)::text`, &s.attemptRow, args...)
}

func (s *publicationDeliverySnapshot) writeOperation(ctx context.Context, tx bun.Tx, set string, args ...any) error {
	args = append(args, s.guard.OperationID, s.operationRow)
	return s.scanWrite(ctx, tx, "write operation", operationWriteReturningSQL(
		`UPDATE operation SET `+set+` WHERE id=? AND to_jsonb(operation)=?::jsonb`,
		`id,to_jsonb(operation)::text AS witness`, `witness`), &s.operationRow, args...)
}

// writeRiver persists an actual publication milestone, preserving River's
// metadata keys. It tests the exact observed route and execution on River's
// write target, so a reschedule while the write waits cannot authorize it.
func (s *publicationDeliverySnapshot) writeRiver(ctx context.Context, tx bun.Tx, milestone string) error {
	return s.scanWrite(ctx, tx, "write River execution",
		`UPDATE river_job SET metadata=jsonb_set(metadata,'{melotrove_publication_delivery}',
			jsonb_build_object('claim_uuid',?::text,'milestone',?::text))
		WHERE id=? AND kind=? AND state='running' AND queue=? AND attempt=?
		AND attempted_at IS NOT DISTINCT FROM ? AND args=?::jsonb
		AND jsonb_typeof(metadata)='object'
		AND metadata->'melotrove_publication_delivery' IS NOT DISTINCT FROM ?::jsonb
		AND metadata->'melotrove_publication_delivery' IS DISTINCT FROM jsonb_build_object('claim_uuid',?::text,'milestone',?::text)
		RETURNING (metadata->'melotrove_publication_delivery')::text`,
		&s.riverMarker, s.guard.ClaimUUID, milestone, s.guard.RiverJobID, (publication.TrackArgs{}).Kind(), s.Queue,
		s.guard.RiverAttempt, s.attemptedAt, s.riverArgs, s.riverMarker, s.guard.ClaimUUID, milestone)
}

func (s *publicationDeliverySnapshot) deleteClaim(ctx context.Context, tx bun.Tx) error {
	var deleted uuid.UUID
	return s.scanWrite(ctx, tx, "delete claim",
		`DELETE FROM publication_execution_claim WHERE operation_id=? AND application_attempt=?
		AND to_jsonb(publication_execution_claim)=?::jsonb RETURNING claim_uuid`,
		&deleted, s.guard.OperationID, s.guard.ApplicationAttempt, s.claimRow)
}

// Recheck read-only authorities after the guarded writes. Use READ COMMITTED
// when validation must see a concurrent change that committed during a wait.
// Call before the transaction returns and before changing these scope rows.
// The exact claim write (or a fresh claim check for an attempt-only start) is
// separately required.
func (s *publicationDeliverySnapshot) checkScope(ctx context.Context, tx bun.Tx) error {
	var valid bool
	g := s.guard
	if err := tx.NewRaw(`SELECT
		EXISTS (SELECT 1 FROM publication_namespace_state WHERE singleton AND output_epoch=?)
		AND EXISTS (SELECT 1 FROM release_track WHERE id=?)
		AND EXISTS (SELECT 1 FROM track_publication_attempt a WHERE operation_id=? AND to_jsonb(a)=?::jsonb)
		AND EXISTS (SELECT 1 FROM operation o WHERE id=? AND to_jsonb(o)=?::jsonb)
		AND EXISTS (SELECT 1 FROM river_job j WHERE id=? AND kind=? AND state='running' AND queue=? AND attempt=?
			AND attempted_at IS NOT DISTINCT FROM ? AND args=?::jsonb
			AND metadata->'melotrove_publication_delivery' IS NOT DISTINCT FROM ?::jsonb)
		AND (SELECT generation FROM track_publication WHERE position_id=?) IS NOT DISTINCT FROM ?
		AND (SELECT to_jsonb(i) FROM publication_ordinary_install_permit i WHERE position_id=?) IS NOT DISTINCT FROM ?::jsonb
		AND (SELECT to_jsonb(i) FROM publication_prepared_install_permit i WHERE position_id=?) IS NOT DISTINCT FROM ?::jsonb`,
		g.Epoch, g.ExpectedPositionID, g.OperationID, s.attemptRow, g.OperationID, s.operationRow,
		g.RiverJobID, (publication.TrackArgs{}).Kind(), s.Queue, g.RiverAttempt, s.attemptedAt, s.riverArgs, s.riverMarker,
		g.ExpectedPositionID, s.generation, g.ExpectedPositionID, s.ordinaryRow, g.ExpectedPositionID, s.preparedRow).
		Scan(ctx, &valid); err != nil {
		return fmt.Errorf("%s: check scope: %w", s.action, err)
	}
	if !valid {
		return errPublicationDeliveryChanged
	}
	return nil
}

func (s *publicationDeliverySnapshot) scanWrite(ctx context.Context, tx bun.Tx, target, query string, dest any, args ...any) error {
	err := tx.NewRaw(query, args...).Scan(ctx, dest)
	if errors.Is(err, sql.ErrNoRows) {
		return errPublicationDeliveryChanged
	}
	if err != nil {
		return fmt.Errorf("%s: %s: %w", s.action, target, err)
	}
	return nil
}

func validPublicationStageObservation(o PublicationStageObservation) bool {
	if o.Version != 1 || o.RelativePath == "" || strings.ContainsAny(o.RelativePath, "\\\x00") || path.IsAbs(o.RelativePath) ||
		len(o.RelativePath) >= 2 && ((o.RelativePath[0] >= 'A' && o.RelativePath[0] <= 'Z') || (o.RelativePath[0] >= 'a' && o.RelativePath[0] <= 'z')) && o.RelativePath[1] == ':' ||
		path.Clean(o.RelativePath) != o.RelativePath {
		return false
	}
	for _, part := range strings.Split(o.RelativePath, "/") {
		if part == ".." || part == "." || part == "" {
			return false
		}
	}
	if o.Ownership.ExpectedSize != nil && *o.Ownership.ExpectedSize < 0 {
		return false
	}
	if o.PayloadSHA256 != "" {
		b, err := hex.DecodeString(o.PayloadSHA256)
		if err != nil || len(b) != 32 {
			return false
		}
	}
	if !publicationJSONObject(o.ActualAudio) || !publicationJSONObject(o.ActualMetadata) {
		return false
	}
	if len(o.ActualAssets) == 0 {
		return o.QualityPolicyVersion == 0
	}
	assets, err := DecodePublicationAssetOutcomes(o.ActualAssets)
	if err != nil {
		return false
	}
	var metadata PublicationCommitMetadata
	if strictMetadata(o.ActualMetadata, &metadata) != nil || assets.ValidateAgainstMetadata(metadata.Tags, nil) != nil {
		return false
	}
	return o.QualityPolicyVersion >= 0
}
