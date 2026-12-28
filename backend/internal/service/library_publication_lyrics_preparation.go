package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// ErrPublicationLyricsNotPending reports that the preview no longer requires a
// background lyrics lookup. The caller must refresh the preview and confirm the
// resolved result with its new digest.
var ErrPublicationLyricsNotPending = errors.New("publication lyrics lookup is no longer pending")

// PublicationLyricsPendingError is returned by confirmation while the exact
// provider lookup is still queued or running. It carries the durable operation
// so the client can show preparation without treating the publication as
// admitted.
type PublicationLyricsPendingError struct {
	OperationID uuid.UUID
}

func (pending *PublicationLyricsPendingError) Error() string {
	if pending == nil || pending.OperationID == uuid.Nil {
		return "publication lyrics lookup is pending"
	}
	return "publication lyrics lookup is pending: " + pending.OperationID.String()
}

type publicationLyricsLookupReader interface {
	ReadPublicationLyricsLookup(context.Context, string) (*persistence.PublicationLyricsLookup, error)
}

type publicationLyricsPreparationRepository interface {
	StartPublicationLyricsLookup(context.Context, persistence.PublicationLyricsLookupStart, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) (*persistence.PublicationLyricsLookup, error)
}

type publicationLyricsDeliveryRepository interface {
	ClaimPublicationLyricsLookupDelivery(context.Context, uuid.UUID, int64, int) (*persistence.PublicationLyricsLookup, error)
	CompletePublicationLyricsLookup(context.Context, uuid.UUID, int64, int, persistence.PublicationPreparedLyrics) (bool, error)
	FailPublicationLyricsLookup(context.Context, uuid.UUID, int64, int, string, deliverydiagnostic.Facts) (bool, error)
}

// publicationLyricsLookupIntent binds one provider request to the exact
// CURRENT baseline, selected source authority, and lookup fields. Any change to
// one of those inputs creates a different key and therefore a different result.
type publicationLyricsLookupIntent struct {
	Version                 int                                          `json:"version"`
	ReleaseID               uuid.UUID                                    `json:"release_id"`
	PositionID              uuid.UUID                                    `json:"position_id"`
	CurrentGeneration       uuid.UUID                                    `json:"current_generation"`
	SourceAuthorityRevision uuid.UUID                                    `json:"source_authority_revision"`
	AssociationID           uuid.UUID                                    `json:"association_id"`
	CanonicalSourceSHA256   string                                       `json:"canonical_source_sha256"`
	Lookup                  persistence.PublicationRepublishLyricsLookup `json:"lookup"`
}

