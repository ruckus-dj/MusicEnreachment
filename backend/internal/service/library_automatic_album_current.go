package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

var (
	errAutomaticAlbumCurrentPrerequisites = errors.New("current automatic album inputs are not ready")
	// ErrAutomaticAlbumCurrentInputsChanged lets a position retry from current
	// data instead of settling demand against its superseded start snapshot.
	ErrAutomaticAlbumCurrentInputsChanged = persistence.ErrAutomaticAlbumCurrentInputsChanged
	// ErrAutomaticAlbumCurrentSourcePending leaves the logical position open
	// while scoped automatic source data is temporarily unavailable.
	ErrAutomaticAlbumCurrentSourcePending = errors.New("current automatic album source is not ready")
	// ErrAutomaticAlbumCurrentPositionBusy waits for an active attempt without
	// treating an unfinished first publication as a committed generation.
	ErrAutomaticAlbumCurrentPositionBusy = persistence.ErrAutomaticAlbumCurrentPositionBusy
	// ErrAutomaticAlbumCurrentManualSourceRequired is terminal for automatic
	// delivery, not a successful no-op.
	ErrAutomaticAlbumCurrentManualSourceRequired = errors.New("automatic album position requires manual source selection")
)

// AutomaticAlbumPositionBusy identifies the unfinished publication occupying a position.
type AutomaticAlbumPositionBusy = persistence.AutomaticAlbumPositionBusy

func automaticAlbumPositionBusy(ownerOperationID uuid.UUID) error {
	if ownerOperationID == uuid.Nil {
		return ErrAutomaticAlbumCurrentPositionBusy
	}
	return AutomaticAlbumPositionBusy{OwnerOperationID: ownerOperationID}
}

func currentAutomaticAlbumSourceChoice(snapshot *persistence.LibraryFirstPublicationContext, format publication.AudioPublicationFormat, album *persistence.PublicationAutoAlbumRequest, positionID uuid.UUID) (FirstPublicationSourceChoice, error) {
	workIDs := album.PositionWorkIDs(positionID)
	if len(workIDs) == 0 {
		return FirstPublicationSourceChoice{}, persistence.ErrPublicationAdmissionConflict
	}
	if slices.ContainsFunc(snapshot.SourceAssociations, func(association persistence.PublicationSourceAssociation) bool {
		return association.Selected && association.DecisionMethod == "manual" &&
			(album.PositionReceiptKind(positionID) == "" || !album.HasPositionAssociation(positionID, association.ID))
	}) {
		return FirstPublicationSourceChoice{}, fmt.Errorf("%w: a manual source is selected", ErrAutomaticAlbumCurrentManualSourceRequired)
	}
	choice, reason, err := firstPublicationAutomaticChoiceWithReason(snapshot, format, album, positionID)
	switch reason {
	case "manual_stream_selection":
		return FirstPublicationSourceChoice{}, fmt.Errorf("%w: select an audio stream", ErrAutomaticAlbumCurrentManualSourceRequired)
	case "ambiguous_quality":
		return FirstPublicationSourceChoice{}, fmt.Errorf("%w: source quality is ambiguous", ErrAutomaticAlbumCurrentManualSourceRequired)
	}
	if err != nil {
		// Treat any work without a positive unusability witness as unresolved.
		// A stale, absent, or re-running probe cannot settle the grant.
		if !slices.ContainsFunc(workIDs, func(id uuid.UUID) bool {
			return !slices.Contains(snapshot.UnusableAutomaticSourceWorkIDs, id)
		}) {
			return FirstPublicationSourceChoice{}, fmt.Errorf("%w: successful probes found no usable audio in the scoped sources", ErrAutomaticAlbumCurrentManualSourceRequired)
		}
		return FirstPublicationSourceChoice{}, ErrAutomaticAlbumCurrentSourcePending
	}
	return choice, nil
}

type automaticAlbumCurrentRepository interface {
	ReadAutomaticAlbumConsumedPositions(context.Context, uuid.UUID, uuid.UUID) ([]uuid.UUID, error)
	ReadAutomaticAlbumCurrentCover(context.Context, *persistence.LibraryFirstPublicationContext) (bool, error)
	DispatchCurrentAutomaticAlbum(context.Context, persistence.PublicationAutoAlbumRequest, []uuid.UUID, persistence.RiverInserter) (bool, error)
	RedispatchCurrentAutomaticAlbumPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution, persistence.RiverInserter) error
}

func currentAutomaticAlbumLyrics(
	snapshot *persistence.LibraryFirstPublicationContext, selected *persistence.FirstPublicationSource, enabled bool, mode string,
) (persistence.PublicationPreparedLyrics, *lrclib.Metadata, bool, error) {
	empty := persistence.PublicationPreparedLyrics{Source: "none"}
	if selected == nil || !slices.ContainsFunc(snapshot.SourceAssociations, func(association persistence.PublicationSourceAssociation) bool {
		return association.ID == selected.AssociationID && association.Compatible
	}) {
		return empty, nil, false, ErrAutomaticAlbumCurrentSourcePending
	}
	field := initialLyricsAuthorityInput(snapshot).Desired
	if field != nil && (field.Authority == librarymetadata.AuthorityManual || field.Provenance.Kind == librarymetadata.ProvenanceManual) {
		var plan FirstPublicationLyricsPlan
		applyFirstPublicationManualLyrics(&plan, field)
		switch plan.State {
		case "absent":
			return empty, nil, true, nil
		case "value":
			prepared := persistence.PublicationPreparedLyrics{Source: "manual", Lyrics: plan.Lyrics, SHA256: plan.SHA256}
			if prepared.Validate() == nil {
				return prepared, nil, true, nil
			}
		}
		return empty, nil, false, errors.New("invalid manual lyrics authority")
	}
	if field != nil && field.State == librarymetadata.StateExplicitEmpty {
		return empty, nil, true, nil
	}
	if selected.Input.AnalysedMetadata == nil {
		return empty, nil, true, nil
	}
	lyrics, warning := sourceLyricsForMode(selected.Input.AnalysedMetadata.Tags, mode)
	if warning != "" {
		empty.WarningCode = warning
		return empty, nil, true, nil
	}
	if lyrics == "" {
		if !enabled {
			return empty, nil, true, nil
		}
		lookup := selected.Input.LyricsLookupMetadata()
		if warning := firstPublicationLyricsProviderReason(enabled, lookup); warning != "" {
			empty.WarningCode = warning
			return empty, nil, true, nil
		}
		return empty, &lookup, false, nil
	}
	prepared := persistence.PublicationPreparedLyrics{Mode: mode, Source: "source", Lyrics: lyrics, SHA256: lyricsSHA256(lyrics)}
	return prepared, nil, true, prepared.Validate()
}

func sameCurrentAutomaticAlbumCover(left, right persistence.PublicationAttemptCoverInput) bool {
	if left.State != right.State || left.TransformVersion != right.TransformVersion || !bytes.Equal(left.SHA256, right.SHA256) {
		return false
	}
	if left.Generation == nil || right.Generation == nil {
		return left.Generation == right.Generation
	}
	return *left.Generation == *right.Generation && left.Derivative.State == right.Derivative.State &&
		bytes.Equal(left.Derivative.SHA256, right.Derivative.SHA256)
}
