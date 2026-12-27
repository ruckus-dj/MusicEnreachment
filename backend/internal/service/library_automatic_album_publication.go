package service

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type preparedAutomaticAlbum struct {
	request  persistence.PublicationAutoAlbumRequest
	cover    persistence.EffectiveReleaseCoverSummary
	position *persistence.AutomaticAlbumPositionAdmission
}

// automaticAlbumInputChange carries a fixed log code alongside the existing
// error. It is not part of the persisted delivery diagnostic or retry policy.
type automaticAlbumInputChange struct {
	cause  error
	reason string
}

func (err automaticAlbumInputChange) Error() string { return err.cause.Error() }
func (err automaticAlbumInputChange) Unwrap() error { return err.cause }

// ErrAutomaticAlbumPrerequisitesPending means exact child deliveries own the grant.
var ErrAutomaticAlbumPrerequisitesPending = errors.New("automatic album position prerequisites scheduled")

type automaticAlbumReadyPositionRepository interface {
	ReadPublicationAutoAlbumDelivery(context.Context, uuid.UUID, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error)
	ReadAutomaticAlbumReadyPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) (*persistence.AutomaticAlbumReadyPosition, error)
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
	choice, _, err := firstPublicationAutomaticChoiceWithReason(snapshot, format, album, positionID)
	return choice, err
}

