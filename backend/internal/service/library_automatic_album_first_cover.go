package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type automaticFirstCoverRepository interface {
	ReadAutomaticAlbumCurrentCover(context.Context, *persistence.LibraryFirstPublicationContext) (bool, error)
	ReadPublicationAutoAlbumDelivery(context.Context, uuid.UUID, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error)
	EnqueueAutomaticAlbumFirstCover(context.Context, persistence.PublicationAutoAlbumRequest, uuid.UUID, uuid.UUID, persistence.RiverInserter) (bool, error)
}

type automaticFirstCoverAcquirer interface {
	AcquireAutomaticFirstCover(context.Context, uuid.UUID, uuid.UUID) error
}

// ErrAutomaticFirstCoverProviderUnresolved marks only the provider lookup
// phase. An error preparing a manual or saved image is never provider absence.
var ErrAutomaticFirstCoverProviderUnresolved = errors.New("exact provider front artwork is unresolved")

func (service *LibraryPublications) PrepareAutomaticAlbumFirstCover(ctx context.Context, args persistence.AutomaticAlbumFirstCoverArgs) error {
	return service.prepareAutomaticAlbumFirstCover(ctx, args, args.Fallback)
}

func (service *LibraryPublications) FallbackAutomaticAlbumFirstCover(ctx context.Context, args persistence.AutomaticAlbumFirstCoverArgs) error {
	return service.prepareAutomaticAlbumFirstCover(ctx, args, true)
}

func (service *LibraryPublications) prepareAutomaticAlbumFirstCover(ctx context.Context, args persistence.AutomaticAlbumFirstCoverArgs, fallback bool) error {
	repository, ok := service.repository.(automaticFirstCoverRepository)
	contexts, canRead := service.repository.(firstPublicationContextReader)
	acquirer, canAcquire := service.artwork.(automaticFirstCoverAcquirer)
	if !ok || !canRead || !canAcquire {
		return errors.New("automatic first cover acquisition is unavailable")
	}
	request, err := repository.ReadPublicationAutoAlbumDelivery(ctx, args.ApplyOperationID, args.Delivery)
	if errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale) {
		return nil
	}
	if err != nil || request == nil {
		return err
	}
	if request.ReleaseID != args.ReleaseID || len(request.PositionWorkIDs(args.PositionID)) == 0 {
		return nil
	}
	current, err := contexts.ReadLibraryFirstPublicationContext(ctx, args.ReleaseID, args.PositionID)
	if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
		return nil
	}
	if err != nil || current == nil {
		return err
	}
	if current.ArtworkEditionMBID != args.EditionID {
		return nil
	}
	ready, err := repository.ReadAutomaticAlbumCurrentCover(ctx, current)
	if err != nil || ready {
		return err
	}
	acquire := acquirer.AcquireAutomaticFirstCover
	if fallback {
		fallbackAcquirer, ok := service.artwork.(interface {
			AcquireAutomaticFirstFallbackCover(context.Context, uuid.UUID, uuid.UUID) error
		})
		if !ok {
			return errors.New("automatic first cover fallback is unavailable")
		}
		acquire = fallbackAcquirer.AcquireAutomaticFirstFallbackCover
	}
	if err := acquire(ctx, args.ReleaseID, args.EditionID); err != nil {
		if errors.Is(err, persistence.ErrPublicationAlbumEditionChanged) {
			return nil
		}
		return err
	}
	current, err = contexts.ReadLibraryFirstPublicationContext(ctx, args.ReleaseID, args.PositionID)
	if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
		return nil
	}
	if err != nil || current == nil {
		return err
	}
	if current.ArtworkEditionMBID != args.EditionID {
		return nil
	}
	ready, err = repository.ReadAutomaticAlbumCurrentCover(ctx, current)
	if err != nil {
		return err
	}
	if !ready {
		if current.EffectiveCoverInput.Derivative.State == persistence.PublicationCoverDerivativeUnusable {
			return persistence.ErrAutomaticAlbumFirstCoverUnavailable
		}
		return ErrProviderArtworkPending
	}
	return nil
}

// AcquireAutomaticFirstCover resolves the exact front for linked editions and
// ranks saved sources directly for local editions. It never promotes drafts.
func (service *ProviderArtwork) AcquireAutomaticFirstCover(ctx context.Context, releaseID, editionID uuid.UUID) error {
	return service.acquireAutomaticFirstCover(ctx, releaseID, editionID, false)
}

// AcquireAutomaticFirstFallbackCover never writes provider status. It commits
// a distinct release cover decision after the live job exhausts its retries.
func (service *ProviderArtwork) AcquireAutomaticFirstFallbackCover(ctx context.Context, releaseID, editionID uuid.UUID) error {
	return service.acquireAutomaticFirstCover(ctx, releaseID, editionID, true)
}

