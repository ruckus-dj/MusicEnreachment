package jobs

import (
	"errors"
	"time"

	"github.com/riverqueue/river"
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

func deliveryProviderFailure(err error) (code string, status int) {
	var snoozed deliverySnooze
	if errors.As(err, &snoozed) {
		err = snoozed.reason
	}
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
	case errors.Is(err, errDeliveryResourceBusy),
		errors.Is(err, persistence.ErrPreparedPublicationInstallPending),
		errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending),
		errors.Is(err, service.ErrPublicationStagingBusy),
		errors.Is(err, persistence.ErrToolInstallationActive),
		errors.Is(err, persistence.ErrToolsRootMoveActive),
		errors.Is(err, persistence.ErrArtistDiscographyBusy),
		errors.Is(err, service.ErrAutomaticAlbumCurrentPositionBusy):
		return "resource_busy"
	case errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh),
		errors.Is(err, service.ErrMatchingGroupingDirty),
		errors.Is(err, service.ErrAutomaticAlbumCurrentInputsChanged),
		errors.Is(err, persistence.ErrPublicationAdmissionConflict),
		errors.Is(err, persistence.ErrPublicationAssetInputsChanged),
		errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged),
		errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale),
		errors.Is(err, persistence.ErrSourceAnalysisStale),
		errors.Is(err, service.ErrSourceAnalysisInputChanged):
		return "inputs_changed"
	case errors.Is(err, service.ErrIncomingMatchingReconciliationDeferred),
		errors.Is(err, service.ErrAutomaticAlbumCurrentSourcePending),
		errors.Is(err, service.ErrProviderArtworkPending),
		errors.Is(err, persistence.ErrMatchingRecheckMovedOutputPending):
		return "dependency_pending"
	case errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverUnavailable),
		errors.Is(err, persistence.ErrAutomaticAlbumFirstLyricsUnavailable):
		return "provider_result_missing"
	case errors.Is(err, service.ErrInvalidMatchingAcquisitionResponse):
		return "invalid_response"
	default:
		return ""
	}
}
