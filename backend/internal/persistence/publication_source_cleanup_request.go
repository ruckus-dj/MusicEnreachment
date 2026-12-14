package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

type publicationSourceCleanupAdmissionScope struct {
	candidates []PublicationSourceCleanupCandidate
	positions  map[uuid.UUID]bool
}

var errPublicationCleanupScopeChanged = errors.New("publication cleanup source or borrower scope changed")

func lockPublicationSourceCleanupAdmissionScope(ctx context.Context, tx bun.Tx, position uuid.UUID) (*publicationSourceCleanupAdmissionScope, error) {
	assessment := PublicationSourceCleanupAssessment{PositionID: position}
	if err := readPublicationSourceCleanupAssessmentTx(ctx, tx, position, &assessment); err != nil {
		return nil, fmt.Errorf("discover publication cleanup sources: %w", err)
	}
	if err := filterHandledSourceCleanupAssessment(ctx, tx, &assessment); err != nil {
		return nil, err
	}
	if err := lockCleanupCandidateRows(ctx, tx, assessment.Candidates); err != nil {
		if err == sql.ErrNoRows {
			return nil, errPublicationCleanupScopeChanged
		}
		return nil, fmt.Errorf("lock publication cleanup source identities: %w", err)
	}
	positions, err := lockCleanupBorrowerPositions(ctx, tx, position, assessment.Candidates)
	if err != nil {
		return nil, fmt.Errorf("lock publication cleanup borrower positions: %w", err)
	}
	return &publicationSourceCleanupAdmissionScope{candidates: assessment.Candidates, positions: positions}, nil
}

