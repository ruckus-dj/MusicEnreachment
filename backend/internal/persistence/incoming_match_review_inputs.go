package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// ReadMatchingReviewInputs reads the exact saved capture set and provider
// evidence referenced by one current evaluation revision. Provider projection is
// optional: an obsolete configuration or unavailable accepted graph returns the
// captures with no derived provider snapshot.
func (repository *IncomingMatchCandidateRepository) ReadMatchingReviewInputs(
	ctx context.Context,
	groupID uuid.UUID,
	revision string,
	releases []string,
	cacheKeys []string,
) ([]IncomingGroupingCapture, ProviderMatchingSnapshot, error) {
	var captures []IncomingGroupingCapture
	var snapshot ProviderMatchingSnapshot
	if repository == nil || groupID == uuid.Nil || revision == "" {
		return nil, snapshot, errors.New("matching review inputs require a group and evaluation revision")
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		header, err := readIncomingMatchEvaluationHeader(ctx, tx, groupID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		if err != nil {
			return fmt.Errorf("read matching review inputs: read evaluation header: %w", err)
		}
		if header.EvaluationRevision != revision {
			return ErrIncomingMatchConflict
		}
		activity, err := ReadIncomingMembershipActivity(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if header.ResultKind == MatchingArtistCurrentResultKind || header.ResultKind == MatchingFallbackCurrentResultKind {
			current, err := incomingEvaluationMatchesActiveMembers(ctx, tx, header, incomingActiveGroupFence{ActiveMembers: activity.ActiveReady})
			if err != nil {
				return err
			}
			if !current {
				return ErrIncomingMatchConflict
			}
		} else {
			var evaluatedMembers []domain.MediaVariantID
			if err := tx.NewRaw(`SELECT file_member_id FROM incoming_match_evaluation_member WHERE group_id=? ORDER BY file_member_id`, groupID).Scan(ctx, &evaluatedMembers); err != nil {
				return fmt.Errorf("read matching review inputs: read evaluated members: %w", err)
			}
			if requireActiveIncomingMembers(activity, evaluatedMembers) != nil {
				return ErrIncomingMatchConflict
			}
		}
		captures, err = readActiveReviewCaptures(ctx, tx, activity)
		if err != nil {
			return err
		}
		if len(captures) == 0 {
			return nil
		}
		if header.ResultKind == MatchingArtistCurrentResultKind {
			// The committed shortlist, not caller query keys or old cache pins,
			// sets the scope of the current review graph.
			snapshot, err = readArtistCurrentReviewProjection(ctx, tx, header.CurrentArtistInput, releases)
			return err
		}
		if header.ResultKind == MatchingFallbackCurrentResultKind {
			scope, err := currentFallbackScope(header)
			if err != nil {
				return err
			}
			for _, release := range releases {
				if _, allowed := slices.BinarySearch(scope.releaseIDs, release); !allowed {
					return ErrIncomingMatchConflict
				}
			}
			snapshot, err = readFallbackCurrentReviewLayouts(ctx, tx, header.ProviderID, scope.releaseIDs)
			return err
		}
		if header.ProviderEndpoint == "" || header.ProviderConfigurationIdentity == "" {
			return nil
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("read matching review inputs: read configuration identity: %w", err)
		}
		if identity != header.ProviderConfigurationIdentity || header.ProviderSourceID == uuid.Nil {
			return nil
		}
		// Check the source before reading its graph: a different source with the
		// same endpoint/configuration must never supply this evaluation's facts.
		var sourceMatches bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_source
			WHERE id=? AND provider_id=(SELECT id FROM provider WHERE code='musicbrainz')
			AND endpoint=? AND configuration_identity=?)`, header.ProviderSourceID,
			header.ProviderEndpoint, header.ProviderConfigurationIdentity).Scan(ctx, &sourceMatches); err != nil {
			return fmt.Errorf("read matching review inputs: check source: %w", err)
		}
		if !sourceMatches {
			return nil
		}
		var derived ProviderMatchingSnapshot
		if header.CanonicalDependencies != nil {
			derived, err = readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, header.ProviderEndpoint, header.ProviderConfigurationIdentity, releases, cacheKeys, false)
		} else {
			derived, err = readMusicBrainzMatchingSnapshot(ctx, tx, header.ProviderEndpoint, header.ProviderConfigurationIdentity, releases, cacheKeys, false)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if derived.Source.ID != header.ProviderSourceID {
			return nil
		}
		snapshot = derived
		return nil
	})
	if err != nil {
		return nil, ProviderMatchingSnapshot{}, err
	}
	return captures, snapshot, nil
}

func readActiveReviewCaptures(ctx context.Context, tx bun.Tx, activity IncomingMembershipActivity) ([]IncomingGroupingCapture, error) {
	ready := make(map[domain.MediaVariantID]bool, len(activity.ActiveReady))
	for _, member := range activity.ActiveReady {
		ready[member] = true
	}
	locationIDs := make([]uuid.UUID, 0, len(activity.ActiveLocations))
	for _, location := range activity.ActiveLocations {
		mediaID, confirmed := location.VariantID.MediaID()
		if !confirmed {
			continue
		}
		if ready[mediaID] {
			locationIDs = append(locationIDs, location.LocationID)
		}
	}
	if len(locationIDs) == 0 {
		return []IncomingGroupingCapture{}, nil
	}
	captures, err := loadIncomingGroupingCapturesForLocations(ctx, tx, locationIDs)
	if err != nil {
		return nil, err
	}
	return captures, loadMatchingIdentification(ctx, tx, captures, false)
}

func readArtistCurrentReviewProjection(ctx context.Context, tx bun.Tx, input *CurrentArtistInputV1, requested []string) (ProviderMatchingSnapshot, error) {
	var empty ProviderMatchingSnapshot
	if input == nil || input.ReleaseIDs == nil || !slices.IsSorted(input.ReleaseIDs) {
		return empty, ErrIncomingMatchConflict
	}
	for _, release := range requested {
		if _, ok := slices.BinarySearch(input.ReleaseIDs, release); !ok {
			return empty, ErrIncomingMatchConflict
		}
	}
	if len(input.ReleaseIDs) == 0 {
		return empty, nil
	}
	source, err := readCurrentArtistSource(ctx, tx, false)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	graph, err := readCurrentArtistMatchingProjection(ctx, tx, source, input.ReleaseIDs)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
		return empty, nil
	}
	return graph, err
}

// currentArtistDisplayEvidence hides an obsolete proposal only in the review
// response. The evaluation's stored decision and provenance stay untouched.
func currentArtistDisplayEvidence(evidence json.RawMessage, graph ProviderMatchingSnapshot, members []domain.MediaVariantID) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(evidence, &fields); err != nil {
		return nil, fmt.Errorf("decode current artist review evidence: %w", err)
	}
	raw := fields["review_proposal"]
	var proposal *manualProposal
	if len(raw) == 0 || json.Unmarshal(raw, &proposal) != nil || proposal == nil {
		return evidence, nil
	}
	releases := make(map[uuid.UUID]catalogdb.MatchingRelease, len(graph.Releases))
	for _, release := range graph.Releases {
		releases[release.ID] = release
	}
	fits := func(saved manualProposalRelease) bool {
		live, ok := releases[saved.ProviderReleaseID]
		if !ok || live.ProviderKey != saved.ReleaseID || saved.TracklistComplete && len(saved.Positions) != len(live.Tracks) {
			return false
		}
		tracks := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack, len(live.Tracks))
		for _, track := range live.Tracks {
			tracks[track.ID] = track
		}
		for _, position := range saved.Positions {
			track, ok := tracks[position.TrackID]
			if !ok || track.Medium != position.Medium || track.Position != position.Position || track.RecordingProviderKey != position.RecordingID {
				return false
			}
		}
		return true
	}
	if (proposal.SelectedRelease == nil || fits(*proposal.SelectedRelease)) &&
		!slices.ContainsFunc(proposal.Releases, func(release manualProposalRelease) bool { return !fits(release) }) {
		if len(proposal.Files) <= len(members) {
			return evidence, nil
		}
		proposal.Files = slices.DeleteFunc(proposal.Files, func(file manualProposalFile) bool {
			_, active := slices.BinarySearchFunc(members, file.FileMemberID, compareMatchingMedia)
			return !active
		})
		filtered, err := json.Marshal(proposal)
		if err != nil {
			return nil, err
		}
		fields["review_proposal"] = filtered
		return json.Marshal(fields)
	}
	delete(fields, "review_proposal")
	return json.Marshal(fields)
}
