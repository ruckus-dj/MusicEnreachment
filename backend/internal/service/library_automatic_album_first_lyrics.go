package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type firstLyricsResultReader interface {
	ReadPublicationFirstLyricsResult(context.Context, uuid.UUID, string) (*persistence.PublicationFirstLyricsResult, error)
}

type firstLyricsRequestRepository interface {
	firstLyricsResultReader
	EnqueueAutomaticAlbumFirstLyrics(context.Context, persistence.PublicationAutoAlbumRequest, []persistence.AutomaticAlbumFirstLyricsArgs, persistence.CurrentFirstLyricsLookupKey, persistence.RiverInserter) (bool, error)
}

func currentFirstLyricsLookupKey(request persistence.PublicationAutoAlbumRequest) persistence.CurrentFirstLyricsLookupKey {
	return func(_ context.Context, snapshot *persistence.LibraryFirstPublicationContext, values map[string]string) (string, error) {
		if snapshot.Library.Current != nil {
			return "", nil
		}
		if snapshot.Library.ActiveAttempt != nil {
			return "", ErrAutomaticAlbumCurrentPositionBusy
		}
		runtime, err := settings.ParsePublicationPlanningValues(values)
		if err != nil {
			return "", err
		}
		choice, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioPublicationFormat(runtime.PublicationFormat), &request, snapshot.Library.PositionID)
		if err != nil {
			return "", automaticAlbumDecisionAt(request, snapshot.Library.PositionID, err)
		}
		_, lookup, ready, err := currentAutomaticAlbumLyrics(snapshot, firstPublicationSourceForChoice(snapshot, choice), runtime.LRCLIBEnabled)
		if err != nil {
			return "", automaticAlbumDecisionAt(request, snapshot.Library.PositionID, err)
		}
		if lookup != nil {
			return lookup.ExactLookupKey(), nil
		}
		if !ready {
			return "", ErrAutomaticAlbumCurrentSourcePending
		}
		return "", nil
	}
}

type firstLyricsProviderRepository interface {
	firstPublicationContextReader
	firstLyricsResultReader
	ReadAutomaticAlbumFirstLyricsRequest(context.Context, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error)
	SavePublicationFirstLyricsResult(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.PublicationFirstLyricsResult, persistence.RiverInserter) error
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
// reads only the result for the exact provider query derived from this source.
// A nonempty key with ready=false is an unmet lookup, not a no-lyrics answer.
func (service *LibraryPublications) resolveAutomaticAlbumCurrentLyrics(
	ctx context.Context, snapshot *persistence.LibraryFirstPublicationContext, selected *persistence.FirstPublicationSource, enabled bool,
) (lyrics persistence.PublicationPreparedLyrics, key string, ready bool, err error) {
	lyrics, lookup, ready, err := currentAutomaticAlbumLyrics(snapshot, selected, enabled)
	if lookup == nil {
		return lyrics, "", ready, err
	}
	reader, ok := service.repository.(firstLyricsResultReader)
	if !ok {
		return lyrics, "", false, nil
	}
	key = lookup.ExactLookupKey()
	result, err := reader.ReadPublicationFirstLyricsResult(ctx, snapshot.Library.PositionID, key)
	if err != nil || result == nil {
		return lyrics, key, false, err
	}
	lyrics, err = result.Prepared()
	return lyrics, key, err == nil, err
}

// PrepareAutomaticAlbumFirstLyrics doesn't claim a position or a publication
// attempt. A restarted or replacement delivery can obtain the same exact fact.
func (service *PublicationAssetPreparer) PrepareAutomaticAlbumFirstLyrics(ctx context.Context, args persistence.AutomaticAlbumFirstLyricsArgs, execution persistence.AutomaticAlbumJobExecution) error {
	repository, ok := service.repository.(firstLyricsProviderRepository)
	planning, canPlan := service.registry.(firstPublicationFormatSettings)
	if !ok || !canPlan || service.river == nil || service.lyrics == nil || service.lyrics.lookup == nil {
		return errors.New("automatic album first lyrics worker is unavailable")
	}
	request, err := repository.ReadAutomaticAlbumFirstLyricsRequest(ctx, args.ApplyOperationID)
	if err != nil || request == nil {
		return err
	}
	if len(request.PositionWorkIDs(args.PositionID)) == 0 {
		return nil
	}
	snapshot, err := repository.ReadLibraryFirstPublicationContext(ctx, request.ReleaseID, args.PositionID)
	if errors.Is(err, persistence.ErrPublicationPositionNotFound) {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	if err != nil {
		return err
	}
	if snapshot == nil || snapshot.Library == nil || snapshot.Library.ActiveEpoch != request.OutputEpoch || snapshot.Library.Current != nil {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	if snapshot.Library.ActiveAttempt != nil {
		return ErrAutomaticAlbumCurrentPositionBusy
	}
	runtime, err := planning.ReadPublicationPlanningSettings(ctx)
	if err != nil {
		return err
	}
	choice, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioPublicationFormat(runtime.PublicationFormat), request, args.PositionID)
	if errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) {
		// The ordinary dispatcher still treats lost source availability as a
		// skipped album. Keep this live lookup instead of giving it that verdict.
		return err
	}
	if err != nil {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	selected := firstPublicationSourceForChoice(snapshot, choice)
	_, lookup, _, err := currentAutomaticAlbumLyrics(snapshot, selected, runtime.LRCLIBEnabled)
	if errors.Is(err, ErrAutomaticAlbumCurrentManualLyricsRequired) {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	if err != nil {
		return err
	}
	if lookup == nil || lookup.ExactLookupKey() != args.LookupKey {
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	current, err := repository.ReadPublicationFirstLyricsResult(ctx, args.PositionID, args.LookupKey)
	if err != nil {
		return err
	}
	if current != nil {
		// Another album demand may have obtained the same result. Its wake only
		// covered that demand; reconsider this one too.
		return repository.ReleaseAutomaticAlbumFirstLyrics(ctx, args, execution, service.river)
	}
	remote, err := service.lyrics.lookup.Lookup(ctx, *lookup)
	if err != nil {
		return fmt.Errorf("resolve exact first publication lyrics: %w", err)
	}
	result := persistence.PublicationFirstLyricsResult{Outcome: remote.Outcome}
	if remote.Outcome == lrclib.LookupFound {
		digest := sha256.Sum256([]byte(remote.Lyrics))
		result.Lyrics, result.LyricsSHA256 = &remote.Lyrics, digest[:]
	}
	if _, err := result.Prepared(); err != nil {
		return fmt.Errorf("resolve exact first publication lyrics: %w", err)
	}
	return repository.SavePublicationFirstLyricsResult(ctx, args, result, service.river)
}
