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
	ErrAutomaticAlbumCurrentInputsChanged = errors.New("current automatic album inputs changed during admission")
	// ErrAutomaticAlbumCurrentSourcePending leaves the logical position open
	// while scoped automatic source data is temporarily unavailable.
	ErrAutomaticAlbumCurrentSourcePending = errors.New("current automatic album source is not ready")
	// ErrAutomaticAlbumCurrentPositionBusy waits for an active attempt without
	// treating an unfinished first publication as a committed generation.
	ErrAutomaticAlbumCurrentPositionBusy = errors.New("current automatic album position has an unfinished publication")
	// ErrAutomaticAlbumCurrentManualSourceRequired is terminal for automatic
	// delivery, not a successful no-op.
	ErrAutomaticAlbumCurrentManualSourceRequired = errors.New("automatic album position requires manual source selection")
	// ErrAutomaticAlbumCurrentManualLyricsRequired means no current value,
	// explicit absence, or exact provider query can authorize automatic FIRST.
	ErrAutomaticAlbumCurrentManualLyricsRequired = errors.New("automatic album position requires manual lyrics review")
)

// AutomaticAlbumPositionBusy identifies the unfinished publication occupying a position.
type AutomaticAlbumPositionBusy struct {
	OwnerOperationID uuid.UUID
}

func (err AutomaticAlbumPositionBusy) Error() string {
	return ErrAutomaticAlbumCurrentPositionBusy.Error()
}

func (err AutomaticAlbumPositionBusy) Unwrap() error {
	return ErrAutomaticAlbumCurrentPositionBusy
}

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
	snapshot *persistence.LibraryFirstPublicationContext, selected *persistence.FirstPublicationSource, enabled bool,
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
		return empty, nil, false, fmt.Errorf("%w: invalid manual lyrics", ErrAutomaticAlbumCurrentManualLyricsRequired)
	}
	if field != nil && field.State == librarymetadata.StateExplicitEmpty {
		return empty, nil, true, nil
	}
	if selected.Input.AnalysedMetadata == nil {
		return empty, nil, false, fmt.Errorf("%w: analyze the source for saved lyrics metadata", ErrAutomaticAlbumCurrentManualLyricsRequired)
	}
	lyrics, warning := firstPublicationSourceSyncedLyrics(selected.Input.AnalysedMetadata.Tags)
	if warning != "" {
		return empty, nil, false, fmt.Errorf("%w: the source contains conflicting synced lyrics", ErrAutomaticAlbumCurrentManualLyricsRequired)
	}
	if lyrics == "" {
		if !enabled {
			return empty, nil, true, nil
		}
		lookup := initialLyricsLookupMetadataFromFrozen(persistence.PublicationInputs{Audio: &selected.Input})
		if firstPublicationLyricsProviderReason(enabled, lookup) != "" {
			return empty, nil, false, fmt.Errorf("%w: exact lookup needs an artist, title, and duration", ErrAutomaticAlbumCurrentManualLyricsRequired)
		}
		return empty, &lookup, false, nil
	}
	prepared := persistence.PublicationPreparedLyrics{Source: "source", Lyrics: lyrics, SHA256: lyricsSHA256(lyrics)}
	if prepared.Validate() != nil {
		return empty, nil, false, fmt.Errorf("%w: invalid saved synced lyrics", ErrAutomaticAlbumCurrentManualLyricsRequired)
	}
	return prepared, nil, true, nil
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
