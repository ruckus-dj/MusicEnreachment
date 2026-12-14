package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

var ErrOrdinaryPublicationInstallPending = errors.New("ordinary publication installation is unresolved")

// ErrOrdinaryPublicationInstallNotAdmitted marks a Begin failure for which
// this call cannot have issued a permit. An error after successful admission
// within the transaction is ambiguous until the durable receipt is inspected.
var ErrOrdinaryPublicationInstallNotAdmitted = errors.New("ordinary publication installation was not admitted")

// OrdinaryPublicationFileMeasurement binds an observed file version to its
// measured bytes and output-relative location.
type OrdinaryPublicationFileMeasurement struct {
	RelativePath string
	Identity     PublicationFileIdentity
}

// OrdinaryPublicationInstallReceipt is the durable instruction for inspecting
// one exact native installation. StagingName identifies the private directory,
// and the staged file has the basename of Result.Observation.RelativePath.
// The service matches the existing marker's token and version under a writer
// lock, and checks file versions and digests before resolving the permit.
type OrdinaryPublicationInstallReceipt struct {
	Token                           uuid.UUID
	Result                          PublicationResult
	OutputRoot                      string
	StagingName                     string
	StagingLeaseToken               uuid.UUID
	StagingLeaseVersion             fileversion.Stamp
	PreviousTarget                  *OrdinaryPublicationFileMeasurement
	PreviousOutput                  *OrdinaryPublicationFileMeasurement
	ReplaceInspectedSourceRepublish bool
}

type ordinaryPublicationInstallRecord struct {
	Version      int
	Receipt      OrdinaryPublicationInstallReceipt
	SourceLyrics *PublicationInitialLyricsProjection
	SourceCover  *PublicationCoverEmbeddingProjection
	Scope        publicationInstallScope
}

const ordinaryPublicationInstallRecordVersion = 3

type OrdinaryPublicationInstallState string

const (
	OrdinaryPublicationInstallUnknown  OrdinaryPublicationInstallState = ""
	OrdinaryPublicationInstallPending  OrdinaryPublicationInstallState = "pending"
	OrdinaryPublicationInstallFinished OrdinaryPublicationInstallState = "finished"
	OrdinaryPublicationInstallAborted  OrdinaryPublicationInstallState = "aborted"
)

func SameOrdinaryPublicationInstallReceipt(left, right OrdinaryPublicationInstallReceipt) bool {
	return sameJSONValue(mustPublicationJSON(left), mustPublicationJSON(right))
}

// BeginOrdinaryPublicationInstall grants one fresh rename after validating the
// exact result and attempt. An existing receipt is never reissued as authority.
func (repository *SetupManagerRepository) BeginOrdinaryPublicationInstall(
	ctx context.Context, guard PublicationDeliveryGuard, input PublicationInputs, receipt OrdinaryPublicationInstallReceipt,
) (*OrdinaryPublicationInstallReceipt, error) {
	if guard.OrdinaryInstallLeaseToken != uuid.Nil || receipt.Token != uuid.Nil || !validOrdinaryPublicationInstallReceipt(receipt) {
		return nil, errors.Join(ErrOrdinaryPublicationInstallNotAdmitted, ErrPublicationAdmissionConflict)
	}
	receipt.Token = uuid.New()
	install := &ordinaryPublicationInstall{
		input: input, replaceInspectedSourceRepublish: receipt.ReplaceInspectedSourceRepublish,
		begin: true, record: &ordinaryPublicationInstallRecord{
			Version: ordinaryPublicationInstallRecordVersion, Receipt: receipt,
		},
	}
	readyToCommit := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		ok, err := repository.settlePublicationResultTx(ctx, tx, guard, receipt.Result, nil, install)
		if err == nil && !ok {
			return ErrPublicationAdmissionConflict
		}
		readyToCommit = err == nil
		return err
	})
	if err != nil {
		if !readyToCommit {
			err = errors.Join(ErrOrdinaryPublicationInstallNotAdmitted, err)
		}
		return nil, err
	}
	return &install.record.Receipt, nil
}

// PendingOrdinaryPublicationInstall returns inspection evidence only, never
// authority to rename. The caller must take the native lease before inspecting.
func (repository *SetupManagerRepository) PendingOrdinaryPublicationInstall(
	ctx context.Context, guard PublicationDeliveryGuard,
) (*OrdinaryPublicationInstallReceipt, error) {
	record, err := readOrdinaryPublicationInstall(ctx, repository.db, guard)
	if err != nil || record == nil {
		return nil, err
	}
	return &record.Receipt, nil
}