// The caller owns the output and policy gates and the source compatibility
// fence. Request consumption also locks the source scope before its request row.
func (repository *SetupManagerRepository) admitPublicationSourceCleanupTx(ctx context.Context, tx bun.Tx, request PublicationSourceCleanupAdmission, client RiverInserter, scope *publicationSourceCleanupAdmissionScope) (PublicationSourceCleanupAdmissionResult, error) {
	result := PublicationSourceCleanupAdmissionResult{}
	if request.PositionID == uuid.Nil || request.ExpectedEpoch == uuid.Nil || request.ExpectedGeneration == uuid.Nil || client == nil {
		return result, fmt.Errorf("admit publication source cleanup: position, publication witness, and River client are required")
	}
	var setting string
	err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_remove_sources'`).Scan(ctx, &setting)
	if err == sql.ErrNoRows {
		result.Blockers = []string{"publication source removal is disabled"}
		return result, nil
	}
	if err != nil {
		return result, fmt.Errorf("admit publication source cleanup: read publication_remove_sources: %w", err)
	}
	enabled, err := strconv.ParseBool(setting)
	if err != nil {
		return result, fmt.Errorf("admit publication source cleanup: parse publication_remove_sources: %w", err)
	}
	if !enabled {
		result.Blockers = []string{"publication source removal is disabled"}
		return result, nil
	}
	if scope == nil {
		scope, err = lockPublicationSourceCleanupAdmissionScope(ctx, tx, request.PositionID)
		if err != nil {
			return result, err
		}
	}
	var epoch uuid.UUID
	// Reset is the only epoch writer and is excluded by output admission.
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		return result, fmt.Errorf("admit publication source cleanup: read output epoch: %w", err)
	}
	assessment := PublicationSourceCleanupAssessment{PositionID: request.PositionID}
	if err := readPublicationSourceCleanupAssessmentTx(ctx, tx, request.PositionID, &assessment); err != nil {
		return result, fmt.Errorf("admit publication source cleanup: recheck sources: %w", err)
	}
	if err := filterHandledSourceCleanupAssessment(ctx, tx, &assessment); err != nil {
		return result, err
	}
	if !cleanupCandidateScopeCovers(scope.candidates, assessment.Candidates, scope.positions) {
		return result, errPublicationCleanupScopeChanged
	}
	if len(assessment.Candidates) == 0 {
		result.Blockers = uniquePublicationCleanupStrings(assessment.Blockers)
		return result, nil
	}
	busy, err := hasExistingSourceAnalysisWorkHold(ctx, tx, assessment.Candidates)
	if err != nil {
		return result, fmt.Errorf("admit publication source cleanup: check source analysis work holds: %w", err)
	}
	if busy {
		result.Blockers = []string{"source has an analysis work hold"}
		result.analysisHold = true
		return result, nil
	}
	if epoch != request.ExpectedEpoch || assessment.Epoch != epoch || assessment.Generation != request.ExpectedGeneration {
		result.Blockers = []string{"current publication witness changed"}
		return result, nil
	}
	if blockers := cleanupAdmissionBlockers(assessment, epoch); len(blockers) != 0 {
		result.Blockers = blockers
		if len(blockers) == 1 && blockers[0] == "source is protected by a publication hold" {
			owned, err := hasExistingCleanupOwner(ctx, tx, assessment.Candidates)
			if err != nil {
				return result, err
			}
			if !owned {
				result.publicationHoldCandidates = assessment.Candidates
			}
		}
		return result, nil
	}
	owned, err := hasExistingCleanupOwner(ctx, tx, assessment.Candidates)
	if err != nil {
		return result, err
	}
	if owned {
		result.Blockers = []string{"source already has a cleanup owner"}
		return result, nil
	}
	if err := verifyCleanupCandidateFacts(ctx, tx, assessment.Candidates); err != nil {
		if err == errCleanupCandidateConflict {
			result.Blockers = []string{"source cleanup candidate identities changed or conflict"}
			return result, nil
		}
		return result, err
	}
	opID := uuid.New()
	snapshot, err := json.Marshal(publicationSourceCleanupOperationSnapshot{Version: 1, PositionID: request.PositionID, OutputEpoch: epoch})
	if err != nil {
		return result, fmt.Errorf("admit publication source cleanup: encode operation snapshot: %w", err)
	}
	op := &Operation{ID: opID, Kind: "cleanup_publication_sources_v1", State: "queued", Stage: "queued", Attempt: 1, InputSnapshot: snapshot}
	if err := repository.enqueueOwnedCleanupOperationTx(ctx, tx, op, client, publicationSourceCleanupJobArgs{OperationID: opID}); err != nil {
		return result, fmt.Errorf("admit publication source cleanup: enqueue operation: %w", err)
	}
	for _, candidate := range assessment.Candidates {
		if err := insertCleanupOwner(ctx, tx, op, request, epoch, candidate); err != nil {
			return result, fmt.Errorf("admit publication source cleanup: create owner: %w", err)
		}
	}
	if err := validatePublicationOperationOwnership(ctx, tx, opID); err != nil {
		return result, fmt.Errorf("admit publication source cleanup: %w", err)
	}
	result.OperationID = opID
	return result, nil
}

// PublicationSourceCleanupRequestArgs identifies the exact publication request
// to consume. A superseded origin is a harmless no-op.
type PublicationSourceCleanupRequestArgs struct {
	OriginID uuid.UUID `json:"origin_id"`
}

func (PublicationSourceCleanupRequestArgs) Kind() string {
	return "publication_source_cleanup_request_v1"
}

func (PublicationSourceCleanupRequestArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "pipeline-dispatch"}
}

