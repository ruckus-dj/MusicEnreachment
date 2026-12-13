package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

const MatchingRecordingFailureStage = "required_recording_unavailable"
const MatchingRecordingRetryStage = "retry:" + MatchingRecordingFailureStage

var errMatchingRecordingRetry = errors.New("required recording retry needs a fresh matching acquisition")

// FailRequiredRecordingMatchingDelivery settles the exact claimed delivery
// without treating a required recording failure as a general provider outage.
func (repository *SetupManagerRepository) FailRequiredRecordingMatchingDelivery(ctx context.Context, runID uuid.UUID, attempt int, jobID int64, claim MatchingDeliveryClaim) (bool, error) {
	facts := deliverydiagnostic.Facts{
		Reason: "provider_result_missing", Role: deliverydiagnostic.RoleProviderResponse,
		RetryCondition: deliverydiagnostic.RetryDependencyReady, NextStep: deliverydiagnostic.NextCheckInputs,
	}
	return repository.finishMatchingDelivery(ctx, runID, attempt, jobID, claim, "", facts, nil, true, uuid.Nil)
}

// RestartRequiredRecordingMatchingDelivery only handles the explicit
// Operations Retry stage. The old delivery dispatches a fresh acquisition
// request; it never reopens the terminal recording manifest.
func (repository *SetupManagerRepository) RestartRequiredRecordingMatchingDelivery(ctx context.Context, runID uuid.UUID, attempt int, jobID int64, claim MatchingDeliveryClaim) (bool, error) {
	return repository.finishMatchingDelivery(ctx, runID, attempt, jobID, claim, "", deliverydiagnostic.Facts{}, &StaleArtistMatchingFailure{
		Cause: errMatchingRecordingRetry,
	}, false, uuid.Nil)
}

func requiredRecordingFailureReason(ctx context.Context, tx bun.Tx, runID, failedRequestID uuid.UUID) (string, error) {
	var phase MatchingAcquisitionPhase
	if err := tx.NewRaw(`SELECT phase.phase,phase.output FROM matching_acquisition acquisition
		JOIN matching_acquisition_phase phase ON phase.run_id=acquisition.run_id AND phase.revision=acquisition.revision
		WHERE acquisition.run_id=? AND phase.phase IN (?,?,?)`, runID,
		MatchingAcquisitionArtistRecordingHydration, MatchingAcquisitionReleaseHydration,
		MatchingAcquisitionCurrentFallbackWait).Scan(ctx, &phase); err != nil {
		return "", fmt.Errorf("read required recording failure scope: %w", err)
	}
	if phase.Phase == MatchingAcquisitionCurrentFallbackWait {
		var id string
		err := tx.NewRaw(`SELECT child.input_snapshot->>'mbid' FROM matching_provider_dependency dependency
			JOIN operation child ON child.id=dependency.request_id
			WHERE dependency.parent_run_id=? AND dependency.request_id=? AND dependency.terminal_outcome='failed'
				AND child.kind='provider_recording_lookup'`, runID, failedRequestID).Scan(ctx, &id)
		if err != nil {
			return "", fmt.Errorf("read failed current fallback recording: %w", err)
		}
		return matchingRecordingFailureMessage(id, ""), nil
	}
	wait, err := readMatchingRecordingHydrationWait(ctx, tx, runID)
	if err != nil {
		return "", err
	}
	var releaseID string
	if phase.Phase == MatchingAcquisitionArtistRecordingHydration && wait.RecordingID != "" {
		var manifest MatchingArtistHydrationOutput
		if err := json.Unmarshal(phase.Output, &manifest); err != nil {
			return "", fmt.Errorf("decode selected release scope for recording failure: %w", err)
		}
		for _, lookup := range manifest.Lookups {
			if !validCanonicalID(lookup.ReleaseID) {
				continue
			}
			receipt, err := getMatchingArtistResponse(ctx, tx, runID, lookup.RequestID, lookup.CacheKey, nil)
			if err != nil {
				return "", err
			}
			if receipt == nil || receipt.Projection == nil || len(receipt.Projection.Releases) != 1 ||
				receipt.Projection.Releases[0].ProviderKey != lookup.ReleaseID {
				continue
			}
			for _, track := range receipt.Projection.Releases[0].Tracks {
				if track.RecordingProviderKey == wait.RecordingID {
					releaseID = lookup.ReleaseID
					break
				}
			}
			if releaseID != "" {
				break
			}
		}
	}
	return matchingRecordingFailureMessage(wait.RecordingID, releaseID), nil
}

func matchingRecordingFailureMessage(recordingID, releaseID string) string {
	subject := "Required MusicBrainz recording cards for the selected editions"
	if validCanonicalID(recordingID) {
		subject = "The MusicBrainz card for recording " + recordingID
		if validCanonicalID(releaseID) {
			subject += " (selected edition " + releaseID + ")"
		}
		return subject + " is unavailable. Check MusicBrainz and choose Retry to start a new match, or review the group in Incoming."
	}
	return subject + " are unavailable. Check MusicBrainz and choose Retry to start a new match, or review the group in Incoming."
}
