package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/uptrace/bun"
)

func validateAutomaticLyricsRetryCurrentAuthority(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) (bool, error) {
	// CURRENT identity pins the file and measured duration. Recheck the
	// authority, credit variants and mode captured before contacting LRCLIB.
	current, err := readPublicationAssetCurrentInput(ctx, tx, attempt, input)
	if errors.Is(err, ErrPublicationAssetPreparationConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if input.checkProviderLyrics() && !current.acceptsProviderLyrics(attempt.PreparedLyrics, input.ProviderTags.Current) {
		return false, nil
	}
	approved, err := approvedMetadataLyrics(ctx, tx, attempt, input, current)
	if errors.Is(err, ErrPublicationAssetPreparationConflict) {
		return false, nil
	}
	if err != nil || approved != nil && (attempt.PreparedLyrics == nil || *approved != *attempt.PreparedLyrics) {
		return false, err
	}
	if retry := input.AutomaticLyricsRetry; retry != nil && (!retry.matchesLookup(attempt.PreparedLyrics, current) || retry.unchanged(attempt.PreparedLyrics)) {
		return false, nil
	}
	return attempt.PreparedLyrics != nil && attempt.PreparedLyrics.InputDigest == PublicationFirstLyricsInputDigest(current), nil
}

func validatePublicationLyricsCurrentAuthority(ctx context.Context, tx bun.Tx, positionID uuid.UUID, expectedRevision int64, desired *librarymetadata.FieldValue) (bool, error) {
	var raw []byte
	var revision int64
	query := `SELECT metadata,metadata_revision FROM release_track WHERE id=?`
	if err := tx.NewRaw(query, positionID).Scan(ctx, &raw, &revision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("read current automatic lyrics retry authority: %w", err)
	}
	if revision != expectedRevision {
		return false, nil
	}
	current, ok := decodePublicationLyricsAuthority(raw)
	return ok && sameJSONValue(json.RawMessage(mustJSON(current)), json.RawMessage(mustJSON(desired))), nil
}

func decodePublicationLyricsAuthority(raw []byte) (*librarymetadata.FieldValue, bool) {
	var root map[string]json.RawMessage
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return nil, false
	}
	var envelope librarymetadata.Envelope
	if local := root["local_metadata"]; len(local) == 0 {
		envelope = librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition, Desired: map[string]librarymetadata.FieldValue{}}
	} else {
		var err error
		envelope, err = librarymetadata.DecodeEnvelope(local)
		if err != nil {
			return nil, false
		}
	}
	if envelope.Scope != librarymetadata.ScopePosition {
		return nil, false
	}
	var current *librarymetadata.FieldValue
	if field, exists := envelope.Desired["synced_lyrics"]; exists {
		copy := field
		copy.Value = clonePublicationJSONValue(field.Value)
		current = &copy
	}
	return current, true
}

func validateAutomaticLyricsRetryAdmission(ctx context.Context, tx bun.Tx, request PublicationAdmission, input *PublicationInputs, current TrackPublication) error {
	retry := input.AutomaticLyricsRetry
	if retry == nil || retry.ExpectedMetadataRevision != request.metadataRevision || retry.ConfirmedCurrentGeneration != current.Generation {
		return fmt.Errorf("admit automatic lyrics retry: metadata revision or generation changed: %w", ErrPublicationAdmissionConflict)
	}
	matches, err := validatePublicationLyricsCurrentAuthority(ctx, tx, request.PositionID, request.metadataRevision, retry.Desired)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("admit automatic lyrics retry: lyrics authority changed: %w", ErrPublicationAdmissionConflict)
	}
	enabled, _, err := readPublicationLyricsPolicy(ctx, tx)
	if err != nil {
		return err
	}
	if !enabled {
		return fmt.Errorf("admit automatic lyrics retry: LRCLIB disabled: %w", ErrPublicationAdmissionConflict)
	}
	manual, err := hasManualLyricsReceipt(ctx, tx, current)
	if err != nil {
		return err
	}
	if manual || !input.freezeLyricsRetryCurrent(current) {
		return ErrPublicationAdmissionConflict
	}
	return input.Validate()
}