func (repository *SetupManagerRepository) requestSourceCleanupTx(ctx context.Context, tx bun.Tx, operationID, positionID, epoch, generation uuid.UUID) error {
	var enabledValue string
	err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_remove_sources'`).Scan(ctx, &enabledValue)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read publication source removal setting: %w", err)
	}
	enabled, err := strconv.ParseBool(enabledValue)
	if err != nil {
		return fmt.Errorf("parse publication source removal setting: %w", err)
	}
	if !enabled {
		return nil
	}
	if repository.riverInserter == nil {
		return fmt.Errorf("enqueue publication source cleanup request: River client is required")
	}
	// A replacement is a different witness, even when it uses the same position.
	var oldOrigin uuid.UUID
	err = tx.NewRaw(`SELECT originating_operation_id FROM publication_source_cleanup_request WHERE position_id=? AND output_epoch=? FOR UPDATE`, positionID, epoch).Scan(ctx, &oldOrigin)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("lock superseded source cleanup request: %w", err)
	}
	if _, err := tx.NewRaw(`DELETE FROM publication_source_cleanup_hold_wait WHERE origin_id IN
		(SELECT originating_operation_id FROM publication_source_cleanup_request WHERE position_id=? AND output_epoch=?)`,
		positionID, epoch).Exec(ctx); err != nil {
		return fmt.Errorf("clear superseded source cleanup hold waits: %w", err)
	}
	_, err = tx.NewRaw(`INSERT INTO publication_source_cleanup_request
		(originating_operation_id,position_id,output_epoch,publication_generation)
		VALUES (?,?,?,?) ON CONFLICT (position_id,output_epoch) DO UPDATE SET
		originating_operation_id=EXCLUDED.originating_operation_id,
		publication_generation=EXCLUDED.publication_generation,requested_at=clock_timestamp(),last_attempted_at=NULL,waiting_for_analysis=false`,
		operationID, positionID, epoch, generation).Exec(ctx)
	if err != nil {
		return fmt.Errorf("insert current publication source cleanup request: %w", err)
	}
	if _, err := repository.riverInserter.InsertTx(ctx, tx.Tx, PublicationSourceCleanupRequestArgs{OriginID: operationID}, nil); err != nil {
		return fmt.Errorf("enqueue publication source cleanup request: %w", err)
	}
	return nil
}

// ConsumePublicationSourceCleanupRequest dispatches exactly one request.
// Analysis and publication holds retain the request for an exact wake.
func (repository *SetupManagerRepository) ConsumePublicationSourceCleanupRequest(ctx context.Context, originID uuid.UUID, client RiverInserter) (PublicationSourceCleanupAdmissionResult, error) {
	return repository.consumePublicationSourceCleanupRequest(ctx, originID, client, false, 0, false)
}

var errPublicationCleanupHoldRace = errors.New("publication cleanup hold released during wait registration")

func (repository *SetupManagerRepository) consumePublicationSourceCleanupRequest(ctx context.Context, originID uuid.UUID, client RiverInserter, recovery bool, terminalJobID int64, holdResume bool) (PublicationSourceCleanupAdmissionResult, error) {
	// Recheck in a fresh transaction, preserving the original delivery and any
	// pre-existing wait if a hold vanished during registration.
	var lastErr error
	for range 3 {
		result, err := repository.consumePublicationSourceCleanupRequestAttempt(ctx, originID, client, recovery, terminalJobID, holdResume)
		if !errors.Is(err, errPublicationCleanupHoldRace) && !errors.Is(err, errPublicationCleanupScopeChanged) {
			return result, err
		}
		lastErr = err
	}
	return PublicationSourceCleanupAdmissionResult{}, lastErr
}

