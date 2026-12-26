package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type firstLyricsResultReader interface {
	ReadPublicationFirstLyricsResult(context.Context, uuid.UUID, string) (*persistence.PublicationFirstLyricsResult, int64, error)
}

type firstLyricsRequestRepository interface {
	firstLyricsResultReader
	EnqueueAutomaticAlbumFirstLyrics(context.Context, persistence.PublicationAutoAlbumRequest, []persistence.AutomaticAlbumFirstLyricsArgs, persistence.RiverInserter) (bool, error)
}

type firstLyricsProviderRepository interface {
	firstPublicationContextReader
	firstLyricsResultReader
	ReadAutomaticAlbumFirstLyricsRequest(context.Context, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error)
	SavePublicationFirstLyricsResult(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.PublicationFirstLyricsWriteWitness, persistence.PublicationFirstLyricsResult, persistence.RiverInserter) error
	ReleaseAutomaticAlbumFirstLyrics(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.AutomaticAlbumJobExecution, persistence.RiverInserter) error
	ExhaustAutomaticAlbumFirstLyrics(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.AutomaticAlbumJobExecution, persistence.RiverInserter) error
}

func (service *PublicationAssetPreparer) ExhaustAutomaticAlbumFirstLyrics(ctx context.Context, args persistence.AutomaticAlbumFirstLyricsArgs, execution persistence.AutomaticAlbumJobExecution) error {
	repository, ok := service.repository.(firstLyricsProviderRepository)
	if !ok {
		return errors.New("automatic album first lyrics worker is unavailable")
	}
	return repository.ExhaustAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
}

// resolveAutomaticAlbumCurrentLyrics classifies local authority first, then
// reads the definitive provider result for the position. A nonempty key with
// ready=false is an unmet lookup, not a no-lyrics answer.
func (service *LibraryPublications) resolveAutomaticAlbumCurrentLyrics(
	ctx context.Context, snapshot *persistence.LibraryFirstPublicationContext, selected *persistence.FirstPublicationSource, enabled bool, mode string, exhaustedKey string,
) (lyrics persistence.PublicationPreparedLyrics, key string, ready bool, err error) {
	lyrics, lookup, ready, err := currentAutomaticAlbumLyrics(snapshot, selected, enabled, mode)
	if lookup == nil {
		return lyrics, "", ready, err
	}
	reader, ok := service.repository.(firstLyricsResultReader)
	if !ok {
		return lyrics, "", false, nil
	}
	key = persistence.PublicationLyricsKey(*lookup, mode)
	result, _, err := reader.ReadPublicationFirstLyricsResult(ctx, snapshot.Library.PositionID, key)
	if err == nil && result == nil && key == exhaustedKey {
		lyrics.WarningCode = "lyrics_lookup_failed"
		return lyrics, key, true, nil
	}
	if err != nil || result == nil {
		return lyrics, key, false, err
	}
	lyrics, err = result.Prepared(mode)
	return lyrics, key, err == nil, err
}

