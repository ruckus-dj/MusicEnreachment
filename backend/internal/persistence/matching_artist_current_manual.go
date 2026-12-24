package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type manualCurrentArtistPlan struct {
	source           ProviderSource
	release          FrozenSelectedRelease
	assignments      []manualCurrentArtistAssignment
	recordingAliases map[uuid.UUID]uuid.UUID
}

var ErrMatchingManualSelectedEditionNotReady = errors.New("load the selected edition's recording data before previewing again")

type manualCurrentArtistAssignment struct {
	choice      MatchingManualAssignment
	track       FrozenRecordingTrack
	recordingID uuid.UUID
	sources     map[domain.MediaVariantID]uuid.UUID
}

func previewManualCurrentArtistTx(ctx context.Context, tx bun.Tx, state manualMatchingTxState, releaseID uuid.UUID, assignments []MatchingManualAssignment) (MatchingManualPreview, manualMatchingTxState, error) {
	var result MatchingManualPreview
	observed := state.header
	input := CurrentArtistCalculationInput{GroupID: observed.GroupID}
	if err := readCurrentArtistTargetWithAuthorityTx(ctx, tx, &input, true); err != nil {
		if errors.Is(err, ErrMatchingTargetNeedsRefresh) || errors.Is(err, ErrIncomingMatchingTargetInactive) {
			return result, state, fmt.Errorf("read current manual artist target: %w: %w", ErrIncomingMatchConflict, err)
		}
		return result, state, err
	}
	source, err := readCurrentArtistSource(ctx, tx, true)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return result, state, ErrIncomingMatchConflict
	}
	if err != nil {
		return result, state, err
	}
	header, err := lockCurrentArtistEvaluationHeader(ctx, tx, observed.GroupID, observed.EvaluationRevision)
	if err != nil {
		return result, state, err
	}
	if header.ResultKind != observed.ResultKind ||
		header.ProviderID != source.ProviderID || header.TargetRunID != observed.TargetRunID {
		return result, state, ErrIncomingMatchConflict
	}
	// Scope comes from the current result; layout and choice validation comes
	// from the live projection, not its saved proposal or old graph digest.
	var key string
	if err := tx.NewRaw(`SELECT provider_key FROM provider_release WHERE provider_id=? AND id=?`, source.ProviderID, releaseID).Scan(ctx, &key); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return result, state, ErrIncomingMatchConflict
		}
		return result, state, fmt.Errorf("resolve current manual artist release: %w", err)
	}
	allowed, err := currentManualReleaseAllowed(header, key)
	if err != nil {
		return result, state, err
	}
	if !allowed {
		return result, state, ErrIncomingMatchConflict
	}
	input.Projection, err = readCurrentArtistMatchingProjection(ctx, tx, source, []string{key})
	if header.ResultKind == MatchingFallbackCurrentResultKind && errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
		return result, state, ErrMatchingManualSelectedEditionNotReady
	}
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
		return result, state, fmt.Errorf("read current manual artist edition: %w: %w", ErrIncomingMatchConflict, err)
	}
	if err != nil {
		return result, state, err
	}
	if len(input.Projection.Releases) != 1 || input.Projection.Releases[0].ID != releaseID || !input.Projection.Releases[0].Complete {
		return result, state, ErrIncomingMatchConflict
	}
	if err := requireCurrentMatchingRelease(ctx, tx, source.ProviderID, releaseID); err != nil {
		return result, state, err
	}
	if err := readCurrentArtistMaterializations(ctx, tx, &input); err != nil {
		return result, state, err
	}
	var evaluated []domain.MediaVariantID
	if err := tx.NewRaw(`SELECT file_member_id FROM incoming_match_evaluation_member WHERE group_id=? ORDER BY file_member_id`, input.GroupID).Scan(ctx, &evaluated); err != nil {
		return result, state, fmt.Errorf("read current manual artist member scope: %w", err)
	}
	result, plan, err := buildManualCurrentArtistPlan(header, input, evaluated, releaseID, assignments)
	if err != nil {
		return result, state, err
	}
	writable, err := readCurrentArtistManualOutput(ctx, tx, plan)
	if err != nil {
		return result, state, err
	}
	result.LocalReleaseID = writable.ReleaseID
	result.PreviewDigest, err = manualCurrentArtistDigest(result, plan, writable, input.AuthorityMode, input.AuthorityRevision)
	plan.recordingAliases = writable.recordingAliases
	state.header, state.currentArtist = header, &plan
	return result, state, err
}

