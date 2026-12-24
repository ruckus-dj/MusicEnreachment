package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Preserve the original cause (including manual protection and SQL state)
// while identifying which check failed before the savepoint was rolled back.
func currentApplyCheck(check string, err error) error {
	var detail *matchingDiagnosticConflict
	if !errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingManualProtection) ||
		errors.Is(err, ErrMatchingTargetNeedsRefresh) || errors.As(err, &detail) {
		return err
	}
	return errors.Join(matchConflict(check), err)
}

// applyArtistCurrentEvaluationTx materializes the decision against the facts
// at apply time, not the values or provider evidence observed by calculation.
// The caller holds the output admission and exact source mutation fences.
func (repository *IncomingMatchCandidateRepository) applyArtistCurrentEvaluationTx(ctx context.Context, tx bun.Tx, observed IncomingMatchEvaluationHeader) error {
	selected, _, err := currentAutomaticApplyDecision(observed)
	if err != nil {
		return currentApplyCheck("apply_decision", err)
	}
	input, err := readCurrentArtistCalculationInputTx(ctx, tx, observed.GroupID, []string{selected.SelectedRelease.ProviderReleaseKey})
	switch {
	case errors.Is(err, ErrMatchingCanonicalGraphUnavailable), errors.Is(err, ErrMatchingRecordingCardsUnavailable),
		errors.Is(err, ErrMatchingTargetNeedsRefresh), errors.Is(err, ErrIncomingMatchingTargetInactive):
		return currentApplyCheck("apply_live_inputs", fmt.Errorf("read current artist apply inputs: %w: %w", ErrIncomingMatchConflict, err))
	case err != nil:
		return currentApplyCheck("apply_live_inputs", err)
	}

	header, err := lockCurrentArtistEvaluationHeader(ctx, tx, observed.GroupID, observed.EvaluationRevision)
	if err != nil {
		return currentApplyCheck("apply_locked_evaluation_revision", err)
	}
	decision, fullEdition, err := currentAutomaticApplyDecision(header)
	if err != nil {
		return currentApplyCheck("apply_locked_decision", err)
	}
	if header.ResultKind != observed.ResultKind || *decision.SelectedRelease != *selected.SelectedRelease || header.TargetRunID != observed.TargetRunID ||
		header.ProviderID != input.Projection.Source.ProviderID ||
		len(input.Projection.Releases) != 1 || len(input.Materializations) != 1 {
		return matchConflict("apply_selected_release")
	}
	if header.ResultKind == MatchingFallbackCurrentResultKind && !fallbackDecisionFitsCurrentRelease(decision, fullEdition, input.Projection.Releases[0]) {
		return matchConflict("apply_fallback_tracklist")
	}
	var evaluated []uuid.UUID
	if err := tx.NewRaw(`SELECT file_member_id FROM incoming_match_evaluation_member WHERE group_id=? ORDER BY file_member_id`, header.GroupID).Scan(ctx, &evaluated); err != nil {
		return fmt.Errorf("read current artist evaluated members: %w", err)
	}
	plan, err := planCurrentArtistApply(input, evaluated, decision)
	if err != nil {
		return currentApplyCheck("apply_assignment_plan", err)
	}
	bindings := make(matchingBindingChanges)
	positions, err := materializeCurrentArtistApply(ctx, tx, repository.riverInserter, plan, DecisionOriginMatching, input.Witness.EffectiveGraphSHA256, bindings)
	if err != nil {
		return currentApplyCheck("apply_catalog_materialization", err)
	}
	if err := persistMatchingLeftoverGroup(ctx, tx, header.GroupID, header.EvaluationRevision, plan.omitted, plan.leftoverLocations); err != nil {
		return currentApplyCheck("apply_leftover_group", err)
	}
	if err := requestMatchingApplyPublicationReconciliation(ctx, tx, header.TargetRunID, positions); err != nil {
		return currentApplyCheck("apply_publication", err)
	}
	return currentApplyCheck("apply_bindings", bindings.request(ctx, tx, positions))
}