// ReadOrdinaryPublicationInstallState resolves an uncertain settlement
// acknowledgement. A consistent snapshot may still show the pending permit
// while a transaction is committing. Absence alone proves neither outcome.
func (repository *SetupManagerRepository) ReadOrdinaryPublicationInstallState(
	ctx context.Context, guard PublicationDeliveryGuard, receipt OrdinaryPublicationInstallReceipt,
) (OrdinaryPublicationInstallState, error) {
	state := OrdinaryPublicationInstallUnknown
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return state, err
	}
	if receipt.Token == uuid.Nil || receipt.Token != guard.OrdinaryInstallLeaseToken || !validOrdinaryPublicationInstallReceipt(receipt) {
		return state, ErrOrdinaryPublicationInstallPending
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		delivery, err := readLivePublicationDelivery(ctx, tx, guard, "read ordinary publication settlement", false)
		if err != nil {
			return err
		}
		record, err := readOrdinaryPublicationInstall(ctx, tx, guard)
		if err != nil {
			return err
		}
		if record != nil {
			if SameOrdinaryPublicationInstallReceipt(receipt, record.Receipt) {
				state = OrdinaryPublicationInstallPending
			}
			return nil
		}
		var finished bool
		result := receipt.Result
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM operation o JOIN track_publication p ON p.position_id=?
			JOIN publication_namespace_state s ON s.singleton=true AND s.output_epoch=p.epoch
			WHERE o.id=? AND o.kind='publish_track_v1' AND o.state='succeeded' AND o.stage='succeeded'
			AND o.attempt=? AND o.river_job_id=? AND p.epoch=? AND p.generation=?
			AND p.relative_path=? AND p.ownership=?::jsonb
			AND p.actual_audio=?::jsonb AND p.actual_metadata=?::jsonb AND p.actual_assets=?::jsonb
			AND p.quality_policy_version=?
			AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.operation_id=o.id)
			AND NOT EXISTS (SELECT 1 FROM publication_execution_claim c WHERE c.operation_id=o.id)
		)`, guard.ExpectedPositionID, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID,
			guard.Epoch, guard.CandidateGeneration, result.Observation.RelativePath,
			string(mustPublicationJSON(result.InstalledOwnership)), string(result.Observation.ActualAudio),
			string(result.Observation.ActualMetadata), string(result.Observation.ActualAssets), result.Observation.QualityPolicyVersion).Scan(ctx, &finished); err != nil {
			return err
		}
		if finished {
			state = OrdinaryPublicationInstallFinished
			return nil
		}
		if delivery == nil || delivery.Claim.State != "executing" {
			return nil
		}
		attempt := &delivery.Attempt
		if attempt.PreparedCandidate != nil ||
			!publicationResultPathMatches(attempt.NamespaceManifest, result.Observation.RelativePath) ||
			attempt.ExecutionStart != nil && attempt.ExecutionStart.NativeResult != nil ||
			attempt.ManualRewriteStart != nil && attempt.ManualRewriteStart.Candidate != nil ||
			attempt.SourceRepublishStart != nil && attempt.SourceRepublishStart.Candidate != nil {
			return nil
		}
		// Abort leaves the exact admitted payload in the workspace journal and
		// clears the candidate markers without changing CURRENT or the claim.
		workspace := ordinaryInstallWorkspace(receipt)
		identity := result.InstalledOwnership.Identity
		var aborted bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM publication_workspace w WHERE w.id=? AND w.kind='ordinary' AND w.root_path=? AND w.relative_path=?
			AND w.operation_id=? AND w.position_id=? AND w.epoch=? AND w.candidate_generation=? AND w.application_attempt=?
			AND w.cleanup_phase='pending'
			AND w.payload_file_name=? AND w.payload_size_bytes=? AND w.payload_mtime=? AND w.payload_sha256=?
			AND NOT EXISTS (SELECT 1 FROM matching_local_recheck_publication m WHERE m.operation_id=w.operation_id AND m.candidate_payload_sha256 IS NOT NULL)
			AND NOT EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=w.position_id AND p.generation=w.candidate_generation)
		)`, workspace.ID, workspace.RootPath, workspace.RelativePath, guard.OperationID, guard.ExpectedPositionID,
			guard.Epoch, guard.CandidateGeneration, guard.ApplicationAttempt, path.Base(result.Observation.RelativePath),
			*identity.SizeBytes, time.UnixMicro(*identity.MTime), identity.SHA256).Scan(ctx, &aborted); err != nil {
			return err
		}
		if aborted {
			state = OrdinaryPublicationInstallAborted
		}
		return nil
	})
	if err != nil {
		return OrdinaryPublicationInstallUnknown, fmt.Errorf("read ordinary publication settlement: %w", err)
	}
	return state, nil
}

