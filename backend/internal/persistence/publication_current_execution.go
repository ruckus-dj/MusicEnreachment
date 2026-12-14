package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// CurrentPublicationExecutionStart records the plan actually used by a worker,
// independently of the admitted source, predecessor, and target.
type CurrentPublicationExecutionStart struct {
	Version      int                           `json:"version"`
	OutputRoot   string                        `json:"output_root"`
	ToolsRoot    string                        `json:"tools_root"`
	Inputs       PublicationInputs             `json:"inputs"`
	ReleaseID    uuid.UUID                     `json:"release_id"`
	Cover        *currentFirstPublicationCover `json:"cover,omitempty"`
	NativeResult *PublicationResult            `json:"native_result,omitempty"`
}

type CurrentPublicationMoveQualityCheck func(*publication.AudioTransformPlan, PersistedAudioFacts,
	TrackPublication, publication.AudioPublicationFormat) error

var errCurrentProviderRefreshPathChanged = errors.New("publication refresh needs a different path reservation")

// StartCurrentPublicationExecution projects the approved command from a
// coherent live snapshot. Callers must inspect possible earlier native work
// before invoking it; a prepared receipt keeps the plan that built it.
func (repository *SetupManagerRepository) StartCurrentPublicationExecution(ctx context.Context, guard PublicationDeliveryGuard,
	openedOutput string, chooseTools ManualRewriteToolSelector, checkMoveQuality CurrentPublicationMoveQualityCheck, client RiverInserter,
) (*TrackPublicationAttempt, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return nil, err
	}
	if chooseTools == nil {
		return nil, ErrPublicationAdmissionConflict
	}
	var result *TrackPublicationAttempt
	diagnosticSaved := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		if err := lockToolsMoveReaders(ctx, tx); err != nil {
			return err
		}
		if err := lockPackageSelections(ctx, tx, []string{"ffmpeg"}); err != nil {
			return err
		}
		attempt, op, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "plan current publication execution")
		if err != nil {
			return err
		}
		if !live || attempt.Phase != "preparing" || op.Stage != "preparing" ||
			attempt.PreparedCandidate != nil || attempt.CurrentFirstScope != nil {
			return ErrPublicationAdmissionConflict
		}
		input, err := DecodePublicationInputs(attempt.FrozenInputs)
		if err != nil {
			return err
		}
		target, err := firstPublicationManifestFileNode(attempt)
		if err != nil {
			return err
		}
		var release, track uuid.UUID
		if err := tx.NewRaw(`SELECT release_id,track_id FROM release_track WHERE id=?`, attempt.PositionID).Scan(ctx, &release, &track); err != nil {
			return err
		}
		var output, tools, activeID, format string
		if err := tx.NewRaw(`SELECT
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='output_directory'),''),
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='tools_directory'),''),
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='active_ffmpeg_installation_id'),''),
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='publication_format'),'')`).
			Scan(ctx, &output, &tools, &activeID, &format); err != nil {
			return err
		}
		if !filepath.IsAbs(output) || filepath.Clean(output) != filepath.Clean(openedOutput) {
			return ErrPublicationAdmissionConflict
		}
		if input.ProviderTags != nil {
			err := planCurrentProviderTags(ctx, tx, attempt, release, target.RelativePath, &input)
			if errors.Is(err, errCurrentProviderRefreshPathChanged) {
				// This delivery has not installed anything. Release only its
				// reservation and let reconciliation plan the new canonical path.
				diagnosticSaved, err = writePublicationReturnDiagnosticTx(ctx, tx, guard)
				if err != nil {
					return err
				}
				return finishUnpreparedProviderRefresh(ctx, tx, attempt, false)
			}
			if err != nil {
				return err
			}
			if refresh := input.ProviderTags.Refresh; refresh != nil && target.RelativePath == input.ProviderTags.Current.RelativePath &&
				sameJSONValue(mustPublicationJSON(input.DesiredTags), mustPublicationJSON(input.ProviderTags.Current.Tags)) {
				return completeUnchangedProviderRefresh(ctx, tx, attempt, input)
			}
		}
		id, err := uuid.Parse(activeID)
		if err != nil || !filepath.IsAbs(tools) {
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
		if err := validatePublicationInstallation(&installation, input.Tools); err != nil {
			return err
		}
		attempt.ExecutionStart = &CurrentPublicationExecutionStart{
			Version: 1, OutputRoot: filepath.Clean(output), ToolsRoot: filepath.Clean(tools), ReleaseID: release,
		}
		switch {
		case input.ProviderTags != nil:
			// Provider tags were projected before selecting native tools so
			// that a no-op does not require an active installation.
		case input.AudioUpgrade != nil:
			if err := planCurrentAudioUpgrade(ctx, tx, attempt, guard, track, target.RelativePath, publication.AudioPublicationFormat(format), &input); err != nil {
				return err
			}
		default:
			member, err := lockPublicationMatchingRecheckMemberTx(ctx, tx, attempt)
			if err != nil {
				return err
			}
			if member == nil || member.PredecessorPositionID == nil || *member.PredecessorPositionID == attempt.PositionID || checkMoveQuality == nil {
				return ErrPublicationAdmissionConflict
			}
			if err := planCurrentMatchingMove(ctx, tx, attempt, guard, member, release, target.RelativePath, publication.AudioPublicationFormat(format), &input, checkMoveQuality); err != nil {
				if errors.Is(err, ErrCurrentFirstPublicationLyricsNeedPreparation) {
					return requeueCurrentFirstLyrics(ctx, tx, attempt, op, guard, client)
				}
				return err
			}
		}
		if err := input.Validate(); err != nil {
			return err
		}
		if err := pinCurrentPublicationTools(ctx, tx, attempt.OperationID, input.Tools); err != nil {
			return err
		}
		attempt.ExecutionStart.Inputs = input
		if err := updatePublicationAttemptWithoutInstall(ctx, tx, attempt, "execution_start"); err != nil {
			return err
		}
		result = attempt
		return nil
	})
	if err == nil && diagnosticSaved {
		deliverydiagnostic.ReportCommittedFailure(ctx, publicationReturnDiagnostic)
	}
	return result, err
}