func buildManualCurrentArtistPlan(header IncomingMatchEvaluationHeader, input CurrentArtistCalculationInput, evaluated []domain.MediaVariantID, releaseID uuid.UUID, assignments []MatchingManualAssignment) (MatchingManualPreview, manualCurrentArtistPlan, error) {
	projection := input.Materializations[0]
	plan := manualCurrentArtistPlan{source: input.Projection.Source, release: projection.Release, assignments: make([]manualCurrentArtistAssignment, 0, len(assignments))}
	result := MatchingManualPreview{
		GroupID: header.GroupID, EvaluationRevision: header.EvaluationRevision, ProviderReleaseID: releaseID,
		SelectedRelease: MatchingManualReleaseLayout{
			ProviderReleaseID: releaseID, ReleaseID: projection.Release.ProviderKey, Title: projection.Release.Title,
			TracklistComplete: true, Positions: make([]MatchingManualReleaseLayoutPosition, 0, len(projection.Tracks)),
		},
		Members: make([]MatchingManualMember, 0, len(evaluated)), OmittedMemberIDs: make([]domain.MediaVariantID, 0),
	}
	tracks := make(map[uuid.UUID]FrozenRecordingTrack, len(projection.Tracks))
	for _, track := range projection.Tracks {
		tracks[track.ProviderTrackID] = track
		result.SelectedRelease.Positions = append(result.SelectedRelease.Positions, MatchingManualReleaseLayoutPosition{
			TrackID: track.ProviderTrackID, Medium: track.Medium + 1, Position: track.Position + 1,
			DisplayedNumber: track.DisplayedNumber, RecordingID: track.RecordingProviderKey, Title: track.Title,
		})
	}
	paths := make(map[domain.MediaVariantID][]string, len(evaluated))
	for _, location := range input.Locations {
		mediaID, confirmed := location.VariantID.MediaID()
		if !confirmed {
			continue
		}
		paths[mediaID] = append(paths[mediaID], location.ConfiguredPath+"/"+location.RelativePath)
	}
	if len(paths) != len(evaluated) {
		return result, plan, ErrIncomingMatchConflict
	}
	choices := make(map[domain.MediaVariantID]MatchingManualAssignment, len(assignments))
	for _, assignment := range canonicalManualAssignments(assignments) {
		if _, ok := slices.BinarySearchFunc(evaluated, assignment.FileMemberID, compareMatchingMedia); !ok {
			return result, plan, ErrIncomingMatchConflict
		}
		choices[assignment.FileMemberID] = assignment
	}
	sources := make(map[domain.MediaVariantID]map[domain.MediaVariantID]uuid.UUID, len(choices))
	for _, capture := range input.Captures {
		if capture.VariantID == nil {
			return result, plan, ErrIncomingMatchConflict
		}
		if _, assigned := choices[*capture.VariantID]; !assigned {
			continue
		}
		if capture.MediaVariantID == nil || capture.CaptureAnalysisID == nil || *capture.CaptureAnalysisID == uuid.Nil {
			return result, plan, ErrIncomingMatchConflict
		}
		byVariant := sources[*capture.VariantID]
		if byVariant == nil {
			byVariant = make(map[domain.MediaVariantID]uuid.UUID)
			sources[*capture.VariantID] = byVariant
		}
		if previous, ok := byVariant[*capture.MediaVariantID]; ok && previous != *capture.CaptureAnalysisID {
			return result, plan, ErrIncomingMatchConflict
		}
		byVariant[*capture.MediaVariantID] = *capture.CaptureAnalysisID
	}
	for _, id := range evaluated {
		locations := paths[id]
		if len(locations) == 0 {
			return result, plan, ErrIncomingMatchConflict
		}
		sort.Strings(locations)
		member := MatchingManualMember{FileMemberID: id, Locations: locations}
		if choice, assigned := choices[id]; assigned {
			track, exists := tracks[choice.ProviderTrackID]
			recordingID := input.RecordingIDs[track.RecordingProviderKey]
			if !exists || recordingID == uuid.Nil || track.Medium+1 != choice.Medium || track.Position+1 != choice.Position || len(sources[id]) == 0 {
				return result, plan, ErrIncomingMatchConflict
			}
			member.Assignment = &choice
			plan.assignments = append(plan.assignments, manualCurrentArtistAssignment{
				choice: choice, track: track, recordingID: recordingID, sources: sources[id],
			})
		} else {
			result.OmittedMemberIDs = append(result.OmittedMemberIDs, id)
		}
		result.Members = append(result.Members, member)
	}
	return result, plan, nil
}