// PrepareAutomaticAlbumFirstLyrics reads the inputs and calls LRCLIB without
// claiming an album, position, or publication attempt.
func (service *PublicationAssetPreparer) PrepareAutomaticAlbumFirstLyrics(ctx context.Context, args persistence.AutomaticAlbumFirstLyricsArgs, execution persistence.AutomaticAlbumJobExecution) error {
	repository, ok := service.repository.(firstLyricsProviderRepository)
	planning, canPlan := service.registry.(firstPublicationFormatSettings)
	if !ok || !canPlan || service.river == nil || service.lyrics == nil || service.lyrics.provider.Load == nil {
		return errors.New("automatic album first lyrics worker is unavailable")
	}
	// Several album deliveries can target the same position. Once its result
	// exists, release this exact demand without reconstructing the album or
	// waiting for a source that's already being published by another delivery.
	current, version, err := repository.ReadPublicationFirstLyricsResult(ctx, args.PositionID, args.LookupKey)
	if err != nil {
		return err
	}
	if current != nil {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	request, err := repository.ReadAutomaticAlbumFirstLyricsRequest(ctx, args.ApplyOperationID)
	if err != nil || request == nil {
		return err
	}
	if len(request.PositionWorkIDs(args.PositionID)) == 0 {
		return nil
	}
	lookup, initial, err := readAutomaticAlbumFirstLyricsLookup(ctx, repository, planning, request, args)
	if err != nil {
		return err
	}
	if lookup == nil || persistence.PublicationLyricsKey(*lookup, initial.LyricsMode) != args.LookupKey {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	remote, lookupErr := service.lyrics.provider.Lookup(ctx, *lookup, domain.Default, domain.LyricsType(initial.LyricsMode))
	// Recheck after HTTP without holding a lock. A new source or policy may
	// have made the result irrelevant, even though the position still exists.
	request, err = repository.ReadAutomaticAlbumFirstLyricsRequest(ctx, args.ApplyOperationID)
	if err != nil || request == nil {
		return err
	}
	if len(request.PositionWorkIDs(args.PositionID)) == 0 {
		return nil
	}
	currentLookup, witness, err := readAutomaticAlbumFirstLyricsLookup(ctx, repository, planning, request, args)
	if err != nil && !errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) && !errors.Is(err, ErrAutomaticAlbumCurrentPositionBusy) {
		return err
	}
	if currentLookup == nil || persistence.PublicationLyricsKey(*currentLookup, witness.LyricsMode) != args.LookupKey {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	if lookupErr != nil {
		return fmt.Errorf("resolve first publication lyrics: %w", lookupErr)
	}
	result := persistence.PublicationFirstLyricsResult{Outcome: remote.Outcome}
	if remote.Outcome == lrclib.LookupFound {
		digest := sha256.Sum256([]byte(remote.Lyrics))
		result.Lyrics, result.LyricsSHA256 = &remote.Lyrics, digest[:]
	}
	if (remote.Outcome == lrclib.LookupFound || remote.Outcome == lrclib.LookupNoSyncedLyrics) && lrclib.LyricsFormat(remote.Track.PlainLyrics) == "plain" {
		digest := sha256.Sum256([]byte(remote.Track.PlainLyrics))
		result.PlainLyrics, result.PlainSHA256 = &remote.Track.PlainLyrics, digest[:]
	}
	if _, err := result.Prepared("any"); err != nil {
		return fmt.Errorf("resolve first publication lyrics: %w", err)
	}

	witness.ExpectedVersion = version
	err = repository.SavePublicationFirstLyricsResult(ctx, args, witness, result, service.river)
	if errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	return err
}

func readAutomaticAlbumFirstLyricsLookup(
	ctx context.Context,
	repository firstPublicationContextReader,
	planning firstPublicationFormatSettings,
	request *persistence.PublicationAutoAlbumRequest,
	args persistence.AutomaticAlbumFirstLyricsArgs,
) (*lrclib.Metadata, persistence.PublicationFirstLyricsWriteWitness, error) {
	var witness persistence.PublicationFirstLyricsWriteWitness
	snapshot, err := repository.ReadLibraryFirstPublicationContext(ctx, request.ReleaseID, args.PositionID)
	if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
		return nil, witness, nil
	}
	if err != nil {
		return nil, witness, err
	}
	if snapshot == nil || snapshot.Library == nil || snapshot.Library.ActiveEpoch != request.OutputEpoch || snapshot.Library.Current != nil {
		return nil, witness, nil
	}
	if snapshot.Library.ActiveAttempt != nil {
		return nil, witness, automaticAlbumPositionBusy(snapshot.Library.ActiveAttempt.ID)
	}
	runtime, err := planning.ReadPublicationPlanningSettings(ctx)
	if err != nil {
		return nil, witness, err
	}
	choice, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioPublicationFormat(runtime.PublicationFormat), request, args.PositionID)
	if errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) {
		// The ordinary dispatcher still treats lost source availability as a
		// skipped album. Keep this live lookup instead of giving it that verdict.
		return nil, witness, err
	}
	if err != nil {
		return nil, witness, nil
	}
	selected := firstPublicationSourceForChoice(snapshot, choice)
	_, lookup, _, err := currentAutomaticAlbumLyrics(snapshot, selected, runtime.LRCLIBEnabled, runtime.LyricsMode)
	if err != nil || lookup == nil {
		return nil, witness, err
	}
	witness = persistence.PublicationFirstLyricsWriteWitness{
		LyricsMode: runtime.LyricsMode, ReleaseID: request.ReleaseID, OutputEpoch: request.OutputEpoch,
		AssociationID: selected.AssociationID, MediaVariantID: selected.Selection.MediaVariantID,
		DecisionMethod: request.PositionSourceDecisionMethod(args.PositionID),
		SourceMetadata: *selected.Input.AnalysedMetadata,
	}
	return lookup, witness, nil
}