// A refresh whose latest same-path projection is already CURRENT requires no
// filesystem mutation. Retire only that refresh, leaving newer or unrelated
// reconciliation scopes pending.
func completeUnchangedProviderRefresh(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) error {
	if err := validatePublicationRewriteNamespace(ctx, tx, attempt, input.ProviderTags.Current.RelativePath); err != nil {
		return err
	}
	found, err := lockPublicationReconciliationRequest(ctx, tx, attempt.Epoch, attempt.PositionID)
	if err != nil || !found {
		return errors.Join(err, ErrPublicationAdmissionConflict)
	}
	if err := settleMusicBrainzPublicationDeltaTx(ctx, tx, attempt.Epoch, attempt.PositionID, input.ProviderTags); err != nil {
		return err
	}
	return finishUnpreparedProviderRefresh(ctx, tx, attempt, true)
}

func finishUnpreparedProviderRefresh(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, unchanged bool) error {
	if attempt.PreparedCandidate != nil || attempt.ExecutionStart != nil && attempt.ExecutionStart.NativeResult != nil {
		return ErrPublicationAdmissionConflict
	}
	for _, query := range []string{
		`DELETE FROM publication_execution_claim WHERE operation_id=?`,
		`DELETE FROM operation_tool_read_hold WHERE operation_id=?`,
		releasePublicationAttemptSQL,
	} {
		if _, err := tx.ExecContext(ctx, query, attempt.OperationID); err != nil {
			return err
		}
	}
	if err := releaseUninstalledPublicationNamespaceTx(ctx, tx, attempt); err != nil {
		return err
	}
	state, stage := "succeeded", "succeeded"
	var safeError any
	if !unchanged {
		state, stage = "failed", CurrentFirstPublicationReturnedStage
		safeError = "The publication path changed before preparation. No publication was installed."
	}
	if _, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state=?, stage=?, safe_error=?, finished_at=now(),
		updated_at=now(), tools_read_required=false WHERE id=?`), state, stage, safeError, attempt.OperationID); err != nil {
		return err
	}
	if err := validatePublicationOperationOwnership(ctx, tx, attempt.OperationID); err != nil {
		return err
	}
	if err := validateSourceAnalysisOwnership(ctx, tx, attempt.OperationID); err != nil {
		return err
	}
	return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
}

// RecordCurrentPublicationNativeResult records the validated bytes and their
// output projection before a sequential install. It does not grant filesystem
// authority; the guarded installer still verifies the plan and predecessor.
func (repository *SetupManagerRepository) RecordCurrentPublicationNativeResult(ctx context.Context, guard PublicationDeliveryGuard,
	input PublicationInputs, result PublicationResult,
) error {
	identity := result.InstalledOwnership.Identity
	if !validPublicationStageObservation(result.Observation) || !validInstalledPublicationOwnership(result.InstalledOwnership) ||
		!sameOptionalInt64(result.Observation.Ownership.ExpectedSize, identity.SizeBytes) ||
		!sameOptionalInt64(result.Observation.Ownership.ExpectedMTime, identity.MTime) ||
		result.Observation.PayloadSHA256 != identity.SHA256 || result.RecordedNativeRecovery || result.PreparedCandidateRecovery {
		return ErrPublicationAdmissionConflict
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		attempt, _, _, live, err := lockAndValidatePublicationDelivery(ctx, tx, guard, "record publication candidate result")
		if err != nil {
			return err
		}
		if !live || attempt.ExecutionStart == nil || attempt.PreparedCandidate != nil ||
			attempt.ExecutionStart.NativeResult != nil || !publicationResultPathMatches(attempt.NamespaceManifest, result.Observation.RelativePath) ||
			!sameJSONValue(mustPublicationJSON(attempt.ExecutionStart.Inputs), mustPublicationJSON(input)) {
			return ErrPublicationAdmissionConflict
		}
		attempt.ExecutionStart.NativeResult = &result
		err = updatePublicationAttemptWithoutInstall(ctx, tx, attempt, "execution_start")
		return err
	})
}

func planCurrentProviderTags(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, release uuid.UUID, target string, input *PublicationInputs) error {
	provider := input.ProviderTags
	var current TrackPublication
	if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
		return err
	}
	if !providerTagCurrent(current, *input, attempt.Epoch) {
		return ErrPublicationAdmissionConflict
	}
	if receipt, err := validateMatchingRecheckProviderTagAuthority(ctx, tx, attempt, release, *input, *input, &current, true); receipt || err != nil {
		if err == nil && target != provider.Current.RelativePath {
			return ErrPublicationAdmissionConflict
		}
		return err
	}
	var snapshot *PublicationProviderTagContext
	if err := readPublicationProviderTagContextForPositionTx(ctx, tx, release, attempt.PositionID,
		provider.Endpoint, provider.ConfigurationIdentity, false, &snapshot); err != nil {
		return err
	}
	if snapshot == nil || snapshot.Source.ID != provider.ProviderSourceID {
		return ErrPublicationAdmissionConflict
	}
	snapshot.OutputContainer = provider.Current.AudioFacts.Container
	protection, err := BuildPublicationProviderTagProtection(snapshot)
	if err != nil {
		return err
	}
	refresh := provider.Refresh
	if refresh == nil {
		if target != provider.Current.RelativePath ||
			provider.ReleaseKey != "" && provider.ReleaseKey != snapshot.Release.ProviderKey ||
			provider.TrackKey != "" && provider.TrackKey != snapshot.Position.ID.String() ||
			provider.ReleaseKey == "" && provider.AuthorityRevision != snapshot.Digest {
			return ErrPublicationAdmissionConflict
		}
		projection, err := BuildPublicationProviderCanonicalTagProjection(*snapshot)
		if err != nil {
			return err
		}
		provider.Patch, provider.Notices = projection.Tags, projection.Notices
	} else {
		if target != refresh.TargetRelativePath || refresh.ReleaseKey != snapshot.Release.ProviderKey ||
			refresh.TrackKey != snapshot.Position.ID.String() {
			return ErrPublicationAdmissionConflict
		}
		var delta PublicationMusicBrainzDelta
		var raw json.RawMessage
		var generation int64
		if err := tx.NewRaw(`SELECT scope.provider_delta,r.requested_generation
			FROM publication_reconciliation_dirty_scope scope
			JOIN publication_reconciliation_request r USING (output_epoch,position_id)
			WHERE scope.output_epoch=? AND scope.position_id=? AND scope.scope=?`,
			attempt.Epoch, attempt.PositionID, musicbrainzMetadataReconciliationScope).Scan(ctx, &raw, &generation); err != nil {
			return err
		}
		if json.Unmarshal(raw, &delta) != nil || !sameMusicBrainzDeltaAuthority(delta, provider.ProviderSourceID, provider.Endpoint,
			provider.ConfigurationIdentity, refresh.ReleaseKey, refresh.TrackKey) {
			return ErrPublicationAdmissionConflict
		}
		// A new projection may change tags, not the already reserved target.
		// An unrelated path request must be replanned by reconciliation.
		digest := delta.Digest()
		if !currentProviderRefreshKeepsReservation(current.RelativePath, target, refresh, delta, digest) {
			if generation > refresh.ObservedGeneration && digest != refresh.DeltaDigest {
				return errCurrentProviderRefreshPathChanged
			}
			return ErrPublicationAdmissionConflict
		}
		projection, err := BuildMusicBrainzRefreshTagProjection(*snapshot)
		if err != nil {
			return err
		}
		provider.Patch = currentProviderRefreshPatch(delta, projection.Tags, provider.Current.Tags, protection.Keys)
		provider.Notices = projection.Notices
		refresh.DeltaDigest, refresh.ObservedGeneration = digest, generation
	}
	provider.ProtectedKeys = protection.Keys
	provider.AuthorityRevision = snapshot.Digest
	input.DesiredTags, err = publication.ApplyProviderTagPatch(provider.Current.Tags, provider.Patch, provider.ProtectedKeys)
	return err
}

func currentProviderRefreshKeepsReservation(current, target string, refresh *PublicationProviderTagRefresh, delta PublicationMusicBrainzDelta, digest string) bool {
	pathUnchanged := maps.Equal(delta.BeforePathTokens, delta.AfterPathTokens)
	if target == current {
		return pathUnchanged || digest == refresh.DeltaDigest
	}
	return !pathUnchanged && refresh.PathTemplate == delta.PathTemplate && maps.Equal(refresh.AfterPathTokens, delta.AfterPathTokens)
}

func currentProviderRefreshPatch(delta PublicationMusicBrainzDelta, live, current map[string][]string, protected []string) map[string][]string {
	patch := make(map[string][]string)
	for key, after := range delta.AfterTags {
		value, found := live[key]
		if before, existed := delta.BeforeTags[key]; existed && slices.Equal(before, after) ||
			!found || !slices.Equal(value, after) || slices.Equal(current[key], after) ||
			slices.Contains(protected, key) || slices.Contains(protected, "MUSICBRAINZ_PERFORMERID") && isMusicBrainzPerformerTag(key) {
			continue
		}
		patch[key] = append([]string{}, value...)
	}
	return patch
}

func planCurrentAudioUpgrade(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard,
	track uuid.UUID, target string, format publication.AudioPublicationFormat, input *PublicationInputs,
) error {
	var current TrackPublication
	if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
		return err
	}
	var authority PositionSourceAuthority
	if err := tx.NewSelect().Model(&authority).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
		return err
	}
	if !audioUpgradeCurrent(current, authority, *input, attempt.Epoch) {
		return ErrPublicationAdmissionConflict
	}
	var sources []FirstPublicationSource
	var associations []PublicationSourceAssociation
	var blockers []string
	if err := readFirstPublicationSources(ctx, tx, track, &sources, &associations, &blockers, nil); err != nil {
		return err
	}
	receipt := publicationReceiptTrackSourceID(*input)
	association := receipt
	if association == nil {
		association = input.Audio.ApprovedAssociationID
	}
	source, err := currentExecutionSource(sources, *input.Audio, association)
	if err != nil {
		return err
	}
	if receipt == nil && !source.Selected {
		return ErrPublicationAdmissionConflict
	}
	source.Input.ApprovedAssociationID = input.Audio.ApprovedAssociationID
	plan, err := publication.PlanAudioTransform(format, source.Quality.AudioSourceFacts())
	if err != nil || strings.TrimSuffix(current.RelativePath, path.Ext(current.RelativePath))+"."+plan.Extension != target {
		return ErrPublicationAdmissionConflict
	}
	if input.AudioUpgrade.ReceiptTrackSourceID != nil {
		better, err := ReceiptAudioUpgradeStrictlyBetter(source.Quality, input.AudioUpgrade.Current.AudioFacts, format)
		if err != nil || !better {
			return errors.Join(err, ErrPublicationAdmissionConflict)
		}
	}
	var sourceTags map[string][]string
	if source.Input.AnalysedMetadata != nil {
		sourceTags = source.Input.AnalysedMetadata.Tags
	}
	input.Audio, input.Format = &source.Input, format
	input.DesiredTags = publication.ProjectAudioUpgradeTags(input.AudioUpgrade.Current.Tags, sourceTags, plan.Action)
	return validateCurrentExecutionSource(ctx, tx, attempt, guard, *input)
}

func currentExecutionSource(sources []FirstPublicationSource, admitted PublicationAudioInput, receipt *uuid.UUID) (FirstPublicationSource, error) {
	for _, source := range sources {
		if publicationSourceMatchesInput(source.Selection, admitted) &&
			source.Input.AudioFacts.StreamIndex == admitted.AudioFacts.StreamIndex &&
			(receipt == nil && source.Selected || receipt != nil && source.AssociationID == *receipt) {
			return source, nil
		}
	}
	return FirstPublicationSource{}, ErrPublicationAdmissionConflict
}

func validateCurrentExecutionSource(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt,
	guard PublicationDeliveryGuard, input PublicationInputs,
) error {
	var hold PublicationSourceHold
	if err := tx.NewSelect().Model(&hold).Where("operation_id=?", attempt.OperationID).For("UPDATE").Scan(ctx); err != nil {
		return err
	}
	if input.Audio == nil || hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID ||
		hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(hold, *input.Audio) {
		return ErrPublicationAdmissionConflict
	}
	if err := lockApprovedPublicationSourceAssociation(ctx, tx, attempt.PositionID, *input.Audio); err != nil {
		return err
	}
	current, err := checkPreparedPublicationSourceTx(ctx, tx, guard, input, hold, false)
	if !current {
		return errors.Join(err, ErrPublicationAdmissionConflict)
	}
	return err
}

func lockApprovedPublicationSourceAssociation(ctx context.Context, tx bun.Tx, position uuid.UUID, audio PublicationAudioInput) error {
	if audio.ApprovedAssociationID == nil {
		return nil
	}
	var selected uuid.UUID
	err := tx.NewRaw(`SELECT a.id FROM release_track p JOIN track_source a ON a.track_id=p.track_id
		WHERE p.id=? AND a.id=? AND a.media_variant_id=? AND a.selected AND a.compatible
		FOR SHARE OF a`, position, *audio.ApprovedAssociationID, audio.MediaVariantID).Scan(ctx, &selected)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	return err
}

func planCurrentMatchingMove(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard,
	member *publicationMatchingRecheckMember, release uuid.UUID, target string, format publication.AudioPublicationFormat,
	input *PublicationInputs, checkQuality CurrentPublicationMoveQualityCheck,
) error {
	if !matchingRecheckMoveContract(attempt, *input, member) || format != input.Format || member.CommittedAt != nil ||
		member.PositionID != attempt.PositionID || member.OutputEpoch != attempt.Epoch || member.CandidateGeneration != attempt.CandidateGeneration {
		return ErrPublicationAdmissionConflict
	}
	previous, witness, err := lockMatchingRecheckMovedCurrentTx(ctx, tx, member)
	if err != nil {
		return err
	}
	if err := validateMatchingRecheckMoveProtection(ctx, tx, release, attempt.PositionID, witness); err != nil {
		return err
	}
	// A later provider binding neither changes the admitted tags nor grants a
	// different source. Revalidate the exact source, including its probe facts.
	if err := validateCurrentExecutionSource(ctx, tx, attempt, guard, *input); err != nil {
		return err
	}
	plan, err := publication.PlanAudioTransform(format, input.Audio.AudioFacts.AudioSourceFacts())
	if err != nil || path.Ext(target) != "."+plan.Extension || member.SamePath != (target == previous.RelativePath) {
		return ErrPublicationAdmissionConflict
	}
	if err := checkQuality(&plan, input.Audio.AudioFacts, previous, format); err != nil {
		return err
	}
	if input.InitialLyrics != nil {
		currentLyrics, err := readPublicationAssetCurrentInput(ctx, tx, attempt, *input)
		if err != nil {
			return err
		}
		if attempt.PreparedLyrics == nil || attempt.PreparedLyrics.InputDigest != PublicationFirstLyricsInputDigest(currentLyrics) {
			return ErrCurrentFirstPublicationLyricsNeedPreparation
		}
		input.InitialLyrics = currentLyrics.InitialLyrics
	}
	summary, err := readEffectiveReleaseCoverSummary(ctx, tx, release)
	if err != nil {
		return err
	}
	cover, err := readEffectiveReleaseCoverInput(ctx, tx, release, summary)
	if err != nil {
		return err
	}
	cover.OperationID, cover.PositionID = attempt.OperationID, attempt.PositionID
	if err := validateAttemptCoverInput(cover); err != nil {
		return err
	}
	binding := currentFirstCoverBinding(cover)
	attempt.ExecutionStart.Cover = &binding
	return nil
}
