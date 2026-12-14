package persistence

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// CurrentManualRewriteStart binds the preparation inputs and, once ready to
// rename, the exact candidate. Admission still owns the rewrite scope.
type CurrentManualRewriteStart struct {
	Version    int                      `json:"version"`
	Inputs     PublicationInputs        `json:"inputs"`
	OutputRoot string                   `json:"output_root"`
	ToolsRoot  string                   `json:"tools_root"`
	Candidate  *PublicationFileIdentity `json:"candidate,omitempty"`
}

type ManualRewriteToolSelector func(*ToolInstallation) ([]SourceAnalysisToolSelection, error)

func validManualRewriteExecution(input PublicationInputs) bool {
	return ((validManualLyricsRewrite(input) && input.ManualCover == nil) ||
		(input.Version == PublicationInputsVersion && input.IntentKind == "rewrite" && input.ManualCover != nil &&
			input.ManualLyrics == nil && input.Format == publication.AudioFormatSource)) && input.Validate() == nil
}

func validManualRewriteIdentity(identity *PublicationFileIdentity) bool {
	return identity != nil &&
		validInstalledPublicationOwnership(PublicationCurrentOwnership{Version: PublicationCurrentOwnershipVersion, Identity: *identity})
}

// StartCurrentManualRewrite captures CURRENT and the selected tool pair
// together, after the executor has inspected any earlier rename.
func (repository *SetupManagerRepository) StartCurrentManualRewrite(ctx context.Context, guard PublicationDeliveryGuard, openedOutput string,
	chooseTools ManualRewriteToolSelector,
) (*CurrentManualRewriteStart, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return nil, err
	}
	if chooseTools == nil {
		return nil, ErrPublicationAdmissionConflict
	}
	var delivery *publicationDeliverySnapshot
	var input PublicationInputs
	var output, tools, activeID string
	var held uuid.UUID
	var installation ToolInstallation
	err := repository.db.RunInTx(ctx, publicationStartSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		var err error
		delivery, err = readPublicationStartDelivery(ctx, tx, guard, "start current manual rewrite")
		if err != nil {
			return err
		}
		if delivery == nil || delivery.Attempt.Phase != "preparing" || delivery.Operation.Stage != "preparing" ||
			delivery.Attempt.PreparedCandidate != nil {
			return ErrPublicationAdmissionConflict
		}
		input, err = DecodePublicationInputs(delivery.Attempt.FrozenInputs)
		if err != nil {
			return err
		}
		var live bool
		input, live, err = checkCurrentManualRewriteInputs(ctx, tx, &delivery.Attempt, input, false)
		if err != nil || !live {
			return errors.Join(err, ErrPublicationAdmissionConflict)
		}
		output, tools, activeID, _, err = readPublicationStartSettings(ctx, tx)
		if err != nil {
			return err
		}
		id, err := uuid.Parse(activeID)
		if err != nil || !filepath.IsAbs(output) || filepath.Clean(output) != filepath.Clean(openedOutput) || !filepath.IsAbs(tools) {
			return ErrPublicationAdmissionConflict
		}
		if err := tx.NewSelect().Model(&installation).Where("id=?", id).Scan(ctx); err != nil {
			return err
		}
		held, err = readPublicationStartToolHold(ctx, tx, guard.OperationID)
		return err
	})
	if err != nil {
		return nil, err
	}
	input.Tools, err = chooseTools(&installation)
	if err != nil {
		return nil, err
	}
	if err := input.Validate(); err != nil {
		return nil, errors.Join(err, ErrPublicationAdmissionConflict)
	}
	if err := validatePublicationInstallation(&installation, input.Tools); err != nil {
		return nil, err
	}
	start := &CurrentManualRewriteStart{Version: 1, OutputRoot: filepath.Clean(output), ToolsRoot: filepath.Clean(tools), Inputs: input}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := savePublicationStartReceipt(ctx, tx, delivery, "manual_rewrite_start", start); err != nil {
			return err
		}
		if err := pinPublicationStartTools(ctx, tx, guard.OperationID, held, input.Tools); err != nil {
			return err
		}
		if err := checkManualRewriteStartInputs(ctx, tx, &delivery.Attempt, start); err != nil {
			return err
		}
		if err := checkPublicationStartTools(ctx, tx, start.OutputRoot, start.ToolsRoot, input.Tools, ""); err != nil {
			return err
		}
		return checkPublicationStartDelivery(ctx, tx, delivery)
	})
	if err != nil {
		return nil, err
	}
	return start, nil
}