// Lock order matches the publisher: the live target/authority and provider
// projection locks precede the evaluation lock. Keep all through writes.
func lockCurrentArtistEvaluationHeader(ctx context.Context, tx bun.Tx, groupID uuid.UUID, revision string) (IncomingMatchEvaluationHeader, error) {
	var empty IncomingMatchEvaluationHeader
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+groupID.String()); err != nil {
		return empty, fmt.Errorf("lock current artist evaluation: %w", err)
	}
	var lockedRevision string
	if err := tx.NewRaw(`SELECT evaluation_revision FROM incoming_match_evaluation WHERE group_id=? FOR UPDATE`, groupID).Scan(ctx, &lockedRevision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return empty, ErrIncomingMatchConflict
		}
		return empty, fmt.Errorf("read locked current artist evaluation: %w", err)
	}
	if lockedRevision != revision {
		return empty, ErrIncomingMatchConflict
	}
	return readIncomingMatchEvaluationHeader(ctx, tx, groupID)
}

func currentAutomaticApplyDecision(header IncomingMatchEvaluationHeader) (persistedMatchingDecision, bool, error) {
	if header.EvaluationRevision == "" || header.MatchingAuthorityMode != "automatic" || header.TargetRunID == uuid.Nil {
		return persistedMatchingDecision{}, false, ErrIncomingMatchConflict
	}
	reviewOnly, err := matchingProviderRefreshReviewOnly(header.EvaluationEvidence)
	if err != nil {
		return persistedMatchingDecision{}, false, err
	}
	if reviewOnly {
		return persistedMatchingDecision{}, false, ErrIncomingMatchConflict
	}
	if err := rejectManualOnlyMatchingEvaluation(header.EvaluationEvidence); err != nil {
		return persistedMatchingDecision{}, false, err
	}
	if header.ResultKind == MatchingFallbackCurrentResultKind {
		return currentFallbackSelectedDecision(header)
	}
	if header.ResultKind != MatchingArtistCurrentResultKind || header.CurrentArtistInput == nil {
		return persistedMatchingDecision{}, false, ErrIncomingMatchConflict
	}
	decision, err := decodePersistedMatchingDecision(header.EvaluationEvidence)
	if err != nil {
		return decision, false, fmt.Errorf("read current artist decision: %w: %w", ErrIncomingMatchConflict, err)
	}
	if _, inScope := slices.BinarySearch(header.CurrentArtistInput.ReleaseIDs, decision.SelectedRelease.ProviderReleaseKey); !inScope ||
		decision.GroupID != header.GroupID || decision.PolicyVersion != header.PolicyVersion {
		return decision, false, ErrIncomingMatchConflict
	}
	return decision, false, nil
}

type currentArtistApplyPlan struct {
	source            ProviderSource
	release           FrozenSelectedRelease
	assignments       []currentArtistApplyAssignment
	omitted           []uuid.UUID
	leftoverLocations []IncomingGroupingMemberLocation
}

type currentArtistApplyAssignment struct {
	track       FrozenRecordingTrack
	recordingID uuid.UUID
	sources     map[uuid.UUID]uuid.UUID // media variant -> current successful metadata result
}

