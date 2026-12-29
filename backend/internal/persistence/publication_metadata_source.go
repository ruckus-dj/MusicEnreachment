package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PublicationMetadataSource identifies the projection, independently of
// the audio source, provider endpoint and subsequent catalog assignments.
type PublicationMetadataSource struct {
	ProviderID      uuid.UUID `json:"provider_id"`
	EditionID       uuid.UUID `json:"edition_id"`
	ProviderTrackID uuid.UUID `json:"provider_track_id"`
}

func (s PublicationMetadataSource) complete() bool {
	return s.ProviderID != uuid.Nil && s.EditionID != uuid.Nil && s.ProviderTrackID != uuid.Nil
}

func (row *TrackPublication) metadataSource() PublicationMetadataSource {
	return PublicationMetadataSource{row.MetadataProviderID, row.MetadataReleaseID, row.MetadataTrackID}
}

// Only a refresh of the exact installed pair can retain omitted fields.
func (s PublicationMetadataSource) requiresFullProjection(choice metadataEdition) bool {
	return !s.complete() || !s.matches(choice)
}

func (first *LibraryFirstPublicationContext) metadataSource() PublicationMetadataSource {
	return PublicationMetadataSource{first.MetadataProviderID, first.MetadataReleaseID, first.MetadataTrackID}
}

// MetadataSource returns the exact MusicBrainz pair used by this projection.
func (provider *PublicationProviderTagContext) MetadataSource() PublicationMetadataSource {
	return PublicationMetadataSource{provider.Source.ProviderID, provider.Release.ID, provider.Position.ID}
}

func (s PublicationMetadataSource) matches(choice metadataEdition) bool {
	return s.ProviderID == choice.ProviderID && s.EditionID == choice.ProviderReleaseID && s.ProviderTrackID == choice.ProviderTrackID
}

func (input PublicationInputs) metadataSource() PublicationMetadataSource {
	if input.ProviderTags != nil {
		return input.ProviderTags.MetadataSource
	}
	return input.MetadataSource
}

func (s PublicationMetadataSource) checkSelection(ctx context.Context, tx bun.Tx, release, position uuid.UUID) error {
	choice, err := readMetadataEdition(ctx, tx, release, position)
	if err != nil {
		return err
	}
	if !s.matches(choice) {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// Compare the installed non-lyrics tags before assigning provenance. A
// path-only change, lyrics, artwork or preserved tags keep the old evidence,
// including unknown. Never infer it from today's edition during recovery.
func (row *TrackPublication) recordMetadataSource(input PublicationInputs, previous *TrackPublication) {
	var actual, before PublicationCommitMetadata
	if strictMetadata(row.ActualMetadata, &actual) != nil || actual.Version != 1 {
		return
	}
	tags := TagsWithoutLyrics(actual.Tags)
	if previous != nil && strictMetadata(previous.ActualMetadata, &before) == nil && before.Version == 1 &&
		len(metadataTagChanges(TagsWithoutLyrics(before.Tags), tags)) == 0 {
		row.MetadataProviderID, row.MetadataReleaseID, row.MetadataTrackID = previous.MetadataProviderID, previous.MetadataReleaseID, previous.MetadataTrackID
		return
	}
	source := input.metadataSource()
	// Native readback omits keys cleared with an empty value list.
	if !source.complete() || len(metadataTagChanges(TagsWithoutLyrics(input.DesiredTags), tags)) != 0 {
		return
	}
	// A bounded refresh proves only the changed fields. It cannot establish
	// the origin of the remaining tags on an unknown or different CURRENT.
	if provider := input.ProviderTags; provider != nil && provider.Refresh != nil && !provider.localReview() && !provider.Refresh.CatalogSwitch {
		if previous == nil || previous.MetadataProviderID != source.ProviderID ||
			previous.MetadataReleaseID != source.EditionID || previous.MetadataTrackID != source.ProviderTrackID {
			return
		}
	}
	row.MetadataProviderID, row.MetadataReleaseID, row.MetadataTrackID = source.ProviderID, source.EditionID, source.ProviderTrackID
}
