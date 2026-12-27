package jobs

import (
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type deliverySnooze struct {
	instruction error
	reason      error
}

func (s deliverySnooze) Error() string { return s.instruction.Error() }
func (s deliverySnooze) Unwrap() error { return s.instruction }

func snoozeDelivery(delay time.Duration, cause error) error {
	return deliverySnooze{instruction: river.JobSnooze(delay), reason: cause}
}

var errDeliveryResourceBusy = errors.New("delivery resource is busy")

func describeDeliveryCause(err error) deliverydiagnostic.Facts {
	primary, cleanup := deliverydiagnostic.SplitCleanup(err)
	if cleanup != nil {
		facts := describeDeliveryCause(primary)
		if facts.Cleanup == nil {
			// Only the primary and one explicitly secondary failure are kept.
			secondary := describeDeliveryCause(cleanup)
			secondary.Cleanup = nil
			secondary.Impact = deliverydiagnostic.ImpactFailed
			secondary.FillMissing(deliverydiagnostic.Facts{Action: deliverydiagnostic.ActionCleanup, Stage: deliverydiagnostic.StageCleaningUp})
			facts.Cleanup = &secondary
		}
		return facts
	}

	var failedPublication publicationDeliveryFailure
	if errors.As(err, &failedPublication) {
		facts := describeDeliveryCause(failedPublication.error)
		facts.Impact, facts.RetryCondition = deliverydiagnostic.ImpactFailed, ""
		if facts.NextStep == deliverydiagnostic.NextWait {
			facts.NextStep = ""
		}
		return facts
	}

	facts := deliverydiagnostic.FactsOf(err)
	var snoozed deliverySnooze
	if errors.As(err, &snoozed) {
		cause := describeDeliveryCause(snoozed.reason)
		if cause.Reason == "reason_unknown" && facts.Reason != "" {
			cause.Reason = facts.Reason
		}
		cause.FillMissing(facts)
		return cause.Safe()
	}
	providerReason, status := deliveryProviderFailure(err)
	facts.FillMissing(deliverydiagnostic.Facts{
		HTTPStatus:     status,
		SQLState:       deliverydiagnostic.SQLStateOf(err),
		DatabaseAction: deliverydiagnostic.DatabaseActionOf(err),
		OSCode:         deliverydiagnostic.OSCodeOf(err),
	})
	if facts.Reason == "" {
		facts.Reason = classifyDeliveryCause(err)
	}
	if facts.Reason == "" && deliverydiagnostic.KnownReason(providerReason) {
		facts.Reason = providerReason
	}
	if facts.Reason == "" {
		facts.Reason = deliveryDomainReason(err)
	}
	if facts.Reason == "" {
		facts.Reason = "reason_unknown"
	}
	return facts.Safe()
}

func deliveryProviderFailure(err error) (code string, status int) {
	if code, status := service.ProviderRetryDiagnostic(err); code != "" {
		return code, status
	}
	var lrclibFailure *lrclib.RequestError
	var responseFailure interface{ ProviderHTTPStatus() int }
	var providerFailure provideractivity.ResponseFailure
	switch {
	case errors.As(err, &lrclibFailure):
		return "http_status", lrclibFailure.StatusCode
	case errors.As(err, &responseFailure):
		return "http_status", responseFailure.ProviderHTTPStatus()
	case errors.As(err, &providerFailure):
		return providerFailure.Code, 0
	}
	code, status, _ = musicbrainz.FailureDiagnostic(err)
	switch code {
	case "not_found":
		return "provider_result_missing", status
	case "network_failure":
		return "network_error", 0
	case "invalid_response", "empty_response":
		return code, 0
	default:
		return code, status
	}
}

func deliveryDomainReason(err error) string {
	switch {
	case errors.Is(err, service.ErrPublicationExecutionPanic):
		return "worker_panic"
	case errors.Is(err, persistence.ErrPublicationProjectionBusy):
		return "database_contention"
	case errors.Is(err, service.ErrAutomaticAlbumNamespaceUnavailable):
		return "filesystem_error"
	case errors.Is(err, persistence.ErrCoverArtOriginalRequestNotDue):
		return "provider_cooldown"
	case errors.Is(err, service.ErrAutomaticAlbumCurrentPositionBusy):
		return "album_position_busy"
	// Quota and writer lock contention also wrap ErrPublicationStagingBusy.
	case errors.Is(err, service.ErrPublicationStagingQuotaLocked):
		return "publication_staging_quota_locked"
	case errors.Is(err, service.ErrPublicationStagingWriterBusy):
		return "publication_staging_writer_busy"
	case errors.Is(err, service.ErrPublicationStagingBusy):
		return "publication_staging_capacity_full"
	case errors.Is(err, persistence.ErrAutomaticAlbumInvalidLookup):
		return "invalid_input"
	case errors.Is(err, errDeliveryResourceBusy),
		errors.Is(err, persistence.ErrPublicationAdmissionBusy),
		errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy),
		errors.Is(err, persistence.ErrPreparedPublicationInstallPending),
		errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending),
		errors.Is(err, persistence.ErrToolInstallationActive),
		errors.Is(err, persistence.ErrToolsRootMoveActive),
		errors.Is(err, persistence.ErrArtistDiscographyBusy):
		return "resource_busy"
	case errors.Is(err, persistence.ErrPublicationSlotClaimLost):
		// The position must replan, but the slot also checks ownership.
		return "reason_unknown"
	case errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh),
		errors.Is(err, persistence.ErrMatchingArtistHeaderInputsChanged),
		errors.Is(err, persistence.ErrCurrentArtistWakeInputsChanged),
		errors.Is(err, persistence.ErrIncomingGroupingConflict),
		errors.Is(err, persistence.ErrIncomingMatchConflict),
		errors.Is(err, service.ErrMatchingGroupingDirty),
		errors.Is(err, service.ErrAutomaticAlbumCurrentInputsChanged),
		errors.Is(err, persistence.ErrPublicationAdmissionInputsChanged),
		errors.Is(err, persistence.ErrPublicationAssetInputsChanged),
		errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged),
		errors.Is(err, persistence.ErrSourceAnalysisStale),
		errors.Is(err, service.ErrSourceAnalysisInputChanged):
		return "inputs_changed"
	case errors.Is(err, service.ErrIncomingMatchingReconciliationDeferred),
		errors.Is(err, service.ErrAutomaticAlbumCurrentSourcePending),
		errors.Is(err, service.ErrProviderArtworkPending),
		errors.Is(err, persistence.ErrMatchingRecheckMovedOutputPending):
		return "dependency_pending"
	case errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverUnavailable):
		return "provider_result_missing"
	case errors.Is(err, service.ErrInvalidMatchingAcquisitionResponse):
		return "invalid_response"
	default:
		return ""
	}
}