func planCurrentArtistApply(input CurrentArtistCalculationInput, evaluated []uuid.UUID, decision persistedMatchingDecision) (currentArtistApplyPlan, error) {
	var plan currentArtistApplyPlan
	materialization, release := input.Materializations[0], input.Projection.Releases[0]
	if materialization.Release.ID != decision.SelectedRelease.ProviderReleaseID ||
		materialization.Release.ProviderKey != decision.SelectedRelease.ProviderReleaseKey ||
		release.ID != materialization.Release.ID || release.ProviderKey != materialization.Release.ProviderKey {
		return plan, ErrIncomingMatchConflict
	}
	plan.source, plan.release = input.Projection.Source, materialization.Release
	tracks := make(map[uuid.UUID]FrozenRecordingTrack, len(materialization.Tracks))
	for _, track := range materialization.Tracks {
		tracks[track.ProviderTrackID] = track
	}
	active := make(map[uuid.UUID]map[uuid.UUID]uuid.UUID, len(evaluated))
	for _, capture := range input.Captures {
		if capture.MediaVariantID == nil || *capture.MediaVariantID == uuid.Nil || capture.CaptureAnalysisID == nil || *capture.CaptureAnalysisID == uuid.Nil {
			return plan, ErrIncomingMatchConflict
		}
		if active[capture.VariantID] == nil {
			active[capture.VariantID] = make(map[uuid.UUID]uuid.UUID)
		}
		sources := active[capture.VariantID]
		if result, exists := sources[*capture.MediaVariantID]; exists && result != *capture.CaptureAnalysisID {
			return plan, ErrIncomingMatchConflict
		}
		sources[*capture.MediaVariantID] = *capture.CaptureAnalysisID
	}
	if len(active) != len(evaluated) {
		return plan, ErrIncomingMatchConflict
	}
	for _, id := range evaluated {
		if len(active[id]) == 0 {
			return plan, ErrIncomingMatchConflict
		}
	}
	locations := make(map[uuid.UUID][]IncomingGroupingMemberLocation, len(evaluated))
	for _, location := range input.Locations {
		locations[location.VariantID] = append(locations[location.VariantID], location)
	}
	type folderTrack struct {
		root   uuid.UUID
		folder string
		track  uuid.UUID
	}
	folderOwners := make(map[folderTrack]uuid.UUID)
	variantTracks := make(map[uuid.UUID]uuid.UUID)
	for _, assignment := range decision.Assignments {
		track, exists := tracks[assignment.ProviderTrackID]
		sources := active[assignment.FileMemberID]
		recordingID := input.RecordingIDs[track.RecordingProviderKey]
		if !exists || recordingID == uuid.Nil || len(sources) == 0 || track.Medium+1 != assignment.Medium || track.Position+1 != assignment.Position {
			return plan, ErrIncomingMatchConflict
		}
		if len(locations[assignment.FileMemberID]) == 0 {
			return plan, ErrIncomingMatchConflict
		}
		for _, location := range locations[assignment.FileMemberID] {
			folder := strings.TrimPrefix(path.Clean("/"+path.Dir(location.RelativePath)), "/")
			key := folderTrack{root: location.RootID, folder: folder, track: track.ProviderTrackID}
			if owner, found := folderOwners[key]; found && owner != assignment.FileMemberID {
				return plan, ErrIncomingMatchConflict
			}
			folderOwners[key] = assignment.FileMemberID
		}
		for variantID := range sources {
			if previous, assigned := variantTracks[variantID]; assigned && previous != track.ProviderTrackID {
				return plan, ErrIncomingMatchConflict
			}
			variantTracks[variantID] = track.ProviderTrackID
		}
		plan.assignments = append(plan.assignments, currentArtistApplyAssignment{track: track, recordingID: recordingID, sources: sources})
		delete(active, assignment.FileMemberID)
	}
	plan.omitted, plan.leftoverLocations = currentArtistLeftoverMembers(evaluated, input.Locations, active)
	if decision.SplitLeftovers != (len(plan.omitted) > 0) {
		return plan, ErrIncomingMatchConflict
	}
	if decision.SplitLeftovers {
		if !matchingReleaseAllowsLeftovers(release) {
			return plan, ErrIncomingMatchConflict
		}
		for _, member := range plan.omitted {
			if len(locations[member]) == 0 {
				return plan, ErrIncomingMatchConflict
			}
			for variant := range active[member] {
				if _, assigned := variantTracks[variant]; assigned {
					return plan, ErrIncomingMatchConflict
				}
			}
		}
		if err := matchingDecisionCoversWholeSelectedTracklist(decision, release); err != nil {
			return plan, fmt.Errorf("validate current artist full edition: %v: %w", err, ErrIncomingMatchConflict)
		}
	}
	return plan, nil
}

