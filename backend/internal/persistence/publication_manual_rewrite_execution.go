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
	var start *CurrentManualRewriteStart
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockToolsMoveReaders(ctx, tx); err != nil {
			return err
		}
		if err := lockPackageSelections(ctx, tx, []string{"ffmpeg"}); err != nil {
			return err
		}
		attempt, operation, _, live, err := lockAndValidatePublicationDeliveryWithEpoch(ctx, tx, guard, "start current manual rewrite", true)
		if err != nil {
			return err
		}
		if !live || attempt.Phase != "preparing" || operation.Stage != "preparing" || attempt.PreparedCandidate != nil {
			return ErrPublicationAdmissionConflict
		}
		input, err := DecodePublicationInputs(attempt.FrozenInputs)
		if err != nil {
			return err
		}
		input, live, err = currentManualRewriteInputs(ctx, tx, attempt, input)
		if err != nil || !live {
			return errors.Join(err, ErrPublicationAdmissionConflict)
		}
		var output, tools, activeID string
		err = tx.NewRaw(`SELECT
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='output_directory'),''),
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='tools_directory'),''),
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='active_ffmpeg_installation_id'),'')`).
			Scan(ctx, &output, &tools, &activeID)
		if err != nil {
			return err
		}
		id, err := uuid.Parse(activeID)
		if err != nil || !filepath.IsAbs(output) || filepath.Clean(output) != filepath.Clean(openedOutput) || !filepath.IsAbs(tools) {
			return ErrPublicationAdmissionConflict
		}
		var installation ToolInstallation
		if err := tx.NewSelect().Model(&installation).Where("id=?", id).Scan(ctx); err != nil {
			return err
		}
		input.Tools, err = chooseTools(&installation)
		if err != nil {
			return err
		}
		if err := input.Validate(); err != nil || len(input.Tools) == 0 || input.Tools[0].InstallationID != installation.ID {
			return errors.Join(err, ErrPublicationAdmissionConflict)
		}
		if err := validatePublicationInstallation(&installation, input.Tools); err != nil {
			return err
		}
		if err := pinCurrentPublicationTools(ctx, tx, attempt.OperationID, input.Tools); err != nil {
			return err
		}
		start = &CurrentManualRewriteStart{Version: 1, OutputRoot: filepath.Clean(output), ToolsRoot: filepath.Clean(tools), Inputs: input}
		attempt.ManualRewriteStart = start
		_, err = tx.NewUpdate().Model(attempt).Column("manual_rewrite_start").WherePK().Exec(ctx)
		return err
	})
	return start, err
}

func currentManualRewriteInputs(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) (PublicationInputs, bool, error) {
	if !validManualRewriteExecution(input) || attempt.IntentKind != input.IntentKind ||
		attempt.ExpectedGeneration == nil || *attempt.ExpectedGeneration != input.Rewrite.CurrentGeneration {
		return PublicationInputs{}, false, nil
	}
	var current TrackPublication
	if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).For("UPDATE").Scan(ctx); err != nil {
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
			!manualLyricsResultCurrent(ctx, tx, attempt.PositionID, *input.ManualLyrics, current) {
			return PublicationInputs{}, false, nil
		}
	} else if !manualCoverResultCurrent(ctx, tx, attempt.PositionID, *input.ManualCover) {
		return PublicationInputs{}, false, nil
	}
	if err := validatePublicationRewriteNamespace(ctx, tx, attempt, input.Rewrite.RelativePath); err != nil {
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

// RecordCurrentManualRewriteCandidate grants recovery authority only for the
// exact validated candidate, before the same-path replacement.
func (repository *SetupManagerRepository) RecordCurrentManualRewriteCandidate(ctx context.Context, guard PublicationDeliveryGuard, identity PublicationFileIdentity) error {
	if !validManualRewriteIdentity(&identity) {
		return errors.New("manual rewrite candidate identity is invalid")
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		attempt, _, _, live, err := lockAndValidatePublicationDeliveryWithEpoch(ctx, tx, guard, "record manual rewrite candidate", true)
		if err != nil {
			return err
		}
		if !live || attempt.Phase != "preparing" || attempt.ManualRewriteStart == nil || attempt.ManualRewriteStart.Candidate != nil {
			return ErrPublicationAdmissionConflict
		}
		start := attempt.ManualRewriteStart
		input, live, err := currentManualRewriteInputs(ctx, tx, attempt, start.Inputs)
		if err != nil || !live || !sameJSONValue(mustPublicationJSON(input), mustPublicationJSON(start.Inputs)) {
			return errors.Join(err, ErrPublicationAdmissionConflict)
		}
		start.Candidate = &identity
		_, err = tx.NewUpdate().Model(attempt).Column("manual_rewrite_start").WherePK().Exec(ctx)
		return err
	})
}
