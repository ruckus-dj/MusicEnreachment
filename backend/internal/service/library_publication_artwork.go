package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// ErrPublicationArtwork marks first-publication artwork that is pending,
// temporarily unavailable, or failed. It is deliberately distinct from a
// definitive Cover Art Archive absence or an absent saved source cover: callers
// must not turn this error into "publish without a cover".
var ErrPublicationArtwork = errors.New("publication artwork is not ready")

// ErrPublicationArtworkPrepared means an explicit action changed the cover
// authority after the preview. The caller must display a fresh preview.
var ErrPublicationArtworkPrepared = errors.New("publication artwork changed during preparation")

func publicationCoverDerivativePending(input persistence.PublicationAttemptCoverInput) bool {
	return input.State == "value" && input.Derivative.State == ""
}

func (service *LibraryPublications) prepareSelectedCoverDerivative(ctx context.Context, data []byte) error {
	if service.coverDerivatives == nil {
		return fmt.Errorf("%w: cover preparation is unavailable", ErrPublicationArtwork)
	}
	if err := service.coverDerivatives.Ensure(ctx, data); err != nil {
		return fmt.Errorf("%w: %w", ErrPublicationArtwork, err)
	}
	return nil
}

// LibraryPublicationArtworkState is the stable status vocabulary for the
// upcoming UI contract. Ready and absent both permit publication; pending and
// unavailable are retryable; current_transfer is an explicit scope statement,
// not a silent absence claim.
const (
	LibraryPublicationArtworkStateReady           = "ready"
	LibraryPublicationArtworkStateAbsent          = "absent"
	LibraryPublicationArtworkStatePending         = "pending"
	LibraryPublicationArtworkStateUnavailable     = "unavailable"
	LibraryPublicationArtworkStateNotLinked       = "not_linked"
	LibraryPublicationArtworkStateCurrentTransfer = "current_transfer"
)

// LibraryPublicationArtworkStatus is the bounded status the UI may render. A
// retryable status means publication admission remains blocked; it is never a
// no-cover success.
type LibraryPublicationArtworkStatus struct {
	State       string `json:"state"`
	Retryable   bool   `json:"retryable"`
	WarningCode string `json:"warning_code,omitempty"`
}

// PublicationArtworkStatusFromError maps the service error boundary onto the UI
// status vocabulary. A nil error means preparation returned successfully and
// cover presence must be read from the effective cover authority.
func PublicationArtworkStatusFromError(err error) LibraryPublicationArtworkStatus {
	switch {
	case err == nil:
		return LibraryPublicationArtworkStatus{State: LibraryPublicationArtworkStateReady}
	case errors.Is(err, ErrProviderArtworkPending):
		return LibraryPublicationArtworkStatus{State: LibraryPublicationArtworkStatePending, Retryable: true, WarningCode: "artwork_pending"}
	case errors.Is(err, ErrPublicationArtwork):
		return LibraryPublicationArtworkStatus{State: LibraryPublicationArtworkStateUnavailable, Retryable: true, WarningCode: "artwork_unavailable"}
	default:
		return LibraryPublicationArtworkStatus{State: LibraryPublicationArtworkStateUnavailable, Retryable: true, WarningCode: "artwork_failed"}
	}
}

type publicationArtworkPreparer interface {
	PrepareForPublication(context.Context, uuid.UUID) error
	PrepareForAutomaticAlbum(context.Context, uuid.UUID, uuid.UUID) error
}

// PublicationAlbumArtworkRequiredError asks the album worker to persist a
// handoff to the shared cover job instead of retrying admission while it waits.
type PublicationAlbumArtworkRequiredError struct {
	ReleaseMBID string
}

func (*PublicationAlbumArtworkRequiredError) Error() string { return ErrProviderArtworkPending.Error() }

func (*PublicationAlbumArtworkRequiredError) Unwrap() error { return ErrProviderArtworkPending }

// WithPublicationArtwork installs the artwork preparation service.
func (service *LibraryPublications) WithPublicationArtwork(artwork publicationArtworkPreparer) *LibraryPublications {
	service.artwork = artwork
	return service
}

// preparePublicationArtwork prepares first-publication artwork and classifies
// every failure as ErrPublicationArtwork. A pending or temporarily unavailable
// provider answer therefore blocks admission instead of silently degrading to
// the no-cover publication path. Definitive absence is reported by the primary
// service as success, not as an error.
func (service *LibraryPublications) preparePublicationArtwork(ctx context.Context, releaseID uuid.UUID) error {
	if service == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if releaseID == uuid.Nil {
		return persistence.ErrPublicationAdmissionConflict
	}
	if service.artwork != nil {
		if err := service.artwork.PrepareForPublication(ctx, releaseID); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("%w: %w", ErrPublicationArtwork, err)
		}
	}
	return nil
}