func materializeCurrentArtistApply(ctx context.Context, tx bun.Tx, client RiverInserter, plan currentArtistApplyPlan, origin, projectionRevision string, bindings matchingBindingChanges) ([]uuid.UUID, error) {
	source, release := plan.source, plan.release
	authority := materializationAuthority{method: "automatic", decisionOrigin: &origin, bindings: bindings}
	writeTitle := func(table string, id uuid.UUID, key string, provenance *FrozenFieldSource) error {
		field := "title"
		value := FrozenFieldSource{Field: field, ProviderKey: key}
		if provenance != nil {
			value, key, field = *provenance, provenance.ProviderKey, provenance.Field
		}
		return writeProjectedMatchingMetadata(ctx, tx, table, id, field, key, source.ID, source.ProviderID, projectionRevision, value)
	}
	writeCredits := func(created bool, id uuid.UUID, relation string, credits []FrozenArtistCredit) error {
		if created {
			return materializeProjectedMatchingCredits(ctx, tx, source.ID, source.ProviderID, id, relation, credits, origin, projectionRevision, bindings)
		}
		keys := make([]string, 0, len(credits))
		for _, credit := range credits {
			keys = append(keys, credit.ArtistProviderKey)
		}
		return reactivateProviderArtistKeys(ctx, tx, source.ProviderID, keys)
	}
	localRelease, created, err := ensureLocalRelease(ctx, tx, source.ProviderID, release.ID, release.Title, authority)
	if err != nil {
		return nil, err
	}
	if created {
		if len(release.Credits) == 0 {
			return nil, fmt.Errorf("current artist release has no materializable credits: %w", ErrIncomingMatchConflict)
		}
		provenance := release.FieldSources["title"]
		if err := writeTitle("local_release", localRelease, release.ProviderKey, &provenance); err != nil {
			return nil, err
		}
	}
	// Different editions can share recordings in opposite track order.
	// Lock canonical identities before taking any artist locks, without
	// changing track order or the original IDs checked by ensureLocalTrack.
	resolved := make(map[uuid.UUID]uuid.UUID, len(plan.assignments))
	for _, assignment := range plan.assignments {
		id := assignment.recordingID
		if _, ok := resolved[id]; ok {
			continue
		}
		canonical, err := resolveMatchingAlias(ctx, tx, source.ProviderID, id, "recording")
		if err != nil {
			return nil, err
		}
		resolved[id] = canonical
	}
	for _, id := range slices.Compact(slices.SortedFunc(maps.Values(resolved), compareMatchingUUIDs)) {
		if err := lockAutomaticBinding(ctx, tx, "recording", source.ProviderID, id); err != nil {
			return nil, err
		}
	}
	authority.recordingAliases = resolved
	if err := writeCredits(created, localRelease, "release_artist", release.Credits); err != nil {
		return nil, err
	}
	trackIDs := make([]uuid.UUID, 0, len(plan.assignments))
	for _, assignment := range plan.assignments {
		track := assignment.track
		localRecording, recordingCreated, err := ensureAutomaticLocalRecording(ctx, tx, source.ProviderID, resolved[assignment.recordingID], track.RecordingTitle, origin, bindings)
		if err != nil {
			return nil, err
		}
		if recordingCreated && (track.RecordingTitle != "" || track.RecordingTitleSource != nil) {
			if err := writeTitle("local_recording", localRecording, track.RecordingProviderKey, track.RecordingTitleSource); err != nil {
				return nil, err
			}
		}
		if err := writeCredits(recordingCreated, localRecording, "recording_artist", track.RecordingCredits); err != nil {
			return nil, err
		}
		localTrack, mappedRecording, _, trackCreated, err := ensureLocalTrack(ctx, tx, source.ProviderID, track.ProviderTrackID,
			assignment.recordingID, localRelease, track.Medium, track.Position, track.Title, track.RecordingTitle,
			matchingPositionValues{DisplayedNumber: track.DisplayedNumber, DurationMS: track.TrackLengthMS, MediumTitle: track.MediumTitle, MediumFormat: track.MediumFormat}, authority)
		if err != nil {
			return nil, currentApplyCheck("apply_track_binding", err)
		}
		if mappedRecording != localRecording {
			return nil, matchConflict("apply_track_recording")
		}
		if !trackCreated {
			var placed bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM release_track WHERE release_id=? AND track_id=? AND recording_id=? AND medium=? AND position=?)`,
				localRelease, localTrack, localRecording, track.Medium, track.Position).Scan(ctx, &placed); err != nil {
				return nil, fmt.Errorf("check retained current artist track position: %w", err)
			}
			if !placed {
				return nil, matchConflict("apply_track_position")
			}
		}
		if trackCreated {
			if err := writeTitle("local_track", localTrack, track.RecordingProviderKey, track.TitleSource); err != nil {
				return nil, err
			}
			origin := artistCreditOriginRecordingFallback
			if track.TrackCreditOverride {
				origin = artistCreditOriginProviderPosition
			}
			if err := writeArtistCreditOrigin(ctx, tx, localTrack, origin); err != nil {
				return nil, err
			}
		}
		if err := writeCredits(trackCreated, localTrack, "track_artist", track.Credits); err != nil {
			return nil, err
		}
		variants := slices.SortedFunc(maps.Keys(assignment.sources), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		for _, variant := range variants {
			resultID := assignment.sources[variant]
			if err := attachAutomaticTrackSource(ctx, tx, localTrack, variant, origin, &resultID); err != nil {
				return nil, currentApplyCheck("apply_track_source", err)
			}
		}
		trackIDs = append(trackIDs, localTrack)
	}
	if err := enqueueLibraryReleaseArtworkTx(ctx, tx, client, localRelease); err != nil {
		return nil, err
	}
	return matchingApplyPublicationPositions(ctx, tx, localRelease, trackIDs)
}
