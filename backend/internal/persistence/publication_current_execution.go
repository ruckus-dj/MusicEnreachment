package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"path/filepath"
	"reflect"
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
	var delivery *publicationDeliverySnapshot
	var snapshot *currentExecutionSnapshot
	diagnosticSaved := false
	returnFacts := publicationReturnDiagnostic
	err := repository.db.RunInTx(ctx, publicationStartSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		var err error
		delivery, err = readPublicationStartDelivery(ctx, tx, guard, "plan current publication execution")
		if err != nil {
			return err
		}
		if delivery == nil || delivery.Attempt.Phase != "preparing" || delivery.Operation.Stage != "preparing" ||
			delivery.Attempt.PreparedCandidate != nil || delivery.Attempt.CurrentFirstScope != nil {
			return ErrPublicationAdmissionConflict
		}
		snapshot, err = readCurrentExecutionSnapshot(ctx, tx, delivery, openedOutput, &returnFacts)
		return err
	})
	if err != nil {
		return nil, err
	}
	start := snapshot.start
	if snapshot.disposition == "" {
		start.Inputs.Tools, err = chooseTools(&snapshot.installation)
		if err != nil {
			return nil, err
		}
		if err := validatePublicationInstallation(&snapshot.installation, start.Inputs.Tools); err != nil {
			return nil, err
		}
		if snapshot.quality != nil {
			if checkMoveQuality == nil {
				return nil, ErrPublicationAdmissionConflict
			}
			quality := *snapshot.quality
			if err := checkMoveQuality(&quality.transform, quality.facts, quality.previous, quality.format); err != nil {
				return nil, err
			}
		}
		if err := start.Inputs.Validate(); err != nil {
			return nil, err
		}
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if snapshot.disposition == "" {
			if err := savePublicationStartReceipt(ctx, tx, delivery, "execution_start", &start); err != nil {
				return err
			}
		}
		if snapshot.disposition == "lyrics_unchanged" {
			// No install permit follows. Protect policy, authority and evidence
			// through settlement in the same lock order as checkInstallInputs.
			if err := lockLyricsRetryPolicy(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT p.id FROM release_track p
				JOIN track_publication c ON c.position_id=p.id
				WHERE p.id=? FOR SHARE OF p FOR UPDATE OF c`, delivery.Attempt.PositionID); err != nil {
				return err
			}
		}
		current, err := readCurrentExecutionSnapshot(ctx, tx, delivery, openedOutput, nil)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(snapshot, current) {
			return ErrPublicationAdmissionConflict
		}
		switch snapshot.disposition {
		case "returned", "unchanged":
			unchanged := snapshot.disposition == "unchanged"
			if err := finishUnpreparedProviderRefresh(ctx, tx, delivery, snapshot, unchanged); err != nil {
				return err
			}
			if !unchanged {
				diagnosticSaved, err = writePublicationReturnDiagnosticTx(ctx, tx, guard, returnFacts)
			}
			return err
		case "lyrics_unchanged":
			attempt := &delivery.Attempt
			if snapshot.lyrics != nil {
				result, err := tx.ExecContext(ctx, `UPDATE track_publication SET initial_lyrics=?::jsonb
					WHERE position_id=? AND epoch=? AND generation=?`,
					string(snapshot.lyrics), attempt.PositionID, attempt.Epoch, attempt.ExpectedGeneration)
				if err != nil {
					return err
				}
				if err := requireRowsAffected(result, 1, "record unchanged lyrics retry"); err != nil {
					return errors.Join(ErrPublicationAdmissionConflict, err)
				}
			}
			if err := finishPublicationStart(ctx, tx, delivery, snapshot.hold, snapshot.toolHold, "succeeded", "succeeded", nil); err != nil {
				return err
			}
			if err := releasePublicationStartNamespace(ctx, tx, attempt); err != nil {
				return err
			}
			return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
		case "lyrics":
			return requeueCurrentFirstLyrics(ctx, tx, delivery, client)
		}
		if err := pinPublicationStartTools(ctx, tx, guard.OperationID, snapshot.toolHold, start.Inputs.Tools); err != nil {
			return err
		}
		if err := checkPublicationStartTools(ctx, tx, start.OutputRoot, start.ToolsRoot, start.Inputs.Tools, snapshot.format); err != nil {
			return err
		}
		return checkPublicationStartDelivery(ctx, tx, delivery)
	})
	if err != nil {
		return nil, err
	}
	if diagnosticSaved {
		deliverydiagnostic.ReportCommittedFailure(ctx, returnFacts)
	}
	if snapshot.disposition != "" {
		return nil, nil
	}
	delivery.Attempt.ExecutionStart = &start
	return &delivery.Attempt, nil
}

type currentExecutionSnapshot struct {
	start        CurrentPublicationExecutionStart
	disposition  string
	format       string
	installation ToolInstallation
	quality      *currentMoveQuality
	hold         *PublicationSourceHold
	toolHold     uuid.UUID
	delta        json.RawMessage
	lyrics       json.RawMessage
}

type currentMoveQuality struct {
	transform publication.AudioTransformPlan
	facts     PersistedAudioFacts
	previous  TrackPublication
	format    publication.AudioPublicationFormat
}

func readCurrentExecutionSnapshot(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot, openedOutput string, facts *deliverydiagnostic.Facts) (*currentExecutionSnapshot, error) {
	attempt := delivery.Attempt
	input, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil {
		return nil, err
	}
	target, err := firstPublicationManifestFileNode(&attempt)
	if err != nil {
		return nil, err
	}
	var release, track uuid.UUID
	if err := tx.NewRaw(`SELECT release_id,track_id FROM release_track WHERE id=?`, attempt.PositionID).Scan(ctx, &release, &track); err != nil {
		return nil, err
	}
	output, tools, activeID, format, err := readPublicationStartSettings(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(output) || filepath.Clean(output) != filepath.Clean(openedOutput) {
		return nil, ErrPublicationAdmissionConflict
	}
	snapshot := &currentExecutionSnapshot{format: format}
	snapshot.hold, err = readPublicationHandoffHold(ctx, tx, delivery.guard)
	if err != nil {
		return nil, err
	}
	snapshot.toolHold, err = readPublicationStartToolHold(ctx, tx, attempt.OperationID)
	if err != nil {
		return nil, err
	}
	attempt.ExecutionStart = &snapshot.start
	snapshot.start = CurrentPublicationExecutionStart{
		Version: 1, OutputRoot: filepath.Clean(output), ToolsRoot: filepath.Clean(tools), ReleaseID: release,
	}
	if input.ProviderTags != nil {
		admittedTags := input.DesiredTags
		err := projectCurrentProviderTags(ctx, tx, &attempt, release, target.RelativePath, &input, &snapshot.delta)
		if refresh := input.ProviderTags.Refresh; refresh != nil {
			if err == nil {
				err = checkMetadataGuard(ctx, tx, attempt.Epoch, attempt.PositionID, release, input, false)
			}
			if refresh.MetadataRequestID != uuid.Nil && (errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, sql.ErrNoRows)) {
				err = errCurrentProviderRefreshPathChanged
			}
		}
		if errors.Is(err, errCurrentProviderRefreshPathChanged) {
			snapshot.disposition = "returned"
		} else if err != nil {
			return nil, err
		} else if input.ProviderTags.Refresh != nil && target.RelativePath == input.ProviderTags.Current.RelativePath &&
			sameJSONValue(mustPublicationJSON(input.DesiredTags), mustPublicationJSON(input.ProviderTags.Current.Tags)) {
			if err := checkPublicationRewriteNamespace(ctx, tx, &attempt, target.RelativePath); err != nil {
				return nil, err
			}
			snapshot.disposition = "unchanged"
		}
		if snapshot.disposition == "" && input.checkProviderLyrics() {
			// A refresh may have acquired a different title while the assets job ran.
			// Return it for planning against that delta instead of reusing the old key.
			if input.ProviderTags.Refresh != nil && !sameLyricsTags(admittedTags, input.DesiredTags) {
				if facts != nil && deliverydiagnostic.ReportInputDifference(ctx, "lyrics_tags", admittedTags != nil, input.DesiredTags != nil, true) {
					facts.Reason = "inputs_changed"
				}
				snapshot.disposition = "returned"
			} else {
				fresh, err := validateAutomaticLyricsRetryCurrentAuthority(ctx, tx, &attempt, input)
				if err != nil {
					return nil, err
				}
				if !fresh {
					snapshot.disposition = "lyrics"
				}
			}
		}
		if snapshot.disposition != "" {
			snapshot.start.Inputs = input
			return snapshot, nil
		}
	}
	id, err := uuid.Parse(activeID)
	if err != nil || !filepath.IsAbs(tools) {
		return nil, ErrPublicationAdmissionConflict
	}
	if err := tx.NewSelect().Model(&snapshot.installation).Where("id=?", id).Scan(ctx); err != nil {
		return nil, err
	}
	switch {
	case input.AutomaticLyricsRetry != nil:
		if target.RelativePath != input.Rewrite.RelativePath || snapshot.hold != nil ||
			delivery.Attempt.ExecutionStart != nil && delivery.Attempt.ExecutionStart.NativeResult != nil {
			return nil, ErrPublicationAdmissionConflict
		}
		current, err := readPublicationAssetCurrentInput(ctx, tx, &attempt, input)
		if err != nil {
			return nil, err
		}
		if !input.AutomaticLyricsRetry.matchesLookup(attempt.PreparedLyrics, current) ||
			attempt.PreparedLyrics.InputDigest != PublicationFirstLyricsInputDigest(current) {
			snapshot.disposition = "lyrics"
		} else if input.AutomaticLyricsRetry.unchanged(attempt.PreparedLyrics) {
			snapshot.disposition = "lyrics_unchanged"
			snapshot.lyrics = input.AutomaticLyricsRetry.unchangedEvidence(attempt.PreparedLyrics, current.priorLyrics)
		}
	case input.ProviderTags != nil:
	case input.AudioUpgrade != nil:
		if err := planCurrentAudioUpgrade(ctx, tx, &attempt, delivery.guard, track, target.RelativePath, publication.AudioPublicationFormat(format), &input); err != nil {
			return nil, err
		}
	default:
		member, err := readMatchingRecheckNamespaceMember(ctx, tx, attempt.OperationID)
		if err != nil {
			return nil, err
		}
		if member == nil || member.PredecessorPositionID == nil || *member.PredecessorPositionID == attempt.PositionID {
			return nil, ErrPublicationAdmissionConflict
		}
		snapshot.quality = new(currentMoveQuality)
		captureQuality := func(transform *publication.AudioTransformPlan, facts PersistedAudioFacts, previous TrackPublication, format publication.AudioPublicationFormat) error {
			*snapshot.quality = currentMoveQuality{transform: *transform, facts: facts, previous: previous, format: format}
			return nil
		}
		err = planCurrentMatchingMove(ctx, tx, &attempt, delivery.guard, member, release, target.RelativePath, publication.AudioPublicationFormat(format), &input, captureQuality)
		if errors.Is(err, ErrCurrentFirstPublicationLyricsNeedPreparation) {
			snapshot.disposition = "lyrics"
		} else if err != nil {
			return nil, err
		}
	}
	if err := checkPublicationTargetNamespace(ctx, tx, &attempt, target.CanonicalKey, target.RelativePath); err != nil {
		return nil, err
	}
	snapshot.start.Inputs = input
	return snapshot, nil
}

func finishUnpreparedProviderRefresh(ctx context.Context, tx bun.Tx, delivery *publicationDeliverySnapshot, snapshot *currentExecutionSnapshot, unchanged bool) error {
	attempt := &delivery.Attempt
	if attempt.PreparedCandidate != nil || attempt.ExecutionStart != nil && attempt.ExecutionStart.NativeResult != nil {
		return ErrPublicationAdmissionConflict
	}
	state, stage := "succeeded", "succeeded"
	var safeError any
	if !unchanged {
		state, stage = "failed", CurrentFirstPublicationReturnedStage
		safeError = "The publication path changed before preparation. No publication was installed."
		if snapshot.start.Inputs.ProviderTags.localReview() {
			safeError = "Local review inputs changed before preparation. No publication was installed."
		}
	}
	if err := finishPublicationStart(ctx, tx, delivery, snapshot.hold, snapshot.toolHold, state, stage, safeError); err != nil {
		return err
	}
	if unchanged && !snapshot.start.Inputs.ProviderTags.localReview() {
		refresh := snapshot.start.Inputs.ProviderTags.Refresh
		if _, err := tx.ExecContext(ctx, `DELETE FROM publication_reconciliation_dirty_scope
			WHERE output_epoch=? AND position_id=? AND scope=? AND provider_delta=?::jsonb AND generation<=?`,
			attempt.Epoch, attempt.PositionID, musicbrainzMetadataReconciliationScope, string(snapshot.delta), refresh.ObservedGeneration); err != nil {
			return err
		}
	}
	if err := releasePublicationStartNamespace(ctx, tx, attempt); err != nil {
		return err
	}
	return NotifyPublicationReconciliationPosition(ctx, tx, attempt.Epoch, attempt.PositionID)
}

func projectCurrentProviderTags(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, release uuid.UUID, target string, input *PublicationInputs, observedDelta *json.RawMessage) error {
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
	if provider.localReview() {
		if target != provider.Refresh.TargetRelativePath {
			return ErrPublicationAdmissionConflict
		}
		err := checkLocalReviewAuthority(ctx, tx, release, attempt.PositionID, attempt.Epoch, *input, false)
		if errors.Is(err, ErrPublicationAdmissionConflict) {
			return errCurrentProviderRefreshPathChanged
		}
		return err
	}
	var snapshot *PublicationProviderTagContext
	if err := readPublicationProviderTagContextForPositionTx(ctx, tx, release, attempt.PositionID,
		provider.Endpoint, provider.ConfigurationIdentity, &snapshot); err != nil {
		return err
	}
	if snapshot == nil || snapshot.Source.ID != provider.ProviderSourceID ||
		provider.MetadataSource != (PublicationMetadataSource{}) && provider.MetadataSource != snapshot.MetadataSource() {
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
		var blocked bool
		if err := tx.NewRaw(`SELECT `+activeAlbumReviewSQL+` FROM local_release album WHERE album.id=?`, release).Scan(ctx, &blocked); err != nil {
			return err
		}
		if blocked {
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
		if observedDelta != nil {
			*observedDelta = raw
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
		projection, err := BuildMusicBrainzReconciliationProjection(*snapshot, provider.Current.Tags, delta.CatalogSwitch)
		if err != nil {
			return err
		}
		provider.Patch = currentProviderRefreshPatch(delta, projection.Tags, provider.Current.Tags, protection.Keys)
		refresh.GenreArtistDigest, err = snapshot.RefreshGenreArtistDigest(provider.Patch)
		if err != nil {
			return err
		}
		provider.Notices = projection.Notices
		refresh.CatalogSwitch = delta.CatalogSwitch
		refresh.DeltaDigest, refresh.ObservedGeneration = digest, generation
	}
	provider.ProtectedKeys = protection.Keys
	provider.AuthorityRevision = snapshot.Digest
	if refresh != nil && refresh.MetadataRequestID != uuid.Nil {
		provider.AuthorityRevision = snapshot.ProjectionDigest
	}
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
	if err := tx.NewSelect().Model(&hold).Where("operation_id=?", attempt.OperationID).Scan(ctx); err != nil {
		return err
	}
	if input.Audio == nil || hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID ||
		hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(hold, *input.Audio) {
		return ErrPublicationAdmissionConflict
	}
	if err := checkApprovedPublicationSourceAssociation(ctx, tx, attempt.PositionID, *input.Audio); err != nil {
		return err
	}
	current, err := checkPreparedPublicationSourceTx(ctx, tx, guard, input, hold, false)
	if !current {
		return errors.Join(err, ErrPublicationAdmissionConflict)
	}
	return err
}

func checkApprovedPublicationSourceAssociation(ctx context.Context, tx bun.Tx, position uuid.UUID, audio PublicationAudioInput) error {
	if audio.ApprovedAssociationID == nil {
		return nil
	}
	var selected uuid.UUID
	err := tx.NewRaw(`SELECT a.id FROM release_track p JOIN track_source a ON a.track_id=p.track_id
		WHERE p.id=? AND a.id=? AND a.media_variant_id=? AND a.selected AND a.compatible`,
		position, *audio.ApprovedAssociationID, audio.MediaVariantID).Scan(ctx, &selected)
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
	previous, witness, err := checkMatchingRecheckMovedCurrent(ctx, tx, member, publicationCurrentMatchesWitness, false)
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
