package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// CurrentArtistApplySchemaVersion identifies the logical apply request. It is
// independent of the evaluation fence version and of the frozen apply schema.
const CurrentArtistApplySchemaVersion = 3

type currentArtistApplyIntent struct {
	SchemaVersion      int       `json:"schema_version"`
	Mode               string    `json:"mode"`
	ApplyOperationID   uuid.UUID `json:"apply_operation_id"`
	ParentRunID        uuid.UUID `json:"parent_run_id"`
	GroupID            uuid.UUID `json:"group_id"`
	EvaluationRevision string    `json:"evaluation_revision"`
}

func decodeCurrentArtistApplyIntent(raw json.RawMessage, operationID uuid.UUID) (currentArtistApplyIntent, error) {
	var intent currentArtistApplyIntent
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&intent); err != nil || decoder.Decode(new(any)) != io.EOF ||
		intent.SchemaVersion != CurrentArtistApplySchemaVersion || !currentMatchingApplyMode(intent.Mode) ||
		intent.ApplyOperationID != operationID || operationID == uuid.Nil || intent.ParentRunID == uuid.Nil ||
		intent.GroupID == uuid.Nil || strings.TrimSpace(intent.EvaluationRevision) == "" {
		return currentArtistApplyIntent{}, errors.New("invalid current artist apply snapshot")
	}
	return intent, nil
}

func currentMatchingApplyMode(mode string) bool {
	return mode == MatchingArtistCurrentResultKind || mode == MatchingFallbackCurrentResultKind
}

func (repository *SetupManagerRepository) enqueueCurrentMatchingApplyTx(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID, revision, mode string) error {
	if repository.riverInserter == nil {
		return errors.New("publish current artist calculation: River inserter is required to admit apply")
	}
	operationID := uuid.New()
	snapshot, err := json.Marshal(currentArtistApplyIntent{
		SchemaVersion: CurrentArtistApplySchemaVersion, Mode: mode,
		ApplyOperationID: operationID, ParentRunID: runID, GroupID: groupID, EvaluationRevision: revision,
	})
	if err != nil {
		return fmt.Errorf("encode current artist apply intent: %w", err)
	}
	child := &Operation{ID: operationID, Kind: MatchingApplyOperationKind, State: "queued", Stage: "queued", InputSnapshot: snapshot}
	if err := repository.createOperationAndEnqueueTx(ctx, tx, child, repository.riverInserter, MatchingApplyOperationArgs{OperationID: operationID}, nil); err != nil {
		return err
	}
	if _, err := tx.NewRaw(`INSERT INTO matching_apply_request(group_id,parent_run_id,evaluation_revision,apply_operation_id,schema_version)
		VALUES (?,?,?,?,?)`, groupID, runID, revision, operationID, CurrentArtistApplySchemaVersion).Exec(ctx); err != nil {
		return fmt.Errorf("persist current artist apply request: %w", err)
	}
	return nil
}

func validateCurrentArtistApplyAdmission(ctx context.Context, tx bun.Tx, intent currentArtistApplyIntent) error {
	// The publisher commits this exact request with its result. Parent
	// operation and run status are bookkeeping, not materialization authority.
	var admitted bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM matching_apply_request request
		WHERE request.apply_operation_id=? AND request.group_id=? AND request.parent_run_id=?
		AND request.evaluation_revision=? AND request.schema_version=?
	)`, intent.ApplyOperationID, intent.GroupID, intent.ParentRunID, intent.EvaluationRevision, CurrentArtistApplySchemaVersion).Scan(ctx, &admitted); err != nil {
		return fmt.Errorf("validate current artist apply request: %w", err)
	}
	if !admitted {
		return errors.New("current artist apply request does not match the published result")
	}
	return nil
}

// The caller holds the exact source scope and owns the locked child operation.
func (repository *SetupManagerRepository) applyCurrentArtistOperationTx(ctx context.Context, tx bun.Tx, operation *Operation, riverJobID int64, check matchingApplyCheck) (bool, error) {
	intent, err := decodeCurrentArtistApplyIntent(operation.InputSnapshot, operation.ID)
	if err != nil {
		return false, err
	}
	if err := validateCurrentArtistApplyAdmission(ctx, tx, intent); err != nil {
		return false, err
	}
	var jobID int64
	err = tx.NewRaw(`SELECT id FROM river_job WHERE id=? AND kind=? AND queue=? AND state='running'
		AND args=jsonb_build_object('operation_id',?::text) FOR UPDATE`, riverJobID, MatchingApplyOperationKind, MatchingLocalQueue, operation.ID.String()).Scan(ctx, &jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock current artist apply delivery: %w", err)
	}
	var outcome string
	err = tx.NewRaw(`SELECT outcome FROM matching_apply_receipt WHERE apply_operation_id=? AND group_id=?`,
		operation.ID, intent.GroupID).Scan(ctx, &outcome)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read current artist apply receipt: %w", err)
	}
	if outcome == "" {
		input, current, err := repository.verifyMatchingApply(ctx, tx, intent, &check)
		if err == ErrMatchingApplyWaitingLocal {
			// The generation row is still locked. A concurrent Local commit
			// either preceded selection or will see this parked operation.
			if err := wakeCurrentIncomingMatchingReconciliationWith(ctx, tx); err != nil {
				return false, err
			}
			_, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).
				Set("state = 'running', stage = ?", matchingApplyWaitingLocal).
				Set("river_job_id = NULL, provider_delivery_claimed_at = NULL").
				Set("provider_execution_epoch = provider_execution_epoch + 1, updated_at = now()").WherePK())
			return err == nil, err
		}
		if err != nil {
			return false, err
		}
		outcome = "stale"
		if input.AuthorityMode != "automatic" {
			outcome = "review_required"
		}
		if current {
			outcome, err = repository.materializeCurrentArtistOperationTx(ctx, tx, intent, check.header, input)
		}
		if err != nil {
			return false, err
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome)
			VALUES (?,?,?)`, operation.ID, intent.GroupID, outcome).Exec(ctx); err != nil {
			return false, fmt.Errorf("persist current artist apply receipt: %w", err)
		}
		if outcome == "applied" {
			if check.generation > 0 {
				digest, err := digestCurrentArtistValues("matching:catalog:musicbrainz", intent)
				if err != nil {
					return false, err
				}
				receipt, err := musicBrainzApplyReceipt(ctx, tx, check.header)
				if err != nil {
					return false, err
				}
				receipt.OperationID, receipt.Generation, receipt.Digest = operation.ID, check.generation, digest
				if err := markCatalogApplied(ctx, tx, intent.GroupID, receipt); err != nil {
					return false, err
				}
				if len(check.local.Evidence) > 0 {
					if err := receipt.linkSavedLocal(ctx, tx, intent.GroupID, check.local); err != nil {
						return false, err
					}
				}
			}
			if err := repository.requestAutoAlbumPublication(ctx, tx, operation.ID, intent.ParentRunID, intent.GroupID); err != nil {
				return false, err
			}
		}
	}
	settleMatchingApplyOperation(operation, outcome)
	operation.ProviderDeliveryClaimedAt = nil
	if _, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(operation).Column("state", "stage", "safe_error", "finished_at", "updated_at", "provider_delivery_claimed_at").WherePK()); err != nil {
		return false, fmt.Errorf("settle current artist apply operation: %w", err)
	}
	return true, nil
}

