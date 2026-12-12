package jobs

import (
	"context"
	"errors"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

func executionFacts(ctx context.Context, facts deliverydiagnostic.Facts) deliverydiagnostic.Facts {
	if facts.Stage == "" {
		facts.Stage = deliverydiagnostic.Stage(provideractivity.FailedStage(ctx))
		if facts.Stage == "" {
			if delivery, ok := provideractivity.DeliveryFromContext(ctx); ok {
				if stage, active := provideractivity.CurrentStage(delivery); active && stage != provideractivity.StageDeferredRetry {
					facts.Stage = deliverydiagnostic.Stage(stage)
				}
			}
			if facts.Stage == "" {
				facts.Stage = deliverydiagnostic.LastStage(ctx)
			}
		}
	}
	if facts.Reason == "reason_unknown" && facts.NextStep == "" {
		facts.NextStep = deliverydiagnostic.NextInspectLogs
	}
	return facts.Safe()
}

// These jobs each perform a single domain action. Workers whose stages are
// materially different (scan, analysis, publication and tools) mark the point
// that actually begins each action instead.
func observeWorkerAction(ctx context.Context, kind string) func(error) {
	var stage provideractivity.Stage
	switch kind {
	case "cleanup_publication_sources_v1", "retry_publication_sources_v1", "obsolete_publication_output_cleanup_v1",
		"cleanup_source_analysis_artifacts_v1", "delete_library_v1":
		stage = provideractivity.StageCleaningUp
	case "incoming_matching_reconcile_v1", "source_analysis_root_wake_v1", "musicbrainz_ttl_sweep_v1",
		"publication_source_cleanup_request_v1", "publication_auto_album_v1", "automatic_album_position_v1",
		"matching_local_recheck_due_v1":
		stage = provideractivity.StageDispatching
	case "matching_evaluation_v1", "matching_artist_calculation_v1", "matching_fallback_calculation_v1",
		"matching_local_recheck_settlement_v1", "matching_recheck_moved_finalize_v1", "matching_apply_v1":
		stage = provideractivity.StageMatching
	case "prepare_publication_assets_v1", "prepare_publication_lyrics_v1", "automatic_album_first_cover_v1",
		"automatic_album_first_lyrics_v1", "library_artist_photo_v1", "library_edition_artwork_v1":
		stage = provideractivity.StagePreparingAssets
	}
	if stage == "" {
		return func(error) {}
	}
	finish := provideractivity.ObserveExecution(ctx, stage)
	return func(err error) {
		// A timer is not an execution failure; the settlement event reports
		// its actual cause and committed schedule separately.
		var snoozed *river.JobSnoozeError
		if errors.As(err, &snoozed) {
			err = nil
		}
		finish(err)
	}
}
