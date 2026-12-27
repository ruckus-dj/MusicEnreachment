//go:build integration

package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Exercise the current delivery's materialization and savepoint without
// creating a River delivery and receipt for every change to live inputs.
func (repository *SetupManagerRepository) MaterializeCurrentArtistOperationForTest(ctx context.Context, runID, groupID uuid.UUID, mode, revision string) (string, error) {
	intent := currentArtistApplyIntent{
		SchemaVersion: CurrentArtistApplySchemaVersion, ApplyOperationID: uuid.New(),
		ParentRunID: runID, GroupID: groupID, Mode: mode, EvaluationRevision: revision,
	}
	var outcome string
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, false); err != nil {
			return err
		}
		header, err := readIncomingMatchEvaluationHeader(ctx, tx, groupID)
		if err != nil {
			return err
		}
		decision, err := currentAutomaticApplyDecision(header)
		if err != nil || header.EvaluationRevision != revision || header.TargetRunID != runID || header.ResultKind != mode {
			outcome = "review_required"
			return nil
		}
		input, err := readCurrentArtistCalculationInput(ctx, tx, uuid.Nil, groupID, []string{decision.SelectedRelease.ProviderReleaseKey}, true)
		if applyInputsUnavailable(err) {
			outcome = "review_required"
			return nil
		}
		if err != nil {
			return err
		}
		header, err = lockCurrentArtistEvaluationHeader(ctx, tx, groupID, revision)
		if err != nil {
			return err
		}
		outcome, err = repository.materializeCurrentArtistOperationTx(ctx, tx, intent, header, input)
		return err
	})
	return outcome, err
}

// Reuse the real publisher fixtures to exercise the negative evidence fence
// without constructing an unrelated Local album in each fixture.
func (repository *SetupManagerRepository) ValidateCatalogMissForTest(ctx context.Context, groupID, runID uuid.UUID) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return validateCatalogMusicBrainzMiss(ctx, tx, groupID, runID)
	})
}