func (repository *SetupManagerRepository) materializeCurrentArtistOperationTx(ctx context.Context, tx bun.Tx, intent currentArtistApplyIntent, header IncomingMatchEvaluationHeader, input CurrentArtistCalculationInput) (string, error) {
	rejected := func(cause error) {
		LogMatchingRejection(ctx, "current_apply", cause, slog.String("operation_id", intent.ApplyOperationID.String()))
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT current_artist_apply_materialization`); err != nil {
		return "", fmt.Errorf("save current artist apply materialization: %w", err)
	}
	candidates := NewIncomingMatchCandidateRepository(repository.db).WithRiverInserter(repository.riverInserter)
	err := candidates.applyArtistCurrentEvaluationTx(ctx, tx, header, input)
	outcome := "applied"
	if isMatchingWriteContention(err) {
		// Abort and retry the entire delivery, not just its savepoint. A
		// deadlock or serialization failure does not invalidate the decision.
		return "", err
	}
	if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingManualProtection) {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT current_artist_apply_materialization`); err != nil {
			return "", fmt.Errorf("rollback conflicted current artist apply: %w", err)
		}
		rejected(err)
		outcome = "review_required"
	} else if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT current_artist_apply_materialization`); err != nil {
		return "", fmt.Errorf("release current artist apply savepoint: %w", err)
	}
	return outcome, nil
}

// An album grant follows the works that were actually linked by the live
// apply, not the representative work saved for display during calculation.
func readCurrentArtistAutoAlbumWorks(ctx context.Context, tx bun.IDB, groupID, providerID uuid.UUID,
	decision persistedMatchingDecision, byTrack map[uuid.UUID][]PublicationAutoAlbumSource,
) error {
	var rows []struct {
		MemberID                   domain.MediaVariantID `bun:"variant_id"`
		TrackID                    uuid.UUID             `bun:"provider_track_id"`
		PublicationAutoAlbumSource `bun:",extend"`
	}
	if err := tx.NewRaw(`SELECT DISTINCT location.variant_id,binding.provider_track_id,location.work_id,
			location.location_id,identity.media_variant_id,source.id AS track_source_id
		FROM incoming_group_location_execution location
		JOIN source_analysis_work work ON work.id=location.work_id AND work.current_location_id=location.location_id
		JOIN source_work_variant_identity identity ON identity.work_id=work.id
		JOIN track_source source ON source.media_variant_id=identity.media_variant_id AND source.decision_method='automatic'
		JOIN provider_local_track binding ON binding.local_track_id=source.track_id AND binding.provider_id=?
		WHERE location.group_id=? ORDER BY location.work_id,location.location_id,identity.media_variant_id,source.id`,
		providerID, groupID).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("read current artist automatic album linked works: %w", err)
	}
	memberTrack := make(map[domain.MediaVariantID]uuid.UUID, len(decision.Assignments))
	for _, assignment := range decision.Assignments {
		memberTrack[assignment.FileMemberID] = assignment.ProviderTrackID
	}
	matched := make(map[domain.MediaVariantID]bool, len(memberTrack))
	for _, row := range rows {
		if memberTrack[row.MemberID] != row.TrackID {
			continue
		}
		byTrack[row.TrackID] = append(byTrack[row.TrackID], row.PublicationAutoAlbumSource)
		matched[row.MemberID] = true
	}
	if len(matched) != len(memberTrack) {
		return ErrPublicationAdmissionConflict
	}
	return nil
}