// FinishOrdinaryPublicationInstall settles only the immutable admitted result.
// The caller must have verified the installed file version under its native
// lease, including on a successor delivery. This method performs no native I/O.
func (repository *SetupManagerRepository) FinishOrdinaryPublicationInstall(
	ctx context.Context, guard PublicationDeliveryGuard, token uuid.UUID,
) (bool, error) {
	if token == uuid.Nil || token != guard.OrdinaryInstallLeaseToken {
		return false, ErrOrdinaryPublicationInstallPending
	}
	install := &ordinaryPublicationInstall{finishToken: token}
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		ok, err := repository.settlePublicationResultTx(ctx, tx, guard, PublicationResult{}, nil, install)
		if err != nil || !ok {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		return nil
	})
	return err == nil, err
}

// AbortUnstartedOrdinaryPublicationInstall is safe only after proving the
// staged file never moved, under the same staging lease. It also clears the
// attempt's legacy candidate markers so a retry cannot mistake them for an
// already exposed result.
func (repository *SetupManagerRepository) AbortUnstartedOrdinaryPublicationInstall(
	ctx context.Context, guard PublicationDeliveryGuard, token uuid.UUID,
) error {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return err
	}
	if token == uuid.Nil || token != guard.OrdinaryInstallLeaseToken {
		return ErrOrdinaryPublicationInstallPending
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		delivery, err := readLivePublicationDelivery(ctx, tx, guard, "abort unstarted ordinary publication installation", true)
		if err != nil || delivery == nil {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		record, err := readOrdinaryPublicationInstall(ctx, tx, guard)
		if err != nil || record == nil || record.Receipt.Token != token {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		attempt := &delivery.Attempt
		candidate := record.Receipt.Result
		identity := candidate.InstalledOwnership.Identity
		var changes []string
		var args []any
		if start := attempt.ExecutionStart; start != nil && start.NativeResult != nil {
			if !samePublicationPreparedResult(*start.NativeResult, candidate) {
				return ErrOrdinaryPublicationInstallPending
			}
			next := *start
			next.NativeResult = nil
			changes, args = append(changes, "execution_start"), append(args, &next)
		}
		if start := attempt.ManualRewriteStart; start != nil && start.Candidate != nil {
			if !sameJSONValue(mustPublicationJSON(start.Candidate), mustPublicationJSON(identity)) {
				return ErrOrdinaryPublicationInstallPending
			}
			next := *start
			next.Candidate = nil
			changes, args = append(changes, "manual_rewrite_start"), append(args, &next)
		}
		if start := attempt.SourceRepublishStart; start != nil && start.Candidate != nil {
			if !sameJSONValue(mustPublicationJSON(start.Candidate), mustPublicationJSON(identity)) {
				return ErrOrdinaryPublicationInstallPending
			}
			next := *start
			next.Candidate = nil
			changes, args = append(changes, "source_republish_start"), append(args, &next)
		}
		// Match finish's permit-before-attempt write order. Any stale
		// delivery CAS below restores custody by rolling back the delete.
		if err := record.consume(ctx, tx, guard); err != nil {
			return err
		}
		delivery.ordinaryRow = nil
		if err := writeOrdinaryInstallCandidateChanges(ctx, tx, delivery, true, changes, args); err != nil {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		if err := delivery.writeRiver(ctx, tx, "install_aborted:"+token.String()); err != nil {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		if err := checkPublicationInstallDeliveryWrite(ctx, tx, delivery); err != nil {
			return errors.Join(ErrOrdinaryPublicationInstallPending, err)
		}
		_, err = tx.ExecContext(ctx, `UPDATE matching_local_recheck_publication SET candidate_payload_sha256=NULL
			WHERE operation_id=? AND position_id=? AND output_epoch=? AND candidate_generation=?
			AND candidate_payload_sha256=? AND committed_at IS NULL AND `+publicationMemberWithoutInstall,
			guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration, candidate.Observation.PayloadSHA256)
		return err
	})
}

func readOrdinaryPublicationInstall(ctx context.Context, db bun.IDB, guard PublicationDeliveryGuard) (*ordinaryPublicationInstallRecord, error) {
	var raw json.RawMessage
	var token uuid.UUID
	var matches bool
	err := db.NewRaw(`SELECT token,receipt,operation_id=? AND epoch=? AND candidate_generation=?
		AND (install_scope IS NOT DISTINCT FROM receipt->'Scope')
		AND application_attempt=? AND COALESCE(recovery_river_job_id,river_job_id)=?
		AND (CASE WHEN recovery_river_job_id IS NULL THEN river_attempt ELSE 1 END)<=?
		FROM publication_ordinary_install_permit WHERE position_id=?`,
		guard.OperationID, guard.Epoch, guard.CandidateGeneration, guard.ApplicationAttempt,
		guard.RiverJobID, guard.RiverAttempt, guard.ExpectedPositionID).Scan(ctx, &token, &raw, &matches)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read ordinary publication installation receipt: %w", err)
	}
	var record ordinaryPublicationInstallRecord
	if !matches || decodeStrictJSON(raw, &record) != nil || record.Version != ordinaryPublicationInstallRecordVersion || record.Receipt.Token != token {
		return nil, ErrOrdinaryPublicationInstallPending
	}
	if token == uuid.Nil || !validOrdinaryPublicationInstallReceipt(record.Receipt) || record.Scope.Root != record.Receipt.OutputRoot ||
		record.Scope.Target.PositionID != guard.ExpectedPositionID ||
		record.Scope.Target.RelativePath != record.Receipt.Result.Observation.RelativePath {
		return nil, ErrOrdinaryPublicationInstallPending
	}
	return &record, nil
}

func (record *ordinaryPublicationInstallRecord) admit(
	ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard, delivery *publicationDeliverySnapshot,
) error {
	if err := beginPublicationInstallWrite(ctx, tx, delivery, record.Receipt.Token); err != nil {
		return err
	}
	var previousPosition *uuid.UUID
	var previousPath *string
	if old := record.Scope.Predecessor; old != nil {
		previousPosition, previousPath = &old.PositionID, &old.RelativePath
	}
	receipt := record.Receipt
	workspace := ordinaryInstallWorkspace(receipt)
	if err := retainPublicationWorkspacePayload(ctx, tx, guard, PublicationWorkspaceOrdinary, workspace,
		path.Base(receipt.Result.Observation.RelativePath), receipt.Result.InstalledOwnership.Identity); err != nil {
		return err
	}
	var written string
	if err := tx.NewRaw(`INSERT INTO publication_ordinary_install_permit
		(token,operation_id,position_id,epoch,candidate_generation,application_attempt,river_job_id,river_attempt,
		 claim_uuid,boot_uuid,delivery_token,relative_path,predecessor_position_id,predecessor_relative_path,receipt,install_scope)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?::jsonb,?::jsonb)
		ON CONFLICT DO NOTHING RETURNING to_jsonb(publication_ordinary_install_permit)::text`,
		record.Receipt.Token, guard.OperationID, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
		guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID,
		guard.DeliveryToken, record.Scope.Target.RelativePath, previousPosition, previousPath,
		string(mustPublicationJSON(record)), string(mustPublicationJSON(record.Scope))).Scan(ctx, &written); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOrdinaryPublicationInstallPending
		}
		return err
	}
	if err := insertPublicationInstallEndpoints(ctx, tx, guard.Epoch, guard.OperationID, "ordinary", record.Scope); err != nil {
		return err
	}
	delivery.ordinaryRow = &written
	if err := checkPublicationInstallDeliveryWrite(ctx, tx, delivery); err != nil {
		return err
	}
	return checkPublicationInstallFileScope(ctx, tx, delivery, record.Scope)
}