func compareMatchingMedia(a, b domain.MediaVariantID) int { return bytes.Compare(a[:], b[:]) }
func compareMatchingUUIDs(a, b uuid.UUID) int             { return bytes.Compare(a[:], b[:]) }

type manualCurrentArtistOutput struct {
	ReleaseID        uuid.UUID
	State            manualCurrentState
	Recordings       []manualCurrentArtistRecording
	recordingAliases map[uuid.UUID]uuid.UUID
}

type manualCurrentArtistRecording struct {
	ProviderID uuid.UUID
	LocalID    uuid.UUID
	Method     string
}

func readCurrentArtistManualOutput(ctx context.Context, tx bun.Tx, plan manualCurrentArtistPlan) (manualCurrentArtistOutput, error) {
	output := manualCurrentArtistOutput{recordingAliases: make(map[uuid.UUID]uuid.UUID)}
	positions := make([]manualProposalPosition, 0, len(plan.assignments))
	tracks := make(map[uuid.UUID]bool)
	owners := make(map[domain.MediaVariantID]uuid.UUID)
	for _, assignment := range plan.assignments {
		for variant := range assignment.sources {
			if owner, ok := owners[variant]; ok && owner != assignment.track.ProviderTrackID {
				return output, ErrIncomingMatchConflict
			}
			owners[variant] = assignment.track.ProviderTrackID
		}
		if !tracks[assignment.track.ProviderTrackID] {
			tracks[assignment.track.ProviderTrackID] = true
			positions = append(positions, manualProposalPosition{TrackID: assignment.track.ProviderTrackID})
		}
	}
	if len(owners) > 0 {
		var linked bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_source WHERE media_variant_id IN (?))`,
			bun.List(slices.Collect(maps.Keys(owners)))).Scan(ctx, &linked); err != nil {
			return output, fmt.Errorf("read current manual artist source links: %w", err)
		}
		if linked {
			return output, ErrIncomingMatchConflict
		}
	}
	state, err := readManualCurrentState(ctx, tx, plan.source.ProviderID, plan.release.ID, positions, nil)
	if err != nil {
		return output, err
	}
	output.State = state
	if state.LocalReleaseID != nil {
		output.ReleaseID = *state.LocalReleaseID
	}
	seenTracks := make(map[uuid.UUID]bool, len(positions))
	for _, assignment := range plan.assignments {
		track := assignment.track
		if seenTracks[track.ProviderTrackID] {
			continue
		}
		seenTracks[track.ProviderTrackID] = true
		recordingID, err := resolveMatchingAlias(ctx, tx, plan.source.ProviderID, assignment.recordingID, "recording")
		if err != nil {
			return output, err
		}
		if previous, ok := output.recordingAliases[assignment.recordingID]; ok && previous != recordingID {
			return output, ErrIncomingMatchConflict
		}
		output.recordingAliases[assignment.recordingID] = recordingID
		recording := manualCurrentArtistRecording{ProviderID: recordingID}
		if err := tx.NewRaw(`SELECT local_recording_id,method FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=? FOR UPDATE`,
			plan.source.ProviderID, recordingID).Scan(ctx, &recording.LocalID, &recording.Method); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return output, fmt.Errorf("read current manual artist recording mapping: %w", err)
		}
		output.Recordings = append(output.Recordings, recording)

		var localTrack uuid.UUID
		if err := tx.NewRaw(`SELECT local_track_id FROM provider_local_track WHERE provider_id=? AND provider_track_id=? FOR UPDATE`,
			plan.source.ProviderID, track.ProviderTrackID).Scan(ctx, &localTrack); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return output, fmt.Errorf("read current manual artist position mapping: %w", err)
		}
		var placedTrack, placedRecording uuid.UUID
		if output.ReleaseID != uuid.Nil {
			if err := tx.NewRaw(`SELECT track_id,recording_id FROM release_track WHERE release_id=? AND medium=? AND position=? FOR UPDATE`,
				output.ReleaseID, track.Medium, track.Position).Scan(ctx, &placedTrack, &placedRecording); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return output, fmt.Errorf("read current manual artist position owner: %w", err)
			}
		}
		if localTrack != placedTrack || placedTrack != uuid.Nil && (recording.LocalID == uuid.Nil || placedRecording != recording.LocalID) {
			return output, ErrIncomingMatchConflict
		}
	}
	return output, nil
}

func manualCurrentArtistDigest(preview MatchingManualPreview, plan manualCurrentArtistPlan, output manualCurrentArtistOutput, mode string, authorityRevision int64) (string, error) {
	type assignedValues struct {
		RecordingID         uuid.UUID
		Sources             map[domain.MediaVariantID]uuid.UUID
		TrackLengthMS       *int64
		MediumTitle         string
		MediumFormat        string
		RecordingTitle      string
		RecordingCredits    []currentArtistCreditValue
		Credits             []currentArtistCreditValue
		TrackCreditOverride bool
	}
	values := make([]assignedValues, 0, len(plan.assignments))
	for _, choice := range plan.assignments {
		track := choice.track
		values = append(values, assignedValues{
			RecordingID: choice.recordingID, Sources: choice.sources, TrackLengthMS: track.TrackLengthMS,
			MediumTitle: track.MediumTitle, MediumFormat: track.MediumFormat, RecordingTitle: track.RecordingTitle,
			RecordingCredits: currentArtistCreditValues(track.RecordingCredits), Credits: currentArtistCreditValues(track.Credits),
			TrackCreditOverride: track.TrackCreditOverride,
		})
	}
	return digestCurrentArtistValues("melo:matching:artist-current:manual-preview:v1", struct {
		Preview           MatchingManualPreview
		Source, Provider  uuid.UUID
		Configuration     string
		AuthorityMode     string
		AuthorityRevision int64
		ReleaseCredits    []currentArtistCreditValue
		Assigned          []assignedValues
		CurrentOutput     manualCurrentArtistOutput
	}{preview, plan.source.ID, plan.source.ProviderID, plan.source.ConfigurationIdentity, mode, authorityRevision, currentArtistCreditValues(plan.release.Credits), values, output})
}

func materializeManualCurrentArtist(ctx context.Context, tx bun.Tx, plan manualCurrentArtistPlan, preview MatchingManualPreview, touched *[]uuid.UUID, confirmed *[]manualConfirmedLink, authority materializationAuthority) error {
	providerID, sourceID := plan.source.ProviderID, plan.source.ID
	authority.recordingAliases = plan.recordingAliases
	revision := preview.PreviewDigest
	writeTitle := func(table string, id uuid.UUID, key string, provenance *FrozenFieldSource) error {
		field, kind := "title", ""
		if provenance != nil {
			key, field, kind = provenance.ProviderKey, provenance.Field, provenance.EntityKind
		}
		if provenance == nil {
			return writeManualMetadata(ctx, tx, table, id, field, key, sourceID, providerID, revision, nil)
		}
		return writeMatchingMetadataFromEntity(ctx, tx, table, id, field, key, kind, sourceID, providerID, revision, jsonEvidence(field, *provenance), "manual_matching")
	}
	writeCredits := func(created bool, id uuid.UUID, relation string, credits []FrozenArtistCredit) error {
		if created {
			return materializeFrozenManualArtistCredits(ctx, tx, providerID, sourceID, id, relation, credits, revision, authority.bindings)
		}
		keys := make([]string, 0, len(credits))
		for _, credit := range credits {
			keys = append(keys, credit.ArtistProviderKey)
		}
		return reactivateProviderArtistKeys(ctx, tx, providerID, keys)
	}
	localRelease, created, err := ensureLocalRelease(ctx, tx, providerID, plan.release.ID, plan.release.Title, authority)
	if err != nil {
		return err
	}
	if created {
		if len(plan.release.Credits) == 0 {
			return ErrIncomingMatchConflict
		}
		provenance := plan.release.FieldSources["title"]
		if err := writeTitle("local_release", localRelease, plan.release.ProviderKey, &provenance); err != nil {
			return err
		}
	}
	if err := writeCredits(created, localRelease, "release_artist", plan.release.Credits); err != nil {
		return err
	}
	assignments := make([]MatchingManualAssignment, 0, len(plan.assignments))
	for _, assignment := range plan.assignments {
		assignments = append(assignments, assignment.choice)
	}
	overrides := manualOverridesByTrack(assignments)
	applied := make(map[uuid.UUID]bool)
	for _, assignment := range plan.assignments {
		track := assignment.track
		localRecording, recordingCreated, err := ensureMatchingManualLocalRecording(ctx, tx, providerID, assignment.recordingID, track.RecordingTitle, authority)
		if err != nil {
			return err
		}
		if recordingCreated && (track.RecordingTitle != "" || track.RecordingTitleSource != nil) {
			if err := writeTitle("local_recording", localRecording, track.RecordingProviderKey, track.RecordingTitleSource); err != nil {
				return err
			}
		}
		if err := writeCredits(recordingCreated, localRecording, "recording_artist", track.RecordingCredits); err != nil {
			return err
		}
		localTrack, mappedRecording, _, trackCreated, err := ensureLocalTrack(ctx, tx, providerID, track.ProviderTrackID, assignment.recordingID,
			localRelease, track.Medium, track.Position, track.Title, track.RecordingTitle,
			matchingPositionValues{DisplayedNumber: track.DisplayedNumber, DurationMS: track.TrackLengthMS, MediumTitle: track.MediumTitle, MediumFormat: track.MediumFormat},
			authority)
		if err != nil {
			return err
		}
		if mappedRecording != localRecording {
			return ErrIncomingMatchConflict
		}
		if !trackCreated {
			var placed bool
			if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM release_track WHERE release_id=? AND track_id=? AND recording_id=? AND medium=? AND position=?)`,
				localRelease, localTrack, localRecording, track.Medium, track.Position).Scan(ctx, &placed); err != nil {
				return fmt.Errorf("check retained current manual artist track position: %w", err)
			}
			if !placed {
				return ErrIncomingMatchConflict
			}
		}
		if trackCreated {
			if err := writeTitle("local_track", localTrack, track.RecordingProviderKey, track.TitleSource); err != nil {
				return err
			}
			origin := artistCreditOriginRecordingFallback
			if track.TrackCreditOverride {
				origin = artistCreditOriginProviderPosition
			}
			if err := writeArtistCreditOrigin(ctx, tx, localTrack, origin); err != nil {
				return err
			}
		}
		if err := writeCredits(trackCreated, localTrack, "track_artist", track.Credits); err != nil {
			return err
		}
		if !applied[track.ProviderTrackID] {
			override := overrides[track.ProviderTrackID]
			if err := applyManualTrackOverrides(ctx, tx, localTrack, override.TitleOverride, override.ArtistOverrides); err != nil {
				return err
			}
			applied[track.ProviderTrackID] = true
		}
		*touched = append(*touched, localTrack)
		for _, variant := range slices.SortedFunc(maps.Keys(assignment.sources), compareMatchingMedia) {
			winner := assignment.sources[variant]
			if err := attachTrackSource(ctx, tx, localTrack, variant, materializationAuthority{method: "manual"}, &winner); err != nil {
				return err
			}
			*confirmed = append(*confirmed, manualConfirmedLink{FileMemberID: assignment.choice.FileMemberID, LocalTrackID: localTrack, MediaVariantID: variant})
		}
	}
	return nil
}
