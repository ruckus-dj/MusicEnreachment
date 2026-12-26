package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/uptrace/bun"
)

// LyricsAdmission couples a rewrite snapshot to the metadata revision
// that the caller reviewed. FrozenInputs is treated as a claim and is rebuilt
// from the admitted CURRENT generation and position metadata snapshot.
type LyricsAdmission struct {
	PublicationAdmission
	ExpectedMetadataRevision int64
}

type publicationCurrentMetadata struct {
	Version int                 `json:"version"`
	Tags    map[string][]string `json:"tags"`
}

// AdmitLyricsRewrite atomically admits a source-free lyrics rewrite.
func (repository *SetupManagerRepository) AdmitLyricsRewrite(ctx context.Context, request LyricsAdmission, client RiverInserter) (uuid.UUID, error) {
	input, err := DecodePublicationInputs(request.FrozenInputs)
	if err != nil {
		return uuid.Nil, fmt.Errorf("admit lyrics rewrite: %w", err)
	}
	if input.Version != PublicationInputsVersion || input.IntentKind != "rewrite" || request.IntentKind != "rewrite" ||
		request.Source != nil || request.ExpectedReleaseID == uuid.Nil {
		return uuid.Nil, errors.New("admit lyrics rewrite: source-free rewrite input is required")
	}
	var revision int64
	switch {
	case input.ManualLyrics != nil:
		revision = input.ManualLyrics.ExpectedMetadataRevision
		request.manualLyrics = input.ManualLyrics
		request.validatedManualLyrics = true
	case input.AutomaticLyricsRetry != nil:
		revision = input.AutomaticLyricsRetry.ExpectedMetadataRevision
		request.validatedAutomaticLyricsRetry = true
	default:
		return uuid.Nil, errors.New("admit lyrics rewrite: missing lyrics intent")
	}
	if revision != request.ExpectedMetadataRevision {
		return uuid.Nil, fmt.Errorf("admit lyrics rewrite: metadata revision changed: %w", ErrPublicationAdmissionConflict)
	}
	request.metadataRevision = revision
	return repository.AdmitPublication(ctx, request.PublicationAdmission, client)
}

func validateManualLyricsAdmission(ctx context.Context, tx bun.Tx, request PublicationAdmission, input *PublicationInputs, current TrackPublication) error {
	if input == nil || input.ManualLyrics == nil || input.Version != PublicationInputsVersion {
		return fmt.Errorf("admit manual lyrics rewrite: manual lyrics input is required")
	}
	if input.ManualLyrics.ExpectedMetadataRevision != request.metadataRevision || input.ManualLyrics.ConfirmedCurrentGeneration != current.Generation {
		return fmt.Errorf("admit manual lyrics rewrite: metadata revision or generation changed: %w", ErrPublicationAdmissionConflict)
	}
	var metadata []byte
	var revision int64
	err := tx.NewRaw(`SELECT metadata,metadata_revision FROM release_track WHERE id=?`, request.PositionID).Scan(ctx, &metadata, &revision)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("admit manual lyrics rewrite: position metadata not found: %w", ErrPublicationAdmissionConflict)
		}
		return fmt.Errorf("admit manual lyrics rewrite: read current metadata: %w", err)
	}
	if revision != request.metadataRevision {
		return fmt.Errorf("admit manual lyrics rewrite: metadata revision changed: %w", ErrPublicationAdmissionConflict)
	}
	var currentMetadata publicationCurrentMetadata
	if err := decodePublicationCurrentContract(current.ActualMetadata, &currentMetadata); err != nil || currentMetadata.Version != 1 || currentMetadata.Tags == nil {
		return fmt.Errorf("admit manual lyrics rewrite: current publication metadata is invalid")
	}
	input.DesiredTags = TagsWithoutLyrics(currentMetadata.Tags)
	if err := input.Validate(); err != nil {
		return fmt.Errorf("admit manual lyrics rewrite: current publication tags are invalid: %w", err)
	}
	field, ok := decodePublicationLyricsAuthority(metadata)
	if !ok || field == nil || field.Authority != librarymetadata.AuthorityManual || field.Provenance.Kind != librarymetadata.ProvenanceManual {
		return fmt.Errorf("admit manual lyrics rewrite: current manual lyrics are missing: %w", ErrPublicationAdmissionConflict)
	}
	manual := input.ManualLyrics
	if manual.State != string(field.State) {
		return fmt.Errorf("admit manual lyrics rewrite: current manual lyrics state changed: %w", ErrPublicationAdmissionConflict)
	}
	switch field.State {
	case librarymetadata.StateValue:
		value, ok := field.Value.(string)
		if !ok || manual.Value != value {
			return fmt.Errorf("admit manual lyrics rewrite: current manual lyrics value changed: %w", ErrPublicationAdmissionConflict)
		}
		manual.Value = value
	case librarymetadata.StateExplicitEmpty:
		manual.Value = ""
	default:
		return fmt.Errorf("admit manual lyrics rewrite: current manual lyrics state is not publishable")
	}
	manual.ExpectedMetadataRevision = revision
	manual.ConfirmedCurrentGeneration = current.Generation
	return nil
}

// TagsWithoutLyrics copies mandatory CURRENT tags for a lyrics-only rewrite.
func TagsWithoutLyrics(tags map[string][]string) map[string][]string {
	mandatory := make(map[string][]string, len(tags))
	for name, values := range tags {
		if !strings.EqualFold(strings.TrimSpace(name), "LYRICS") {
			mandatory[name] = append(make([]string, 0, len(values)), values...)
		}
	}
	return mandatory
}
