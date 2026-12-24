package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// currentFallbackAutoAlbumEligible proves that the scope captured at enqueue
// is the applied fallback intent, not another ranked or review-only result.
func currentFallbackAutoAlbumEligible(ctx context.Context, db bun.IDB, groupID uuid.UUID, revision string, request PublicationAutoAlbumRequest) (bool, error) {
	header, err := readIncomingMatchEvaluationHeader(ctx, db, groupID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read current fallback album result: %w", err)
	}
	if header.ResultKind != MatchingFallbackCurrentResultKind || header.EvaluationRevision != revision || header.CalcOrder == nil {
		return false, nil
	}
	decision, _, err := currentAutomaticApplyDecision(header)
	if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingManualProtection) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var operationSnapshot []byte
	err = db.NewRaw(`SELECT operation.input_snapshot FROM matching_apply_request apply
		JOIN operation ON operation.id=apply.apply_operation_id
		JOIN matching_apply_receipt receipt ON receipt.apply_operation_id=apply.apply_operation_id
			AND receipt.group_id=apply.group_id AND receipt.outcome='applied'
		JOIN incoming_matching_generation generation ON generation.group_id=apply.group_id
		WHERE apply.apply_operation_id=? AND apply.group_id=? AND apply.parent_run_id=?
		AND apply.evaluation_revision=? AND apply.schema_version=?
		AND generation.committed_current_artist_order=?
		AND COALESCE((SELECT mode FROM incoming_group_matching_authority authority WHERE authority.group_id=apply.group_id),'automatic')='automatic'`,
		request.ApplyOperationID, groupID, header.TargetRunID, revision, CurrentArtistApplySchemaVersion, *header.CalcOrder).Scan(ctx, &operationSnapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read current fallback album apply/receipt: %w", err)
	}
	intent, err := decodeCurrentArtistApplyIntent(operationSnapshot, request.ApplyOperationID)
	if err != nil || intent.Mode != header.ResultKind || intent.GroupID != groupID ||
		intent.ParentRunID != header.TargetRunID || intent.EvaluationRevision != revision {
		return false, nil
	}

	var evidence struct {
		Threshold string `json:"layout_pair_threshold"`
	}
	if err := json.Unmarshal(header.EvaluationEvidence, &evidence); err != nil {
		return false, err
	}
	threshold, err := readMatchingLayoutPairThreshold(ctx, db, false)
	if err != nil || evidence.Threshold != threshold {
		return false, err
	}
	source, found, err := CatalogMusicBrainzSource(ctx, db)
	if err != nil || !found || source.ProviderID != header.ProviderID {
		return false, err
	}
	var releases []catalogdb.MatchingRelease
	if err := readMatchingReleases(ctx, db, source.ID, source.ProviderID, []string{decision.SelectedRelease.ProviderReleaseKey}, &releases); err != nil {
		return false, fmt.Errorf("read current fallback automatic album edition: %w", err)
	}
	if len(releases) != 1 || releases[0].ID != decision.SelectedRelease.ProviderReleaseID || len(request.Scope) == 0 {
		return false, nil
	}
	assignedCoordinates := make(map[uuid.UUID][2]int, len(decision.Assignments))
	for _, assignment := range decision.Assignments {
		assignedCoordinates[assignment.ProviderTrackID] = [2]int{assignment.Medium - 1, assignment.Position - 1}
	}
	liveWorks := make(map[uuid.UUID][]PublicationAutoAlbumSource, len(request.Scope))
	if err := readCurrentArtistAutoAlbumWorks(ctx, db, groupID, source.ProviderID, decision, liveWorks); err != nil {
		if errors.Is(err, ErrPublicationAdmissionConflict) {
			return false, nil
		}
		return false, err
	}
	if len(liveWorks) != len(request.Scope) {
		return false, nil
	}
	positionIDs := make(map[uuid.UUID]uuid.UUID, len(request.Scope))
	for _, scope := range request.Scope {
		if scope.ProviderTrackID == uuid.Nil || scope.PositionID == uuid.Nil || positionIDs[scope.ProviderTrackID] != uuid.Nil {
			return false, nil
		}
		if !slices.Equal(liveWorks[scope.ProviderTrackID], scope.Sources) || len(scope.Sources) == 0 {
			return false, nil
		}
		positionIDs[scope.ProviderTrackID] = scope.PositionID
	}
	var placements []struct {
		TrackID  uuid.UUID
		ID       uuid.UUID
		Medium   int
		Position int
	}
	if err := db.NewRaw(`SELECT track_binding.provider_track_id AS track_id,placement.id,placement.medium,placement.position
		FROM provider_local_release release_binding
		JOIN release_track placement ON placement.release_id=release_binding.local_release_id
		JOIN provider_local_track track_binding ON track_binding.provider_id=release_binding.provider_id
			AND track_binding.local_track_id=placement.track_id
		WHERE release_binding.provider_id=? AND release_binding.provider_release_id=? AND release_binding.local_release_id=?`,
		source.ProviderID, releases[0].ID, request.ReleaseID).Scan(ctx, &placements); err != nil {
		return false, fmt.Errorf("read current fallback automatic album positions: %w", err)
	}
	coordinates := make(map[uuid.UUID][2]int, len(placements))
	for _, placement := range placements {
		if expected, ok := positionIDs[placement.TrackID]; ok && expected == placement.ID {
			coordinates[placement.TrackID] = [2]int{placement.Medium, placement.Position}
		}
	}
	for _, track := range releases[0].Tracks {
		if _, assigned := positionIDs[track.ID]; !assigned {
			continue
		}
		coordinate, ok := coordinates[track.ID]
		if !ok || coordinate != [2]int{track.Medium, track.Position} || coordinate != assignedCoordinates[track.ID] {
			return false, nil
		}
	}
	return true, nil
}