func currentManualRewriteInputs(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) (PublicationInputs, bool, error) {
	return checkCurrentManualRewriteInputs(ctx, tx, attempt, input, true)
}

func checkCurrentManualRewriteInputs(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs, lock bool) (PublicationInputs, bool, error) {
	if !validManualRewriteExecution(input) || attempt.IntentKind != input.IntentKind ||
		attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != input.Rewrite.CurrentGeneration {
		return PublicationInputs{}, false, nil
	}
	var current TrackPublication
	query := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID)
	var locked string
	if lock {
		query.For("UPDATE")
		locked = " FOR UPDATE"
	}
	if err := query.Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PublicationInputs{}, false, nil
		}
		return PublicationInputs{}, false, err
	}
	if !validManualRewriteIdentity(&input.Rewrite.Ownership) ||
		!publicationRewriteMatchesCurrent(current, attempt.Epoch, *input.Rewrite) {
		return PublicationInputs{}, false, nil
	}
	if input.ManualLyrics != nil {
		if !manualLyricsRewriteMatchesCurrent(current, attempt.Epoch, *input.Rewrite) ||
			!checkManualLyricsResultCurrent(ctx, tx, attempt.PositionID, *input.ManualLyrics, current, locked) {
			return PublicationInputs{}, false, nil
		}
	} else if !checkManualCoverResultCurrent(ctx, tx, attempt.PositionID, *input.ManualCover, locked) {
		return PublicationInputs{}, false, nil
	}
	if err := checkPublicationRewriteNamespace(ctx, tx, attempt, input.Rewrite.RelativePath, lock); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PublicationInputs{}, false, nil
		}
		return PublicationInputs{}, false, err
	}
	var metadata PublicationCommitMetadata
	if err := strictMetadata(current.ActualMetadata, &metadata); err != nil {
		return PublicationInputs{}, false, err
	}
	if metadata.Version != 1 {
		return PublicationInputs{}, false, nil
	}
	if input.ManualLyrics != nil {
		for name := range metadata.Tags {
			if strings.EqualFold(strings.TrimSpace(name), "LYRICS") {
				delete(metadata.Tags, name)
			}
		}
	}
	input.DesiredTags = metadata.Tags
	if err := input.Validate(); err != nil {
		return PublicationInputs{}, false, err
	}
	return input, true, nil
}

func checkManualRewriteStartInputs(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, start *CurrentManualRewriteStart) error {
	input, live, err := checkCurrentManualRewriteInputs(ctx, tx, attempt, start.Inputs, false)
	if err != nil || !live || !sameJSONValue(mustPublicationJSON(input), mustPublicationJSON(start.Inputs)) {
		return errors.Join(err, ErrPublicationAdmissionConflict)
	}
	return nil
}

// RecordCurrentManualRewriteCandidate grants recovery authority only for the
// exact validated candidate, before the same-path replacement.
func (repository *SetupManagerRepository) RecordCurrentManualRewriteCandidate(ctx context.Context, guard PublicationDeliveryGuard, identity PublicationFileIdentity) error {
	if !validManualRewriteIdentity(&identity) {
		return errors.New("manual rewrite candidate identity is invalid")
	}
	var delivery *publicationDeliverySnapshot
	err := repository.db.RunInTx(ctx, publicationStartSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		var err error
		delivery, err = readPublicationStartDelivery(ctx, tx, guard, "record manual rewrite candidate")
		if err != nil {
			return err
		}
		if delivery == nil || delivery.Attempt.Phase != "preparing" || delivery.Attempt.ManualRewriteStart == nil ||
			delivery.Attempt.ManualRewriteStart.Candidate != nil {
			return ErrPublicationAdmissionConflict
		}
		return checkManualRewriteStartInputs(ctx, tx, &delivery.Attempt, delivery.Attempt.ManualRewriteStart)
	})
	if err != nil {
		return err
	}
	start := *delivery.Attempt.ManualRewriteStart
	start.Candidate = &identity
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := savePublicationStartReceipt(ctx, tx, delivery, "manual_rewrite_start", start); err != nil {
			return err
		}
		return checkManualRewriteStartInputs(ctx, tx, &delivery.Attempt, &start)
	})
}