func ordinaryInstallWorkspace(receipt OrdinaryPublicationInstallReceipt) PublicationWorkspace {
	return PublicationWorkspace{
		ID:           uuid.MustParse(receipt.StagingName),
		RootPath:     receipt.OutputRoot,
		RelativePath: path.Join(path.Dir(receipt.Result.Observation.RelativePath), ".publication-delivery-"+receipt.StagingName),
	}
}

// Stage any compatibility markers under the same transaction as the permit.
// In particular, NativeResult denotes a candidate, not an observed rename; it
// must never survive a failed Begin and feed the legacy recovery path.
func recordOrdinaryInstallCandidates(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt,
	member *publicationMatchingRecheckMember, result PublicationResult, delivery *publicationDeliverySnapshot,
) error {
	identity := result.InstalledOwnership.Identity
	if !publicationResultPathMatches(attempt.NamespaceManifest, result.Observation.RelativePath) {
		return ErrPublicationAdmissionConflict
	}
	var columns []string
	var receipts []any
	if start := attempt.ExecutionStart; start != nil && start.NativeResult == nil {
		start.NativeResult = &result
		columns = append(columns, "execution_start")
		receipts = append(receipts, start)
	}
	if start := attempt.ManualRewriteStart; start != nil && start.Candidate == nil {
		if attempt.Phase != "preparing" || !validManualRewriteIdentity(&identity) {
			return ErrPublicationAdmissionConflict
		}
		start.Candidate = &identity
		columns = append(columns, "manual_rewrite_start")
		receipts = append(receipts, start)
	}
	if start := attempt.SourceRepublishStart; start != nil && start.Candidate == nil {
		if attempt.Phase != "preparing" || !validSourceRepublishCandidateEvidence(&identity) {
			return ErrPublicationAdmissionConflict
		}
		start.Candidate = &identity
		columns = append(columns, "source_republish_start")
		receipts = append(receipts, start)
	}
	if len(columns) != 0 {
		if err := writeOrdinaryInstallCandidateChanges(ctx, tx, delivery, false, columns, receipts); err != nil {
			return fmt.Errorf("record ordinary publication candidate markers: %w", err)
		}
	}
	if attempt.ExecutionStart == nil && member != nil && !member.SamePath && member.PredecessorPositionID != nil &&
		*member.PredecessorPositionID != attempt.PositionID && member.CandidatePayloadSHA256 == nil {
		digest := result.Observation.PayloadSHA256
		args := append([]any{digest}, member.exactArgs()...)
		res, err := tx.ExecContext(ctx, `UPDATE matching_local_recheck_publication SET candidate_payload_sha256=?
			WHERE `+exactMatchingRecheckMember+` AND `+publicationMemberWithoutInstall, args...)
		if err != nil {
			return fmt.Errorf("record ordinary matching move candidate: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrPublicationAdmissionConflict, err)
		}
		member.CandidatePayloadSHA256 = &digest
	}
	return nil
}

func writeOrdinaryInstallCandidateChanges(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot, abort bool,
	columns []string, receipts []any,
) error {
	var assignments []string
	var args []any
	if abort && delivery.Attempt.Phase == "exposing" {
		assignments = append(assignments, `phase='preparing'`)
	}
	for i, column := range columns {
		assignments = append(assignments, column+`=?::jsonb`)
		args = append(args, string(mustPublicationJSON(receipts[i])))
	}
	if len(assignments) == 0 {
		return nil
	}
	return delivery.writeAttempt(ctx, tx, strings.Join(assignments, ","), args...)
}

const publicationAttemptWithoutInstall = `NOT EXISTS (
	SELECT 1 FROM publication_ordinary_install_permit i WHERE i.operation_id=track_publication_attempt.operation_id
) AND NOT EXISTS (
	SELECT 1 FROM publication_prepared_install_permit i WHERE i.operation_id=track_publication_attempt.operation_id
)`

const publicationMemberWithoutInstall = `NOT EXISTS (
	SELECT 1 FROM publication_ordinary_install_permit i WHERE i.operation_id=matching_local_recheck_publication.operation_id
)`

const publicationRecheckWithoutInstall = `NOT EXISTS (
	SELECT 1 FROM matching_local_recheck_publication m
	JOIN publication_ordinary_install_permit i ON i.operation_id=m.operation_id
	WHERE m.recheck_id=matching_local_recheck.id
)`

func (record *ordinaryPublicationInstallRecord) consume(ctx context.Context, tx bun.Tx, guard PublicationDeliveryGuard) error {
	var previousPosition *uuid.UUID
	var previousPath *string
	if old := record.Scope.Predecessor; old != nil {
		previousPosition, previousPath = &old.PositionID, &old.RelativePath
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM publication_ordinary_install_permit
		WHERE operation_id=? AND token=? AND position_id=? AND epoch=? AND candidate_generation=?
		AND application_attempt=? AND COALESCE(recovery_river_job_id,river_job_id)=?
		AND (CASE WHEN recovery_river_job_id IS NULL THEN river_attempt ELSE 1 END)<=?
		AND relative_path=? AND predecessor_position_id IS NOT DISTINCT FROM ?::uuid
		AND predecessor_relative_path IS NOT DISTINCT FROM ?::text
		AND receipt=?::jsonb AND install_scope=?::jsonb`,
		guard.OperationID, record.Receipt.Token, guard.ExpectedPositionID, guard.Epoch, guard.CandidateGeneration,
		guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, record.Scope.Target.RelativePath, previousPosition, previousPath,
		string(mustPublicationJSON(record)), string(mustPublicationJSON(record.Scope)))
	if err != nil {
		return fmt.Errorf("consume ordinary publication installation: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return errors.Join(ErrOrdinaryPublicationInstallPending, err)
	}
	return deletePublicationInstallEndpoints(ctx, tx, guard.Epoch, guard.OperationID, "ordinary")
}

func validOrdinaryPublicationInstallReceipt(receipt OrdinaryPublicationInstallReceipt) bool {
	id, err := uuid.Parse(receipt.StagingName)
	result := receipt.Result
	if err != nil || id == uuid.Nil || id.String() != receipt.StagingName ||
		!filepath.IsAbs(receipt.OutputRoot) || filepath.Clean(receipt.OutputRoot) != receipt.OutputRoot ||
		receipt.StagingLeaseToken == uuid.Nil || !receipt.StagingLeaseVersion.Valid() ||
		receipt.StagingLeaseVersion.SizeBytes != int64(len(receipt.StagingLeaseToken.String())) ||
		result.PreparedCandidateRecovery || result.RecordedNativeRecovery ||
		!frozenPublicationRelativePath(result.Observation.RelativePath) || !validPublicationStageObservation(result.Observation) ||
		!validInstalledPublicationOwnership(result.InstalledOwnership) {
		return false
	}
	target := result.Observation.RelativePath
	validMeasurement := func(measurement *OrdinaryPublicationFileMeasurement) bool {
		return frozenPublicationRelativePath(measurement.RelativePath) &&
			validSourceRepublishCandidateEvidence(&measurement.Identity)
	}
	return (receipt.PreviousTarget == nil || validMeasurement(receipt.PreviousTarget) && receipt.PreviousTarget.RelativePath == target) &&
		(receipt.PreviousOutput == nil || validMeasurement(receipt.PreviousOutput) && receipt.PreviousOutput.RelativePath != target) &&
		(!receipt.ReplaceInspectedSourceRepublish || receipt.PreviousTarget != nil)
}

func (record *ordinaryPublicationInstallRecord) matchesPredecessor(scope publicationInstallScope) bool {
	receipt := record.Receipt
	previous := scope.Predecessor
	if previous == nil {
		return receipt.PreviousTarget == nil && receipt.PreviousOutput == nil
	}
	matches := func(measurement *OrdinaryPublicationFileMeasurement) bool {
		identity := previous.Ownership.Identity
		return measurement != nil && previous.RelativePath == measurement.RelativePath &&
			sameOptionalInt64(identity.SizeBytes, measurement.Identity.SizeBytes) &&
			sameOptionalInt64(identity.MTime, measurement.Identity.MTime) &&
			identity.SHA256 == measurement.Identity.SHA256
	}
	if previous.RelativePath == scope.Target.RelativePath {
		return matches(receipt.PreviousTarget) && receipt.PreviousOutput == nil
	}
	// Legacy source-republish inspection can authorize replacing an
	// independently observed destination, never skipping the old CURRENT.
	if (receipt.PreviousTarget != nil) != receipt.ReplaceInspectedSourceRepublish {
		return false
	}
	if receipt.Result.ObsoleteOutputAbsent != nil {
		// Its exact position, generation, path and claim are validated separately.
		return receipt.PreviousOutput == nil
	}
	return matches(receipt.PreviousOutput)
}
