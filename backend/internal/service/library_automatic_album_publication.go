package service

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// ErrPublicationAlbumCoverChanged lets the album delivery retry under the
// current selection without silently dropping the remaining positions.
var ErrPublicationAlbumCoverChanged = errors.New("automatic album cover selection changed")

type preparedAutomaticAlbum struct {
	request     persistence.PublicationAutoAlbumRequest
	editionMBID uuid.UUID
	cover       persistence.EffectiveReleaseCoverSummary
}

func sameAlbumCoverSelection(left, right persistence.EffectiveReleaseCoverSummary) bool {
	if left.State != right.State {
		return false
	}
	if left.Generation == nil || right.Generation == nil {
		return left.Generation == right.Generation
	}
	return *left.Generation == *right.Generation
}

func firstPublicationAutomaticChoice(snapshot *persistence.LibraryFirstPublicationContext, format publication.AudioPublicationFormat, album *persistence.PublicationAutoAlbumRequest, positionID uuid.UUID) (FirstPublicationSourceChoice, error) {
	if album == nil || snapshot == nil {
		return automaticFirstSourceChoice(snapshot, format)
	}
	allowed := album.PositionWorkIDs(positionID)
	if len(allowed) == 0 {
		return FirstPublicationSourceChoice{}, persistence.ErrPublicationAdmissionConflict
	}
	filtered := *snapshot
	filtered.Sources = make([]persistence.FirstPublicationSource, 0, len(snapshot.Sources))
	for _, source := range snapshot.Sources {
		if !slices.Contains(allowed, source.Input.WorkID) {
			continue
		}
		association := slices.IndexFunc(snapshot.SourceAssociations, func(candidate persistence.PublicationSourceAssociation) bool {
			return candidate.ID == source.AssociationID
		})
		if association < 0 || snapshot.SourceAssociations[association].DecisionMethod != "automatic" {
			continue
		}
		// Unattended admission must not replace an already-selected source.
		if slices.ContainsFunc(snapshot.SourceAssociations, func(candidate persistence.PublicationSourceAssociation) bool {
			return candidate.Selected && candidate.ID != source.AssociationID
		}) {
			continue
		}
		filtered.Sources = append(filtered.Sources, source)
	}
	return automaticFirstSourceChoice(&filtered, format)
}

func (service *LibraryPublications) AdmitAutomaticAlbum(ctx context.Context, request persistence.PublicationAutoAlbumRequest) error {
	// A complete matching layout can still contain a position requiring a
	// manual stream/quality choice. Establish automatic source availability
	// for the whole edition before any per-position admission can enqueue.
	if err := ctx.Err(); err != nil {
		return err
	}
	if service == nil || service.repository == nil {
		return nil
	}
	repository, ok := service.repository.(firstPublicationContextReader)
	settings, canPlan := service.settings.(firstPublicationFormatSettings)
	if !ok || !canPlan {
		return nil
	}
	runtime, err := settings.ReadPublicationPlanningSettings(ctx)
	if err != nil {
		return err
	}
	var coverContext *persistence.LibraryFirstPublicationContext
	for _, position := range request.Scope {
		snapshot, err := repository.ReadLibraryFirstPublicationContext(ctx, request.ReleaseID, position.PositionID)
		if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if snapshot == nil || snapshot.Library == nil || snapshot.Library.ActiveEpoch != request.OutputEpoch {
			return nil
		}
		if snapshot.Library.Current == nil {
			if _, err := firstPublicationAutomaticChoice(snapshot, publication.AudioPublicationFormat(runtime.PublicationFormat), &request, position.PositionID); err != nil {
				return nil
			}
			// The release-level artwork authority is shared, so any eligible
			// position can prepare it. An active attempt on the first position
			// must not hide a later eligible one.
			if coverContext == nil && firstPublicationCoverPreparationEligible(snapshot) {
				coverContext = snapshot
			}
		}
	}
	if coverContext == nil {
		return nil
	}
	// No network work starts in this pool. A missing exact-edition result
	// hands the album intent to the shared cover worker before any position
	// is admitted. A resumed album always reads and checks its inputs again.
	edition := coverContext.ArtworkEditionMBID
	if service.artwork == nil {
		if edition != uuid.Nil {
			return errors.New("automatic album artwork preparation is unavailable")
		}
	} else {
		if err := service.artwork.PrepareForAutomaticAlbum(ctx, request.ReleaseID, edition); err != nil {
			return err
		}
	}
	// Pin one cover authority for the whole loop. Per-position admission
	// still rechecks the choice in its own transaction.
	fresh, err := repository.ReadLibraryFirstPublicationContext(ctx, request.ReleaseID, coverContext.Library.PositionID)
	if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if fresh == nil || fresh.Library == nil || fresh.Library.ActiveEpoch != request.OutputEpoch {
		return nil
	}
	if fresh.ArtworkEditionMBID != edition {
		return persistence.ErrPublicationAlbumEditionChanged
	}
	prepared := preparedAutomaticAlbum{request: request, editionMBID: edition, cover: fresh.EffectiveCover}
	for _, position := range request.Scope {
		_, err := service.admitFirstWithReceipt(ctx, request.ReleaseID, position.PositionID, "", request.OutputEpoch, nil, nil, &prepared)
		if errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged) {
			return &PublicationAlbumArtworkRequiredError{ReleaseMBID: edition.String()}
		}
		if err == nil || errors.Is(err, persistence.ErrPublicationAdmissionConflict) || errors.Is(err, persistence.ErrPublicationPositionNotFound) {
			continue
		}
		return err
	}
	return nil
}
