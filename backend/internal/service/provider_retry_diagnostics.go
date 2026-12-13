package service

import (
	"context"
	"errors"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

// providerRetryError retains only a known diagnostic at the boundary with the
// delivery system. Its error string is safe outside a River worker too.
type providerRetryError struct {
	cause  error // Only needed to preserve River's snooze instruction.
	code   string
	status int
	safe   string
}

func (failure providerRetryError) Error() string { return failure.safe }
func (failure providerRetryError) Unwrap() error { return failure.cause }

// ProviderRetryDiagnostic reports the cause of an explicit provider deferral
// or retry. It never interprets arbitrary error text.
func ProviderRetryDiagnostic(err error) (code string, httpStatus int) {
	var failure providerRetryError
	if errors.As(err, &failure) {
		return failure.code, failure.status
	}
	return "", 0
}

func musicBrainzRetryError(ctx context.Context, cause error, safe string) error {
	code, status, _ := musicbrainz.FailureDiagnostic(cause)
	switch code {
	case "admission_deadline":
		code, _ = musicBrainzAdmissionDiagnostic(provideractivity.FailedStage(ctx))
	case "network_failure":
		code = "network_error"
	case "":
		code = "provider_unavailable"
	}
	return deliverydiagnostic.WithFacts(providerRetryError{code: code, status: status, safe: safe}, deliverydiagnostic.FactsOf(cause))
}

func musicBrainzAdmissionDiagnostic(stage provideractivity.Stage) (code, safe string) {
	switch stage {
	case provideractivity.StageWaitingHTTPSlot:
		return "http_slot_deadline", "The MusicBrainz lookup timed out waiting for an HTTP slot."
	case provideractivity.StageWaitingRateLimit:
		return "rate_limit_deadline", "The MusicBrainz lookup timed out waiting for the rate limit."
	default:
		return "admission_deadline", musicBrainzLookupAdmissionTimeoutMessage
	}
}