func (repository *SetupManagerRepository) consumePublicationSourceCleanupRequestAttempt(ctx context.Context, originID uuid.UUID, client RiverInserter, recovery bool, terminalJobID int64, holdResume bool) (PublicationSourceCleanupAdmissionResult, error) {
	result := PublicationSourceCleanupAdmissionResult{}
	if originID == uuid.Nil || client == nil {
		return result, fmt.Errorf("consume publication source cleanup request: request identity and River client are required")
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("consume publication source cleanup request: lock output gate: %w", err)
		}
		if err := lockPublicationSourceCleanupPolicy(ctx, tx, true); err != nil {
			return fmt.Errorf("consume publication source cleanup request: lock policy gate: %w", err)
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("consume publication source cleanup request: lock source mutation compatibility: %w", err)
		}
		var request struct {
			PositionID uuid.UUID `bun:"position_id"`
			Epoch      uuid.UUID `bun:"output_epoch"`
			Generation uuid.UUID `bun:"publication_generation"`
		}
		err := tx.NewRaw(`SELECT position_id,output_epoch,publication_generation FROM publication_source_cleanup_request WHERE originating_operation_id=?`, originID).Scan(ctx, &request)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read current publication source cleanup request: %w", err)
		}
		var namespaceEpoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &namespaceEpoch); err != nil {
			return fmt.Errorf("read current publication namespace: %w", err)
		}
		scope, err := lockPublicationSourceCleanupAdmissionScope(ctx, tx, request.PositionID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var lockedRequest struct {
			PositionID uuid.UUID `bun:"position_id"`
			Epoch      uuid.UUID `bun:"output_epoch"`
			Generation uuid.UUID `bun:"publication_generation"`
			Waiting    bool      `bun:"waiting_for_analysis"`
		}
		err = tx.NewRaw(`SELECT position_id,output_epoch,publication_generation,waiting_for_analysis FROM publication_source_cleanup_request WHERE originating_operation_id=? FOR UPDATE`, originID).Scan(ctx, &lockedRequest)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock current publication source cleanup request: %w", err)
		}
		if lockedRequest.PositionID != request.PositionID || lockedRequest.Epoch != request.Epoch || lockedRequest.Generation != request.Generation {
			return nil
		}
		if holdResume {
			var ready bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait WHERE origin_id=?)
				AND NOT EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait w
					JOIN publication_source_hold h ON h.source_location_id=w.source_location_id OR h.work_id=w.work_id
					WHERE w.origin_id=?)`, originID, originID).Scan(ctx, &ready); err != nil {
				return fmt.Errorf("check publication cleanup hold release: %w", err)
			}
			if !ready {
				return nil
			}
		}
		if recovery {
			if lockedRequest.Waiting {
				return nil
			}
			var holdWaiting bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait WHERE origin_id=?)`, originID).Scan(ctx, &holdWaiting); err != nil {
				return fmt.Errorf("check retained publication hold waits: %w", err)
			}
			if holdWaiting {
				return nil
			}
			var eligible bool
			err := tx.NewRaw(`SELECT NOT EXISTS (
				SELECT 1 FROM river_job WHERE kind=? AND queue=?
				AND args=jsonb_build_object('origin_id', ?::text)
				AND state NOT IN ('completed','cancelled','discarded')
			) AND (?=0 OR EXISTS (
				SELECT 1 FROM river_job WHERE id=? AND kind=? AND queue=?
				AND args=jsonb_build_object('origin_id', ?::text)
				AND state IN ('completed','cancelled','discarded')
			))`, (PublicationSourceCleanupRequestArgs{}).Kind(), (PublicationSourceCleanupRequestArgs{}).InsertOpts().Queue, originID.String(),
				terminalJobID, terminalJobID, (PublicationSourceCleanupRequestArgs{}).Kind(), (PublicationSourceCleanupRequestArgs{}).InsertOpts().Queue, originID.String()).Scan(ctx, &eligible)
			if err != nil {
				return fmt.Errorf("check terminal source cleanup request delivery: %w", err)
			}
			if !eligible {
				return nil
			}
		}
		var enabledValue string
		err = tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_remove_sources'`).Scan(ctx, &enabledValue)
		enabled := false
		if err != sql.ErrNoRows {
			if err != nil {
				return fmt.Errorf("read publication source removal setting: %w", err)
			}
			enabled, err = strconv.ParseBool(enabledValue)
			if err != nil {
				return fmt.Errorf("parse publication source removal setting: %w", err)
			}
		}
		var current struct {
			Epoch      uuid.UUID `bun:"epoch"`
			Generation uuid.UUID `bun:"generation"`
		}
		err = tx.NewRaw(`SELECT p.epoch,p.generation FROM track_publication p JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch WHERE p.position_id=?`, request.PositionID).Scan(ctx, &current)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("check current publication source cleanup request: %w", err)
		}
		if !enabled || err == sql.ErrNoRows || namespaceEpoch != request.Epoch || current.Epoch != request.Epoch || current.Generation != request.Generation {
			_, deleteErr := tx.NewRaw(`DELETE FROM publication_source_cleanup_request WHERE originating_operation_id=?`, originID).Exec(ctx)
			return deleteErr
		}
		// AdmitPublicationSourceCleanupTx reuses all existing source/borrower checks.
		if scope == nil {
			return errPublicationCleanupScopeChanged
		}
		result, err = repository.admitPublicationSourceCleanupTx(ctx, tx, PublicationSourceCleanupAdmission{PositionID: request.PositionID, ExpectedEpoch: request.Epoch, ExpectedGeneration: request.Generation}, client, scope)
		if err != nil {
			return err
		}
		if result.analysisHold {
			if _, err := tx.NewRaw(`DELETE FROM publication_source_cleanup_hold_wait WHERE origin_id=?`, originID).Exec(ctx); err != nil {
				return fmt.Errorf("clear publication hold waits: %w", err)
			}
			if _, err := tx.NewRaw(`UPDATE publication_source_cleanup_request SET last_attempted_at=clock_timestamp(),waiting_for_analysis=true WHERE originating_operation_id=?`, originID).Exec(ctx); err != nil {
				return fmt.Errorf("retain analysis-blocked source cleanup request: %w", err)
			}
			return nil
		}
		if len(result.publicationHoldCandidates) != 0 {
			if _, err := tx.NewRaw(`DELETE FROM publication_source_cleanup_hold_wait WHERE origin_id=?`, originID).Exec(ctx); err != nil {
				return fmt.Errorf("replace publication hold waits: %w", err)
			}
			var inserted int64
			for _, candidate := range result.publicationHoldCandidates {
				res, err := tx.NewRaw(`INSERT INTO publication_source_cleanup_hold_wait
					(origin_id,hold_operation_id,source_location_id,work_id)
					SELECT ?,h.operation_id,?,? FROM publication_source_hold h
					WHERE h.source_location_id=? OR h.work_id=? ON CONFLICT DO NOTHING`,
					originID, candidate.SourceLocationID, candidate.WorkID, candidate.SourceLocationID, candidate.WorkID).Exec(ctx)
				if err != nil {
					return fmt.Errorf("retain publication hold wait: %w", err)
				}
				count, err := res.RowsAffected()
				if err != nil {
					return fmt.Errorf("count publication hold waits: %w", err)
				}
				inserted += count
			}
			if _, err := tx.NewRaw(`UPDATE publication_source_cleanup_request SET last_attempted_at=clock_timestamp(),waiting_for_analysis=false WHERE originating_operation_id=?`, originID).Exec(ctx); err != nil {
				return fmt.Errorf("retain publication hold-blocked request: %w", err)
			}
			if inserted == 0 {
				// Roll back the wait deletion and retry this same delivery.
				return errPublicationCleanupHoldRace
			}
			if _, err := tx.NewRaw(`SELECT pg_notify(?, ?)`, PublicationCleanupHoldWakeChannel, "origin:"+originID.String()).Exec(ctx); err != nil {
				return fmt.Errorf("notify publication hold registration: %w", err)
			}
			return nil
		}
		if _, err := tx.NewRaw(`DELETE FROM publication_source_cleanup_request WHERE originating_operation_id=?`, originID).Exec(ctx); err != nil {
			return fmt.Errorf("consume publication source cleanup request: %w", err)
		}
		return nil
	})
	return result, err
}

var _ river.JobArgs = publicationSourceCleanupJobArgs{}