func publicationLyricsLookupKey(
	releaseID, positionID uuid.UUID,
	current *persistence.LibraryPublicationCurrent,
	selected *persistence.FirstPublicationSource,
	lookup persistence.PublicationRepublishLyricsLookup,
) (string, error) {
	if releaseID == uuid.Nil || positionID == uuid.Nil || current == nil || selected == nil ||
		current.SourceAuthority == nil || current.SourceAuthority.Revision == uuid.Nil {
		return "", errors.New("publication lyrics lookup key inputs are incomplete")
	}
	encoded, err := json.Marshal(publicationLyricsLookupIntent{
		Version: 1, ReleaseID: releaseID, PositionID: positionID,
		CurrentGeneration: current.Record.Generation, SourceAuthorityRevision: current.SourceAuthority.Revision,
		AssociationID: selected.AssociationID, CanonicalSourceSHA256: selected.Selection.MediaVariantID.String(),
		Lookup: lookup,
	})
	if err != nil {
		return "", fmt.Errorf("encode publication lyrics lookup key: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// readPublicationLyricsLookup is a local read. It never performs or schedules a
// provider request.
func (service *LibraryPublications) readPublicationLyricsLookup(ctx context.Context, key string) (*persistence.PublicationLyricsLookup, error) {
	if service == nil || service.repository == nil || key == "" {
		return nil, nil
	}
	reader, ok := service.repository.(publicationLyricsLookupReader)
	if !ok {
		return nil, nil
	}
	return reader.ReadPublicationLyricsLookup(ctx, key)
}

func validateRetainedSourceRepublishPreview(prepared retainedSourceRepublishPreparation, confirmation SourceRepublishConfirmation) error {
	if prepared.Snapshot == nil || prepared.Snapshot.Library == nil || prepared.Snapshot.Library.Current == nil {
		return persistence.ErrPublicationAdmissionConflict
	}
	if prepared.Snapshot.Library.ActiveEpoch != confirmation.ExpectedEpoch ||
		prepared.Snapshot.Library.Current.Record.Generation != confirmation.ExpectedGeneration ||
		prepared.Preview.ContextDigest != confirmation.PreviewDigest {
		return persistence.ErrPublicationAdmissionConflict
	}
	return nil
}

func (service *LibraryPublications) ensurePublicationLyricsPreparation(ctx context.Context, prepared retainedSourceRepublishPreparation) (uuid.UUID, error) {
	repository, ok := service.repository.(publicationLyricsPreparationRepository)
	if !ok {
		return uuid.Nil, errors.New("publication lyrics preparation is unavailable")
	}
	if service.river == nil || prepared.LyricsLookupKey == "" || !prepared.LyricsLookup.Enabled ||
		prepared.Authority == nil || prepared.Authority.Revision == uuid.Nil ||
		prepared.Selected == nil || prepared.Selected.Input.AnalysedMetadata == nil ||
		prepared.Snapshot == nil || prepared.Snapshot.Library == nil || prepared.Snapshot.Library.Current == nil {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	operationID := uuid.New()
	row, err := repository.StartPublicationLyricsLookup(ctx, persistence.PublicationLyricsLookupStart{
		OperationID: operationID, LookupKey: prepared.LyricsLookupKey,
		ReleaseID: prepared.Snapshot.Library.ReleaseID, PositionID: prepared.Snapshot.Library.PositionID,
		CurrentGeneration:       prepared.Snapshot.Library.Current.Record.Generation,
		SourceAuthorityRevision: prepared.Authority.Revision,
		AssociationID:           prepared.Selected.AssociationID,
		CanonicalSourceSHA256:   append([]byte{}, prepared.Selected.Selection.MediaVariantID[:]...),
		Lookup:                  prepared.LyricsLookup,
		SourceTags:              cloneTagMap(prepared.Selected.Input.AnalysedMetadata.Tags),
	}, service.river, publication.LyricsPreparationArgs{OperationID: operationID}, nil)
	if err != nil {
		return uuid.Nil, fmt.Errorf("start publication lyrics preparation: %w", err)
	}
	if row == nil || (row.State != persistence.PublicationLyricsLookupReady && row.OperationID == uuid.Nil) {
		return uuid.Nil, errors.New("start publication lyrics preparation returned no operation")
	}
	switch row.State {
	case persistence.PublicationLyricsLookupReady:
		return uuid.Nil, ErrPublicationLyricsNotPending
	case persistence.PublicationLyricsLookupQueued, persistence.PublicationLyricsLookupRunning:
		return row.OperationID, &PublicationLyricsPendingError{OperationID: row.OperationID}
	default:
		return uuid.Nil, fmt.Errorf("publication lyrics preparation has unsupported state %q", row.State)
	}
}

// PreparePublicationLyricsDelivery resolves one durable lookup delivery outside
// the publication pool and saves the exact result for the keyed preview.
func (service *LibraryPublications) PreparePublicationLyricsDelivery(ctx context.Context, operationID uuid.UUID, jobID int64, riverAttempt int) error {
	if service == nil || service.repository == nil || service.lyrics == nil || operationID == uuid.Nil || jobID <= 0 || riverAttempt <= 0 {
		return errors.New("publication lyrics preparation dependencies or identity are incomplete")
	}
	repository, ok := service.repository.(publicationLyricsDeliveryRepository)
	if !ok {
		return errors.New("publication lyrics preparation delivery is unavailable")
	}
	lookup, err := repository.ClaimPublicationLyricsLookupDelivery(ctx, operationID, jobID, riverAttempt)
	if err != nil {
		return err
	}
	if lookup == nil {
		return nil
	}
	if lookup.MetadataIntent != nil {
		return service.prepareMetadataLyrics(ctx, lookup, jobID, riverAttempt)
	}
	metadata, sourceTags, err := service.currentPublicationLyricsPreviewInput(ctx, lookup)
	if errors.Is(err, persistence.ErrPublicationAdmissionConflict) || errors.Is(err, persistence.ErrPublicationPositionNotFound) {
		return service.FailPublicationLyrics(ctx, operationID, jobID, riverAttempt, "lyrics_input_changed", deliverydiagnostic.Facts{})
	}
	if err != nil {
		return err
	}
	resolution, err := service.lyrics.ResolveWithEnabled(ctx, PublicationLyricsResolutionRequest{
		SelectedSourceTags: sourceTags,
		Metadata:           publicationLyricsLookupMetadata(metadata),
		LyricsMode:         metadata.Mode,
	}, metadata.Enabled)
	if err != nil {
		return fmt.Errorf("resolve publication lyrics lookup: %w", err)
	}
	if resolution.WarningCode != "" && resolution.WarningCode != "lyrics_instrumental" {
		if publicationLyricsLookupRetryable(resolution.WarningCode) {
			return fmt.Errorf("publication lyrics lookup warning: %s", resolution.WarningCode)
		}
		if err := service.FailPublicationLyrics(ctx, operationID, jobID, riverAttempt, resolution.WarningCode, deliverydiagnostic.Facts{}); err != nil {
			return err
		}
		return nil
	}
	prepared := persistence.PublicationPreparedLyrics{
		Source: resolution.Source, Lyrics: resolution.Lyrics, SHA256: resolution.SHA256,
		Mode: metadata.Mode, WarningCode: resolution.WarningCode,
	}
	if err := prepared.Validate(); err != nil {
		return fmt.Errorf("validate publication lyrics lookup result: %w", err)
	}
	if _, _, err := service.currentPublicationLyricsPreviewInput(ctx, lookup); err != nil {
		if errors.Is(err, persistence.ErrPublicationAdmissionConflict) || errors.Is(err, persistence.ErrPublicationPositionNotFound) {
			return service.FailPublicationLyrics(ctx, operationID, jobID, riverAttempt, "lyrics_input_changed", deliverydiagnostic.Facts{})
		}
		return err
	}
	if _, err := repository.CompletePublicationLyricsLookup(ctx, operationID, jobID, riverAttempt, prepared); err != nil {
		return err
	}
	return nil
}

// A retained-source preview authorizes one exact source and CURRENT baseline.
// Check the command's scope before contacting LRCLIB; a different key needs a
// new preview, not a reinterpretation of the old delivery.
func (service *LibraryPublications) currentPublicationLyricsPreviewInput(ctx context.Context, lookup *persistence.PublicationLyricsLookup) (persistence.PublicationRepublishLyricsLookup, map[string][]string, error) {
	contexts, canRead := service.repository.(interface {
		ReadPublicationLyricsPreviewContext(context.Context, uuid.UUID, uuid.UUID) (*persistence.LibraryFirstPublicationContext, bool, string, error)
	})
	if !canRead {
		return persistence.PublicationRepublishLyricsLookup{}, nil, errors.New("publication lyrics current inputs are unavailable")
	}
	snapshot, enabled, mode, err := contexts.ReadPublicationLyricsPreviewContext(ctx, lookup.ReleaseID, lookup.PositionID)
	if err != nil {
		return persistence.PublicationRepublishLyricsLookup{}, nil, err
	}
	if snapshot == nil || snapshot.Library == nil || snapshot.Library.Current == nil ||
		snapshot.Library.Current.Record.Generation != lookup.CurrentGeneration ||
		snapshot.Library.Current.Record.Epoch != snapshot.Library.ActiveEpoch {
		return persistence.PublicationRepublishLyricsLookup{}, nil, persistence.ErrPublicationAdmissionConflict
	}
	if protectedLyrics(initialLyricsAuthorityInput(snapshot).Desired) {
		return persistence.PublicationRepublishLyricsLookup{}, nil, persistence.ErrPublicationAdmissionConflict
	}
	current := snapshot.Library.Current
	if authority := current.SourceAuthority; authority == nil || authority.Status != "present" || authority.Revision != lookup.SourceAuthorityRevision {
		return persistence.PublicationRepublishLyricsLookup{}, nil, persistence.ErrPublicationAdmissionConflict
	}
	for i := range snapshot.Sources {
		selected := &snapshot.Sources[i]
		if selected.AssociationID != lookup.AssociationID || !selected.Selected || selected.Input.AnalysedMetadata == nil ||
			selected.Selection.LocationID != current.SourceAuthority.SourceLocationID ||
			selected.Selection.MediaVariantID != current.SourceAuthority.MediaVariantID {
			continue
		}
		metadata := publicationRepublishLyricsLookup(&selected.Input, enabled, mode)
		key, err := publicationLyricsLookupKey(lookup.ReleaseID, lookup.PositionID, current, selected, metadata)
		if err != nil {
			return persistence.PublicationRepublishLyricsLookup{}, nil, err
		}
		if metadata.Enabled && key == lookup.LookupKey {
			return metadata, cloneTagMap(selected.Input.AnalysedMetadata.Tags), nil
		}
		break
	}
	return persistence.PublicationRepublishLyricsLookup{}, nil, persistence.ErrPublicationAdmissionConflict
}

// FailPublicationLyrics settles a lookup that exhausted its delivery attempts.
func (service *LibraryPublications) FailPublicationLyrics(ctx context.Context, operationID uuid.UUID, jobID int64, riverAttempt int, safe string, facts deliverydiagnostic.Facts) error {
	repository, ok := service.repository.(publicationLyricsDeliveryRepository)
	if !ok {
		return errors.New("publication lyrics preparation delivery is unavailable")
	}
	_, err := repository.FailPublicationLyricsLookup(ctx, operationID, jobID, riverAttempt, safe, facts)
	return err
}

func publicationLyricsLookupRetryable(warning string) bool {
	switch warning {
	case "lyrics_lookup_failed", "lyrics_provider_unavailable", "lyrics_settings_unavailable":
		return true
	default:
		return false
	}
}

func publicationLyricsLookupMetadata(lookup persistence.PublicationRepublishLyricsLookup) lrclib.Metadata {
	metadata := lrclib.Metadata{Artist: lookup.Artist, FallbackArtist: lookup.FallbackArtist, Title: lookup.Track, Album: lookup.Album}
	if lookup.DurationSeconds != nil {
		metadata.Duration = *lookup.DurationSeconds
	}
	return metadata
}