// A manual refusal can leave both the file and initial_lyrics empty.
func hasManualLyricsReceipt(ctx context.Context, tx bun.Tx, current TrackPublication) (bool, error) {
	var manual bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_manual_lyrics_receipt
		WHERE position_id=? AND epoch=? AND published_generation=?)`,
		current.PositionID, current.Epoch, current.Generation).Scan(ctx, &manual)
	return manual, err
}

// LyricsRetryKey returns the previous provider key only for proven automatic
// text. A recovered digest alone cannot establish who selected the lyrics.
func (current *LibraryPublicationCurrent) LyricsRetryKey() (string, bool) {
	tags := current.Metadata.Tags
	match := LyricsMatchForTags(tags, 0, lrclib.Metadata{})
	if current.Metadata.Version != 1 || strings.TrimSpace(match.Title) == "" || strings.TrimSpace(match.Artist) == "" ||
		current.Assets.ValidateAgainstMetadata(tags, nil) != nil {
		return "", false
	}
	for name := range tags {
		if name != "LYRICS" && publicationTagIsLyrics(name) {
			return "", false
		}
	}
	prior := current.InitialLyrics
	witness := PublicationCurrentWitness{Generation: current.Record.Generation, Tags: tags, Assets: current.Assets}
	if prior == nil {
		return "", current.Assets.Lyrics.State == PublicationAssetAbsent
	}
	if !validPublicationInitialLyricsProjection(*prior, witness.Generation) || keepProviderLyrics(witness, *prior, nil) {
		return "", false
	}
	if current.Assets.Lyrics.State == PublicationAssetAbsent {
		rebuilt := prior.Source == "lrclib" && prior.Outcome == PublicationOptionalLyricsRebuiltWithoutLyrics
		return "", (prior.Source == "none" || rebuilt) && prior.Authority == string(librarymetadata.AuthorityAutomatic)
	}
	if !prior.hasProviderText() {
		return "", false
	}
	return prior.LookupKey, true
}

func (input *PublicationInputs) freezeLyricsRetryCurrent(record TrackPublication) bool {
	current := LibraryPublicationCurrent{Record: record}
	var err error
	current.Assets, err = DecodePublicationAssetOutcomes(record.ActualAssets)
	if err != nil || strictMetadata(record.ActualMetadata, &current.Metadata) != nil {
		return false
	}
	if len(record.InitialLyrics) != 0 {
		current.InitialLyrics = new(PublicationInitialLyricsProjection)
		if decodeStrictJSON(record.InitialLyrics, current.InitialLyrics) != nil {
			return false
		}
	}
	key, ok := current.LyricsRetryKey()
	if !ok {
		return false
	}
	input.DesiredTags = TagsWithoutLyrics(current.Metadata.Tags)
	input.AutomaticLyricsRetry.CurrentAssets = current.Assets
	input.AutomaticLyricsRetry.CurrentLookupKey = key
	return true
}

func (retry *PublicationAutomaticLyricsRetryInput) matchesLookup(receipt *PublicationPreparedLyrics, current PublicationAssetCurrentInput) bool {
	if receipt == nil || receipt.LookupKey == "" || strings.TrimSpace(current.LyricsMatch.Title) == "" ||
		strings.TrimSpace(current.LyricsMatch.Artist) == "" || receipt.Validate() != nil || !current.LRCLIBEnabled ||
		receipt.Mode != current.LyricsMode || retry.CurrentLookupKey != current.LyricsLookupKey ||
		receipt.MeasuredDuration <= 0 || math.IsNaN(receipt.MeasuredDuration) || math.IsInf(receipt.MeasuredDuration, 0) {
		return false
	}
	match := current.LyricsMatch
	match.Duration = receipt.MeasuredDuration
	return receipt.LookupKey == PublicationLyricsKey(match, current.LyricsMode) &&
		(receipt.Source == "lrclib" || receipt.Source == "none")
}

// A miss cannot revoke a confirmed hit for the same key.
func (retry *PublicationAutomaticLyricsRetryInput) unchanged(receipt *PublicationPreparedLyrics) bool {
	return retry.CurrentAssets.Lyrics.SHA256 == receipt.SHA256 ||
		receipt.Source == "none" && retry.CurrentLookupKey == receipt.LookupKey
}

// Projection summarizes a confirmed retry. The caller binds it to the installed generation.
func (retry *PublicationAutomaticLyricsRetryInput) Projection(receipt *PublicationPreparedLyrics) PublicationInitialLyricsProjection {
	projection := PublicationInitialLyricsProjection{
		Version: PublicationInitialLyricsVersion, LookupKey: receipt.LookupKey,
		Source: receipt.Source, SHA256: receipt.SHA256, ResolutionWarningCode: receipt.WarningCode,
		Outcome: PublicationAutomaticLyricsRetryNoResult, AuthorityMetadataRevision: retry.ExpectedMetadataRevision,
		AuthorityState: string(librarymetadata.StateAbsent), Authority: string(librarymetadata.AuthorityAutomatic),
		AuthorityProvenance: string(librarymetadata.ProvenanceSourceMetadata),
	}
	if receipt.Source == "lrclib" {
		projection.Outcome = PublicationOptionalLyricsExactRoundTrip
	}
	if desired := retry.Desired; desired != nil {
		projection.AuthorityState = string(desired.State)
		projection.Authority = string(desired.Authority)
		projection.AuthorityProvenance = string(desired.Provenance.Kind)
		projection.AuthorityFingerprintSHA256 = fmt.Sprintf("%x", sha256.Sum256(mustPublicationJSON(desired)))
	}
	return projection
}

func (retry *PublicationAutomaticLyricsRetryInput) unchangedEvidence(receipt *PublicationPreparedLyrics, prior json.RawMessage) json.RawMessage {
	if receipt.Source == "none" && retry.CurrentAssets.Lyrics.State == PublicationAssetEmbedded {
		// A same-key miss is not evidence that the embedded text is absent.
		return nil
	}
	projection := retry.Projection(receipt)
	projection.Generation = retry.ConfirmedCurrentGeneration
	next := mustPublicationJSON(projection)
	if sameJSONValue(prior, next) {
		return nil
	}
	return next
}
