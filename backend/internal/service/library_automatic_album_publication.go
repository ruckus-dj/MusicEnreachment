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
	position    *persistence.AutomaticAlbumPositionAdmission
}

// ErrAutomaticAlbumPrerequisitesPending means the planning delivery finished
// and the grant now belongs to its exact prerequisite and position deliveries.
var ErrAutomaticAlbumPrerequisitesPending = errors.New("automatic album position prerequisites scheduled")

type automaticAlbumPrerequisiteRepository interface {
	BeginAutomaticAlbumPrerequisites(context.Context, persistence.PublicationAutoAlbumRequest, []persistence.AutomaticAlbumPositionInput, persistence.RiverInserter) error
	MarkAutomaticAlbumCoverReady(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, persistence.RiverInserter) error
}

type automaticAlbumReadyPositionRepository interface {
	ReadPublicationAutoAlbumDelivery(context.Context, uuid.UUID, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error)
	ReadAutomaticAlbumReadyPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) (*persistence.AutomaticAlbumReadyPosition, error)
	RearmAutomaticAlbumCover(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution, uuid.UUID, persistence.RiverInserter) error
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
	inputs := make([]persistence.AutomaticAlbumPositionInput, 0, len(request.Scope))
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
			choice, err := firstPublicationAutomaticChoice(snapshot, publication.AudioPublicationFormat(runtime.PublicationFormat), &request, position.PositionID)
			if err != nil {
				return nil
			}
			// The release-level artwork authority is shared, so any eligible
			// position can prepare it. An active attempt on the first position
			// must not hide a later eligible one.
			if firstPublicationCoverPreparationEligible(snapshot) {
				if coverContext == nil {
					coverContext = snapshot
				}
				source := firstPublicationSourceForChoice(snapshot, choice)
				if source == nil {
					return persistence.ErrPublicationAdmissionConflict
				}
				if len(inputs) == 0 {
					if verifier, ok := service.repository.(interface {
						VerifyAutomaticAlbumPrerequisites(context.Context, persistence.PublicationAutoAlbumRequest, uuid.UUID, persistence.PublicationSourceSelection) error
					}); ok {
						if err := verifier.VerifyAutomaticAlbumPrerequisites(ctx, request, position.PositionID, source.Selection); err != nil {
							if errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
								return nil
							}
							return err
						}
					}
				}
				capture, err := automaticAlbumLyricsCapture(snapshot, source, runtime.LRCLIBEnabled)
				if err != nil {
					return err
				}
				inputs = append(inputs, capture)
			}
		}
	}
	if coverContext == nil {
		return nil
	}
	prerequisites, ok := service.repository.(automaticAlbumPrerequisiteRepository)
	if !ok {
		return errors.New("automatic album prerequisites repository is unavailable")
	}
	// Commit the lyrics deliveries before checking the cover. The provider
	// workers can run independently; neither waits in the other's queue.
	if err := prerequisites.BeginAutomaticAlbumPrerequisites(ctx, request, inputs, service.river); err != nil {
		return err
	}
	edition := coverContext.ArtworkEditionMBID
	if err := service.prepareAutomaticAlbumCover(ctx, request.ReleaseID, edition); err != nil {
		return err
	}
	if err := prerequisites.MarkAutomaticAlbumCoverReady(ctx, request.ApplyOperationID, request.Delivery, edition, service.river); err != nil {
		return err
	}
	return ErrAutomaticAlbumPrerequisitesPending
}

func firstPublicationSourceForChoice(snapshot *persistence.LibraryFirstPublicationContext, choice FirstPublicationSourceChoice) *persistence.FirstPublicationSource {
	for i := range snapshot.Sources {
		source := &snapshot.Sources[i]
		if source.Selection.LocationID == choice.LocationID && source.Selection.MediaVariantID == choice.MediaVariantID && source.Quality.StreamIndex == choice.StreamIndex {
			return source
		}
	}
	return nil
}

func (service *LibraryPublications) prepareAutomaticAlbumCover(ctx context.Context, releaseID, edition uuid.UUID) error {
	if service.artwork != nil {
		return service.artwork.PrepareForAutomaticAlbum(ctx, releaseID, edition)
	}
	if edition != uuid.Nil {
		return errors.New("automatic album artwork preparation is unavailable")
	}
	return nil
}

// AdmitAutomaticAlbumPosition consumes exactly one position whose cover and
// lyrics are both ready. The admission transaction re-proves those inputs.
func (service *LibraryPublications) AdmitAutomaticAlbumPosition(ctx context.Context, args persistence.AutomaticAlbumPositionArgs, execution persistence.AutomaticAlbumJobExecution) error {
	positions, ok := service.repository.(automaticAlbumReadyPositionRepository)
	repository, canRead := service.repository.(firstPublicationContextReader)
	if !ok || !canRead {
		return errors.New("automatic album position repository is unavailable")
	}
	ready, err := positions.ReadAutomaticAlbumReadyPosition(ctx, args, execution)
	if err != nil || ready == nil {
		return err
	}
	request, err := positions.ReadPublicationAutoAlbumDelivery(ctx, args.ApplyOperationID, args.Delivery)
	if err != nil || request == nil {
		return err
	}
	snapshot, err := repository.ReadLibraryFirstPublicationContext(ctx, request.ReleaseID, args.PositionID)
	if err != nil {
		return err
	}
	if !firstPublicationCoverPreparationEligible(snapshot) || snapshot.Library.ActiveEpoch != request.OutputEpoch {
		return nil
	}
	planning, ok := service.settings.(firstPublicationFormatSettings)
	if !ok {
		return errors.New("publication planning settings are unavailable")
	}
	runtime, err := planning.ReadPublicationPlanningSettings(ctx)
	if err != nil {
		return err
	}
	choice, err := firstPublicationAutomaticChoice(snapshot, publication.AudioPublicationFormat(runtime.PublicationFormat), request, args.PositionID)
	if err != nil {
		return err
	}
	source := firstPublicationSourceForChoice(snapshot, choice)
	if source == nil {
		return persistence.ErrPublicationAdmissionConflict
	}
	capture, err := automaticAlbumLyricsCapture(snapshot, source, runtime.LRCLIBEnabled)
	if err != nil {
		return err
	}
	if capture.Fingerprint != ready.Input.Fingerprint {
		return persistence.ErrPublicationAdmissionConflict
	}
	edition := snapshot.ArtworkEditionMBID
	if err := service.prepareAutomaticAlbumCover(ctx, request.ReleaseID, edition); err != nil {
		var required *PublicationAlbumArtworkRequiredError
		if errors.As(err, &required) && required.ReleaseMBID == edition.String() {
			return positions.RearmAutomaticAlbumCover(ctx, args, execution, edition, service.river)
		}
		return err
	}
	fresh, err := repository.ReadLibraryFirstPublicationContext(ctx, request.ReleaseID, args.PositionID)
	if err != nil {
		return err
	}
	if !firstPublicationCoverPreparationEligible(fresh) || fresh.Library.ActiveEpoch != request.OutputEpoch {
		return nil
	}
	if fresh.ArtworkEditionMBID != edition {
		return persistence.ErrPublicationAlbumEditionChanged
	}
	prepared := preparedAutomaticAlbum{
		request: *request, editionMBID: edition, cover: fresh.EffectiveCover,
		position: &persistence.AutomaticAlbumPositionAdmission{Execution: execution, Fingerprint: ready.Input.Fingerprint, Lyrics: ready.Lyrics},
	}
	_, err = service.admitFirstWithReceipt(ctx, request.ReleaseID, args.PositionID, "", request.OutputEpoch, nil, nil, &prepared)
	return err
}
