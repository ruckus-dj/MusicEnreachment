package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// MatchingApplyObservation describes the original decision against live inputs
// and local state. It does not grant authority to apply that decision.
type MatchingApplyObservation struct {
	PlanValid        bool
	PositionOccupied bool
	PositionConflict bool
	ManualBinding    bool
	SourceLinked     bool
	SourceSelected   bool
	SourceConflict   bool
}

func observeApplyPlan(ctx context.Context, tx bun.Tx, input CurrentArtistCalculationInput, members []domain.MediaVariantID, decision persistedMatchingDecision) (MatchingApplyObservation, error) {
	var observation MatchingApplyObservation
	if decision.SelectedRelease == nil {
		return observation, nil
	}

	// The planner takes a single release. Keep the caller's shortlist intact.
	selectedID := decision.SelectedRelease.ProviderReleaseID
	releases, materializations := input.Projection.Releases, input.Materializations
	input.Projection.Releases, input.Materializations = nil, nil
	for _, release := range releases {
		if release.ID == selectedID {
			input.Projection.Releases = append(input.Projection.Releases, release)
		}
	}
	for _, materialization := range materializations {
		if materialization.Release.ID == selectedID {
			input.Materializations = append(input.Materializations, materialization)
		}
	}
	if len(input.Projection.Releases) != 1 || len(input.Materializations) != 1 {
		return observation, nil
	}
	plan, err := planCurrentArtistApply(input, members, decision)
	if errors.Is(err, ErrIncomingMatchConflict) {
		return observation, nil
	}
	if err != nil {
		return observation, fmt.Errorf("plan matching apply observation: %w", err)
	}

	providerID := plan.source.ProviderID
	if err := checkCurrentMatchingRelease(ctx, tx, providerID, plan.release.ID); err != nil {
		if errors.Is(err, ErrIncomingMatchConflict) {
			return observation, nil
		}
		return observation, err
	}
	for _, assignment := range plan.assignments {
		recordingID, err := resolveMatchingAlias(ctx, tx, providerID, assignment.recordingID, "recording")
		if errors.Is(err, ErrIncomingMatchConflict) {
			return MatchingApplyObservation{}, nil
		}
		if err != nil {
			return MatchingApplyObservation{}, err
		}

		variants := make([]domain.MediaVariantID, 0, len(assignment.sources))
		for variant := range assignment.sources {
			variants = append(variants, variant)
		}
		var occupied, positionConflict, manual, linked, selected, sourceConflict bool
		// A mapped track must already be at this exact position with the
		// expected recording. An unmapped track needs an empty position.
		// Automatic links elsewhere are allowed; manual links to any planned
		// variant and cleanup ownership both block automatic attachment.
		err = tx.NewRaw(`SELECT
			pos.track_id IS NOT NULL,
			(pos.track_id IS NOT NULL OR trk.local_track_id IS NOT NULL)
				AND (pos.track_id IS DISTINCT FROM trk.local_track_id
					OR pos.recording_id IS DISTINCT FROM rec.local_recording_id),
			COALESCE(rel.method='manual', false) OR COALESCE(trk.method='manual', false) OR COALESCE(rec.method='manual', false),
			EXISTS (SELECT 1 FROM track_source src WHERE src.track_id=trk.local_track_id AND src.media_variant_id IN (?)),
			EXISTS (SELECT 1 FROM track_source src WHERE src.track_id=pos.track_id AND src.selected),
			EXISTS (SELECT 1 FROM track_source src WHERE src.media_variant_id IN (?) AND src.decision_method='manual')
				OR EXISTS (SELECT 1 FROM source_work_variant_identity identity
					JOIN source_cleanup_owner owner ON owner.work_id=identity.work_id WHERE identity.media_variant_id IN (?))
			FROM (SELECT ?::uuid AS provider_id) target
			LEFT JOIN provider_local_release rel ON rel.provider_id=target.provider_id AND rel.provider_release_id=?
			LEFT JOIN provider_local_track trk ON trk.provider_id=target.provider_id AND trk.provider_track_id=?
			LEFT JOIN provider_local_recording rec ON rec.provider_id=target.provider_id AND rec.provider_recording_id=?
			LEFT JOIN release_track pos ON pos.release_id=rel.local_release_id AND pos.medium=? AND pos.position=?`,
			bun.List(variants), bun.List(variants), bun.List(variants),
			providerID, plan.release.ID, assignment.track.ProviderTrackID, recordingID, assignment.track.Medium, assignment.track.Position).
			Scan(ctx, &occupied, &positionConflict, &manual, &linked, &selected, &sourceConflict)
		if err != nil {
			return MatchingApplyObservation{}, fmt.Errorf("observe matching apply position and sources: %w", err)
		}
		observation.PositionOccupied = observation.PositionOccupied || occupied
		observation.PositionConflict = observation.PositionConflict || positionConflict
		observation.ManualBinding = observation.ManualBinding || manual
		observation.SourceLinked = observation.SourceLinked || linked
		observation.SourceSelected = observation.SourceSelected || selected
		observation.SourceConflict = observation.SourceConflict || sourceConflict
	}
	observation.PlanValid = true
	return observation, nil
}
