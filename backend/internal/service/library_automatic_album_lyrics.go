package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type automaticAlbumLyricsInput struct {
	Authority persistence.PublicationInitialLyricsInput `json:"authority"`
	Tags      map[string][]string                       `json:"tags"`
	Lookup    lrclib.Metadata                           `json:"lookup"`
	Enabled   bool                                      `json:"enabled"`
}

// automaticAlbumLyricsCapture binds the result to the exact selected analysis,
// association, edition, initial-lyrics authority, and provider inputs. The
// digest is recomputed again from the locked first-admission snapshot.
func automaticAlbumLyricsCapture(
	snapshot *persistence.LibraryFirstPublicationContext,
	source *persistence.FirstPublicationSource,
	enabled bool,
) (persistence.AutomaticAlbumPositionInput, error) {
	input := persistence.PublicationInputs{Audio: &source.Input}
	lyrics := automaticAlbumLyricsInput{
		Authority: *initialLyricsAuthorityInput(snapshot),
		Tags:      initialLyricsCapture(input).Tags,
		Lookup:    initialLyricsLookupMetadataFromFrozen(input),
		Enabled:   enabled,
	}
	raw, err := json.Marshal(lyrics)
	if err != nil {
		return persistence.AutomaticAlbumPositionInput{}, fmt.Errorf("encode automatic album lyrics inputs: %w", err)
	}
	witness, err := json.Marshal(struct {
		Edition     uuid.UUID
		Association uuid.UUID
		Source      persistence.PublicationAudioInput
		Lyrics      json.RawMessage
	}{snapshot.ArtworkEditionMBID, source.AssociationID, source.Input, raw})
	if err != nil {
		return persistence.AutomaticAlbumPositionInput{}, fmt.Errorf("encode automatic album lyrics witness: %w", err)
	}
	sum := sha256.Sum256(witness)
	return persistence.AutomaticAlbumPositionInput{
		PositionID: snapshot.Library.PositionID, Fingerprint: hex.EncodeToString(sum[:]), LyricsInput: raw,
	}, nil
}

type automaticAlbumLyricsRepository interface {
	ReadAutomaticAlbumLyricsInput(context.Context, persistence.AutomaticAlbumLyricsArgs, persistence.AutomaticAlbumJobExecution) (*persistence.AutomaticAlbumPositionInput, error)
	SettleAutomaticAlbumLyrics(context.Context, persistence.AutomaticAlbumLyricsArgs, persistence.AutomaticAlbumJobExecution, persistence.PublicationPreparedLyrics, persistence.RiverInserter) error
}

// PrepareAutomaticAlbumLyrics resolves the frozen pre-publication authority
// without a CURRENT generation or a held publication position.
func (service *PublicationAssetPreparer) PrepareAutomaticAlbumLyrics(ctx context.Context, args persistence.AutomaticAlbumLyricsArgs, execution persistence.AutomaticAlbumJobExecution) error {
	repository, ok := service.repository.(automaticAlbumLyricsRepository)
	if !ok {
		return errors.New("automatic album lyrics repository is unavailable")
	}
	capture, err := repository.ReadAutomaticAlbumLyricsInput(ctx, args, execution)
	if err != nil || capture == nil {
		return err
	}
	var input automaticAlbumLyricsInput
	if err := json.Unmarshal(capture.LyricsInput, &input); err != nil {
		return fmt.Errorf("decode automatic album lyrics inputs: %w", err)
	}
	record, err := resolveInitialPublicationLyricsWithSetting(ctx, service.lyrics, input.Authority, input.Tags, input.Lookup, &input.Enabled)
	if err != nil {
		return err
	}
	return repository.SettleAutomaticAlbumLyrics(ctx, args, execution, persistence.PublicationPreparedLyrics{
		Source: record.Source, Lyrics: record.Lyrics, SHA256: record.SHA256, WarningCode: record.WarningCode,
	}, service.river)
}