func firstPublicationAutomaticChoiceWithReason(snapshot *persistence.LibraryFirstPublicationContext, format publication.AudioPublicationFormat, album *persistence.PublicationAutoAlbumRequest, positionID uuid.UUID) (FirstPublicationSourceChoice, string, error) {
	if album == nil || snapshot == nil {
		return automaticFirstSourceChoiceWithReason(snapshot, format)
	}
	allowed := album.PositionWorkIDs(positionID)
	if len(allowed) == 0 {
		return FirstPublicationSourceChoice{}, "", persistence.ErrPublicationAdmissionConflict
	}
	filtered := *snapshot
	filtered.Sources = make([]persistence.FirstPublicationSource, 0, len(snapshot.Sources))
	for _, source := range snapshot.Sources {
		if !album.AllowsPositionSource(positionID, source.Selection, source.AssociationID) {
			continue
		}
		association := slices.IndexFunc(snapshot.SourceAssociations, func(candidate persistence.PublicationSourceAssociation) bool {
			return candidate.ID == source.AssociationID
		})
		if association < 0 || !snapshot.SourceAssociations[association].Compatible ||
			snapshot.SourceAssociations[association].DecisionMethod != album.PositionSourceDecisionMethod(positionID) {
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
	return automaticFirstSourceChoiceWithReason(&filtered, format)
}

func (service *LibraryPublications) AdmitAutomaticAlbum(ctx context.Context, request persistence.PublicationAutoAlbumRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	repository, canRead := service.repository.(firstPublicationContextReader)
	current, canDispatch := service.repository.(automaticAlbumCurrentRepository)
	planning, canPlan := service.settings.(firstPublicationFormatSettings)
	if !canRead || !canDispatch || !canPlan {
		return errors.New("current automatic album dispatcher is unavailable")
	}
	runtime, err := planning.ReadPublicationPlanningSettings(ctx)
	if err != nil {
		return err
	}
	consumed, err := current.ReadAutomaticAlbumConsumedPositions(ctx, request.ApplyOperationID, request.Delivery)
	if err != nil {
		return err
	}
	var coverContext *persistence.LibraryFirstPublicationContext
	positions := make([]uuid.UUID, 0, len(request.Scope))
	var lookups []persistence.AutomaticAlbumFirstLyricsArgs
	// Classify every remaining position before launching any work, including
	// the release-wide cover producer. An unknown lyric is not an absence.
	for _, position := range request.Scope {
		if slices.Contains(consumed, position.PositionID) {
			continue
		}
		snapshot, err := repository.ReadLibraryFirstPublicationContext(ctx, request.ReleaseID, position.PositionID)
		if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if snapshot == nil || snapshot.Library == nil || snapshot.Library.ActiveEpoch != request.OutputEpoch {
			return nil
		}
		if snapshot.Library.Current != nil {
			continue
		}
		if snapshot.Library.ActiveAttempt != nil {
			return automaticAlbumPositionBusy(snapshot.Library.ActiveAttempt.ID)
		}
		choice, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioPublicationFormat(runtime.PublicationFormat), &request, position.PositionID)
		if err != nil {
			if errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
				return automaticAlbumInputChange{cause: err, reason: "position_source_scope_empty"}
			}
			return automaticAlbumDecisionAt(request, position.PositionID, err)
		}
		source := firstPublicationSourceForChoice(snapshot, choice)
		if coverContext == nil {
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
			coverContext = snapshot
		}
		_, key, ready, err := service.resolveAutomaticAlbumCurrentLyrics(ctx, snapshot, source, runtime.LRCLIBEnabled, runtime.LyricsMode, request.ExhaustedLyrics[position.PositionID])
		if err != nil {
			return automaticAlbumDecisionAt(request, position.PositionID, err)
		}
		if ready {
			positions = append(positions, position.PositionID)
		} else if key != "" {
			lookups = append(lookups, persistence.AutomaticAlbumFirstLyricsArgs{
				ApplyOperationID: request.ApplyOperationID, Delivery: request.Delivery, PositionID: position.PositionID, LookupKey: key,
			})
		} else {
			return errors.New("current automatic album lyrics decision is unavailable")
		}
	}
	if coverContext == nil {
		return nil
	}
	lyrics, canEnqueueLyrics := service.repository.(firstLyricsRequestRepository)
	if len(lookups) > 0 && !canEnqueueLyrics {
		return errors.New("current automatic album lyrics dispatcher is unavailable")
	}
	coverReady, err := current.ReadAutomaticAlbumCurrentCover(ctx, coverContext)
	if err != nil {
		return err
	}
	if !coverReady {
		cover, ok := service.repository.(automaticFirstCoverRepository)
		if !ok {
			return errors.New("current automatic album cover dispatcher is unavailable")
		}
		requested, err := cover.EnqueueAutomaticAlbumFirstCover(ctx, request, coverContext.Library.PositionID, coverContext.ArtworkEditionMBID, service.river)
		switch {
		case errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverSatisfied):
			// A producer committed the exact prerequisite after our read.
			// The position worker still re-proves live inputs at admission.
			coverReady = true
		case err != nil:
			return err
		case !requested:
			return ErrAutomaticAlbumCurrentSourcePending
		}
	}
	if len(lookups) > 0 {
		requested, err := lyrics.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups, service.river)
		if err != nil {
			return err
		}
		if !requested {
			return ErrAutomaticAlbumCurrentSourcePending
		}
	} else if coverReady {
		dispatched, err := current.DispatchCurrentAutomaticAlbum(ctx, request, positions, service.river)
		if err != nil {
			return err
		}
		if !dispatched {
			return ErrAutomaticAlbumCurrentSourcePending
		}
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

// AdmitAutomaticAlbumPosition consumes exactly one position whose live cover
// and lyrics are ready. The admission transaction re-proves those inputs.
func (service *LibraryPublications) AdmitAutomaticAlbumPosition(ctx context.Context, args persistence.AutomaticAlbumPositionArgs, execution persistence.AutomaticAlbumJobExecution) error {
	positions, ok := service.repository.(automaticAlbumReadyPositionRepository)
	if !ok {
		return errors.New("automatic album position repository is unavailable")
	}
	ready, err := positions.ReadAutomaticAlbumReadyPosition(ctx, args, execution)
	if err != nil || ready == nil {
		return err
	}
	request, err := positions.ReadPublicationAutoAlbumDelivery(ctx, args.ApplyOperationID, args.Delivery)
	if err != nil || request == nil {
		logAutomaticAlbumPositionAdmissionConflict(ctx, args, execution, err)
		return err
	}
	prepared := preparedAutomaticAlbum{
		request:  *request,
		position: &persistence.AutomaticAlbumPositionAdmission{Execution: execution, CurrentData: true},
	}
	_, err = service.admitFirstWithReceipt(ctx, request.ReleaseID, args.PositionID, "", request.OutputEpoch, nil, nil, &prepared)
	logAutomaticAlbumPositionAdmissionConflict(ctx, args, execution, err)
	// Only the dispatcher can settle a manual outcome, after re-proving the
	// exact position and reason under the admission locks.
	if errors.Is(err, errAutomaticAlbumCurrentPrerequisites) || errors.Is(err, persistence.ErrAutomaticAlbumCurrentCoverNotReady) ||
		errors.Is(err, persistence.ErrPublicationAlbumEditionChanged) ||
		automaticAlbumManualReason(err) != "" {
		current, ok := service.repository.(automaticAlbumCurrentRepository)
		if !ok {
			return errors.New("current automatic album position repository is unavailable")
		}
		return current.RedispatchCurrentAutomaticAlbumPosition(ctx, args, execution, service.river)
	}
	// A sibling can claim the shared directory after planning. This invalidates
	// the manifest, not this position's grant. Never complete it as obsolete.
	if errors.Is(err, persistence.ErrAutomaticAlbumCurrentSourceChanged) || errors.Is(err, persistence.ErrPublicationNamespaceChanged) {
		return ErrAutomaticAlbumCurrentInputsChanged
	}
	return err
}

func logAutomaticAlbumPositionAdmissionConflict(ctx context.Context, args persistence.AutomaticAlbumPositionArgs, execution persistence.AutomaticAlbumJobExecution, err error) {
	attrs := AutomaticAlbumConflictAttributes(execution, err)
	if len(attrs) == 0 {
		return
	}
	attrs = append(attrs, slog.String("job_kind", args.Kind()))
	slog.LogAttrs(ctx, slog.LevelInfo, "automatic album position admission conflict", attrs...)
}

// AutomaticAlbumConflictAttributes identifies the observed conflict and the
// River execution that encountered it, for both dispatch and position logs.
func AutomaticAlbumConflictAttributes(execution persistence.AutomaticAlbumJobExecution, err error) []slog.Attr {
	reason := persistence.AutomaticAlbumDispatchConflictReason(err)
	var changed automaticAlbumInputChange
	if reason == "" && errors.As(err, &changed) {
		reason = changed.reason
	}
	if reason == "" {
		reason = persistence.PublicationAdmissionConflictReason(err)
	}
	if reason == "" {
		switch {
		case errors.Is(err, persistence.ErrPublicationAlbumEditionChanged):
			reason = "artwork_edition_changed"
		case errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged):
			reason = "artwork_witness_changed"
		case errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh):
			reason = "matching_target_needs_refresh"
		case errors.Is(err, persistence.ErrAutomaticAlbumPositionSuperseded):
			return nil
		case errors.Is(err, persistence.ErrPublicationAdmissionConflict):
			reason = "unattributed_admission_conflict"
		default:
			return nil
		}
	}
	attrs := []slog.Attr{slog.String("reason", reason)}
	if execution.ID > 0 && execution.Attempt > 0 {
		attrs = append(attrs, slog.Int64("river_job_id", execution.ID), slog.Int("river_attempt", execution.Attempt))
	}
	if execution.AttemptedAt != nil && !execution.AttemptedAt.IsZero() {
		stamp := deliverydiagnostic.ExecutionStamp{JobID: execution.ID, Attempt: execution.Attempt, AttemptedAt: *execution.AttemptedAt}
		attrs = append(attrs, slog.Time("attempted_at", stamp.AttemptedAt))
		if ref := stamp.Reference(); ref != "" {
			attrs = append(attrs, slog.String("diagnostic_ref", ref))
		}
	}
	if state := deliverydiagnostic.SQLStateOf(err); state != "" {
		attrs = append(attrs, slog.String("sqlstate", state))
	}
	return attrs
}