func (service *ProviderArtwork) acquireAutomaticFirstCover(ctx context.Context, releaseID, editionID uuid.UUID, fallback bool) error {
	mbid := editionID.String()
	current, linked, err := service.store.ReadReleaseMusicBrainzReleaseID(ctx, releaseID)
	if err != nil {
		return err
	}
	if linked != (editionID != uuid.Nil) || linked && current != mbid {
		return persistence.ErrPublicationAlbumEditionChanged
	}
	cover, err := service.store.ReadReleaseCover(ctx, releaseID)
	if err != nil {
		return err
	}
	if cover.Mode == "manual" {
		if cover.SelectedGeneration == nil {
			return persistence.ErrAutomaticAlbumFirstCoverUnavailable
		}
		return service.ensureSelectedCoverDerivative(ctx, releaseID)
	}
	if editionID == uuid.Nil {
		return service.acquireAutomaticFirstSavedCover(ctx, releaseID, editionID, cover, savedCoverDefault)
	}
	if !fallback {
		if err := service.EnsureFront(coverart.WithFirstCoverPriority(ctx), mbid); err != nil {
			return fmt.Errorf("%w: %w", ErrAutomaticFirstCoverProviderUnresolved, err)
		}
	}
	front, err := service.store.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil {
		return err
	}
	order, err := service.coverOrder(ctx)
	if err != nil {
		return err
	}
	switch front.Status {
	case persistence.CoverArtArchiveFrontAbsent:
		evidence, err := service.store.ReadCoverArtArchiveRelease(ctx, mbid)
		if err != nil {
			return err
		}
		if front.Checked && evidence.FrontStatus == persistence.CoverArtArchiveFrontAbsent &&
			!shouldCheckProviderFront(evidence, order, time.Now()) {
			return service.acquireAutomaticFirstSavedCover(ctx, releaseID, editionID, cover, savedCoverDefault)
		}
	case persistence.CoverArtArchiveFrontPresent:
		if front.MIME == nil || len(front.Data) == 0 {
			return ErrProviderArtworkPending
		}
		return service.selectAutomaticFirstProviderCover(ctx, releaseID, editionID, cover, front)
	}
	if len(order) == 0 {
		// Commit readiness for this release only. The edition remains eligible
		// for a real provider check as soon as a provider is enabled.
		return service.acquireAutomaticFirstSavedCover(ctx, releaseID, editionID, cover, savedCoverProvidersDisabled)
	}
	if fallback {
		return service.acquireAutomaticFirstSavedCover(ctx, releaseID, editionID, cover, savedCoverRetriesExhausted)
	}
	return fmt.Errorf("%w: %w", ErrAutomaticFirstCoverProviderUnresolved, ErrProviderArtworkPending)
}

func (service *ProviderArtwork) selectAutomaticFirstProviderCover(ctx context.Context, releaseID, editionID uuid.UUID, cover persistence.ReleaseCover, front persistence.CoverArtArchiveFront) error {
	if cover.SelectedGeneration != nil {
		if string(cover.SelectedSHA256) == string(front.SHA256) {
			return service.ensureSelectedCoverDerivative(ctx, releaseID)
		}
	}
	writer, ok := service.store.(interface {
		SelectAutomaticFirstCover(context.Context, uuid.UUID, uuid.UUID, int64, []byte, string) error
	})
	if !ok {
		return errors.New("automatic first cover selection is unavailable")
	}
	if err := ensurePublicationCoverDerivative(ctx, service.derivatives, front.Data); err != nil {
		return err
	}
	return writer.SelectAutomaticFirstCover(ctx, releaseID, editionID, cover.Revision, front.Data, *front.MIME)
}

type savedCoverReason uint8

const (
	savedCoverDefault savedCoverReason = iota
	savedCoverRetriesExhausted
	savedCoverProvidersDisabled
)

func (service *ProviderArtwork) acquireAutomaticFirstSavedCover(ctx context.Context, releaseID, editionID uuid.UUID, cover persistence.ReleaseCover, reason savedCoverReason) error {
	fallback := reason != savedCoverDefault
	store, ok := service.store.(interface {
		ReadReleaseCoverCandidates(context.Context, uuid.UUID) (*persistence.ReleaseCoverCandidates, error)
		SelectAutomaticFirstSourceCover(context.Context, uuid.UUID, uuid.UUID, int64, persistence.AutomaticSourceCoverDecision, []byte, string) error
	})
	if !ok {
		return errors.New("automatic first saved cover selection is unavailable")
	}
	candidates, err := store.ReadReleaseCoverCandidates(ctx, releaseID)
	if err != nil {
		return err
	}
	if candidates == nil || (candidates.MusicBrainzMBID != nil) != (editionID != uuid.Nil) ||
		candidates.MusicBrainzMBID != nil && !strings.EqualFold(*candidates.MusicBrainzMBID, editionID.String()) {
		return persistence.ErrPublicationAlbumEditionChanged
	}
	ranked, err := resolveLocalReleaseCover(ctx, candidates.Candidates)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !fallback {
			return fmt.Errorf("%w: %w", persistence.ErrAutomaticAlbumFirstCoverUnavailable, err)
		}
	}
	if ranked.Source == "" {
		if len(candidates.CoverErrors) != 0 && !fallback {
			return persistence.ErrAutomaticAlbumFirstCoverUnavailable
		}
		if cover.SelectedGeneration == nil && !fallback {
			// The dispatcher still proves definitive empty source evidence.
			return nil
		}
	} else if err := ensurePublicationCoverDerivative(ctx, service.derivatives, ranked.Data); err != nil {
		return err
	}
	decision := persistence.AutomaticSourceCoverDecision{
		Version: 1, EditionMBID: editionID, CandidateSetSHA256: persistence.ReleaseCoverCandidateSetSHA256(candidates.Candidates), MetadataResultID: ranked.CandidateID,
	}
	if fallback {
		decision.Version = persistence.AutomaticSourceCoverProviderFallback
		decision.ProvidersDisabled = reason == savedCoverProvidersDisabled
	}
	return store.SelectAutomaticFirstSourceCover(ctx, releaseID, editionID, cover.Revision, decision, ranked.Data, ranked.MIME)
}
