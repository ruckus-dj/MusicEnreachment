package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const musicBrainzTTLSweepBudget = 32

type musicBrainzTTLSweepRepository interface {
	ListMusicBrainzTTLDue(context.Context, uuid.UUID, string, time.Duration, time.Time, int) ([]persistence.MusicBrainzTTLCandidate, error)
	AdmitMusicBrainzTTL(context.Context, *persistence.Operation, persistence.RiverInserter, river.JobArgs, time.Duration, time.Time, int) (persistence.MusicBrainzTTLAdmission, error)
}

// publishedEditionRechecker returns nil only after durable acceptance for
// all affected albums, including decisions to retain the current edition.
type publishedEditionRechecker interface {
	RecheckPublishedEditions(ctx context.Context, code string, sourceID uuid.UUID, configurationIdentity string, delta *persistence.MusicBrainzEditionDelta) error
}

type editionDeltaStore interface {
	ReadyEditionDelta(context.Context, persistence.AutomaticFallbackProviderSource, time.Time) (*persistence.MusicBrainzEditionDelta, error)
	ReviewUnboundArtists(context.Context, persistence.AutomaticFallbackProviderSource, persistence.MusicBrainzEditionDelta, persistence.PublishedChangeScorer) error
	AcknowledgeEditionDelta(context.Context, persistence.AutomaticFallbackProviderSource, persistence.MusicBrainzEditionDelta, persistence.PublishedChangeScorer) error
}

// MusicBrainzTTLSweep verifies persisted replacement evidence and admits
// durable refresh jobs. It performs no provider or filesystem I/O.
type MusicBrainzTTLSweep struct {
	fetch      *ProviderFetchService
	repository musicBrainzTTLSweepRepository
	river      persistence.RiverInserter
	Rechecker  publishedEditionRechecker
}

func NewMusicBrainzTTLSweep(fetch *ProviderFetchService, repository musicBrainzTTLSweepRepository, client persistence.RiverInserter) *MusicBrainzTTLSweep {
	return &MusicBrainzTTLSweep{fetch: fetch, repository: repository, river: client}
}

func (sweep *MusicBrainzTTLSweep) Sweep(ctx context.Context) error {
	if sweep == nil || sweep.fetch == nil || sweep.repository == nil || sweep.river == nil {
		return errors.New("MusicBrainz TTL sweep is unavailable")
	}
	source, err := sweep.fetch.ResolveCurrentMusicBrainzSource(ctx)
	if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	hours, err := sweep.fetch.registry.GetMusicBrainzMetadataTTLHours(ctx)
	if err != nil {
		return fmt.Errorf("read MusicBrainz metadata TTL: %w", err)
	}
	ttl, now := time.Duration(hours)*time.Hour, sweep.fetch.now().UTC()
	// Reserve one of the outstanding TTL slots for compilation lists.
	candidates, err := sweep.repository.ListMusicBrainzTTLDue(ctx, source.ID, source.ConfigurationIdentity, ttl, now, musicBrainzTTLSweepBudget-1)
	if errors.Is(err, persistence.ErrCatalogDisabled) {
		return nil
	}
	if err != nil {
		return err
	}
	var due []string
	for _, candidate := range candidates {
		if candidate.Kind == "recording" {
			due = append(due, candidate.MBID)
		}
	}
	if len(due) > 1 {
		scope := persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}
		layouts, _, err := sweep.fetch.cache.RecordingBrowseLayouts(ctx, scope, nil, due)
		if err != nil {
			return err
		}
		due, err = mbcatalog.BrowseRecordingTargets(ctx, layouts, due, func(ctx context.Context, id string, positions, targets []string) ([]string, error) {
			eligible, err := sweep.fetch.cache.TTLRecordingBrowseTargets(ctx, scope, id, targets)
			if err != nil || len(eligible) <= (len(positions)+musicbrainz.RecordingBrowseLimit-1)/musicbrainz.RecordingBrowseLimit {
				return nil, err
			}
			return eligible, sweep.fetch.cache.EnqueueDueRecordingBrowse(ctx, sweep.river, scope, id, eligible)
		})
		if err != nil {
			return err
		}
	}
	for _, candidate := range candidates {
		if candidate.Kind == "recording" && !slices.Contains(due, candidate.MBID) {
			continue
		}
		if err := sweep.admit(ctx, source, candidate, ttl, now); err != nil {
			return err
		}
	}
	cutoff := now.Add(-ttl)
	if err := sweep.fetch.cache.ReconcileMusicBrainzReplacements(ctx, source, cutoff); err != nil {
		return err
	}
	if err := sweep.fetch.cache.EnqueueDueGroups(ctx, sweep.river, source.ID, source.ConfigurationIdentity, now, cutoff); err != nil {
		return err
	}
	initialErr := sweep.fetch.cache.ReviewInitialArtist(ctx, source, now, scorePublishedChanges)
	return errors.Join(initialErr, sweep.deliverEditionDelta(ctx, sweep.fetch.cache, source, now))
}

func (sweep *MusicBrainzTTLSweep) deliverEditionDelta(ctx context.Context, store editionDeltaStore, source persistence.AutomaticFallbackProviderSource, now time.Time) error {
	if sweep.Rechecker == nil {
		return nil
	}
	delta, err := store.ReadyEditionDelta(ctx, source, now)
	if err != nil || delta == nil {
		return err
	}
	checked := *delta
	checked.Keys = slices.Clone(delta.Keys)
	if err := sweep.Rechecker.RecheckPublishedEditions(ctx, "musicbrainz", source.ID, source.ConfigurationIdentity,
		&checked); err != nil {
		if delta.Kind == "artist" && errors.Is(err, persistence.ErrEditionScoreBlocked) && ctx.Err() == nil {
			other := store.ReviewUnboundArtists(ctx, source, *delta, scorePublishedChanges)
			if other != nil && !persistence.PublishedEditionPending(other) {
				return errors.Join(err, other)
			}
		}
		// Waiting for evidence or a manual review is normal. Keep the list
		// pending without backing off the entire periodic sweep in River.
		if persistence.PublishedEditionPending(err) {
			return nil
		}
		return err
	}
	if checked.Kind != delta.Kind || checked.ListMBID != delta.ListMBID || checked.Revision != delta.Revision {
		return persistence.ErrIncomingMatchConflict
	}
	checked.Keys = delta.Keys
	err = store.AcknowledgeEditionDelta(ctx, source, checked, scorePublishedChanges)
	if persistence.PublishedEditionPending(err) {
		return nil
	}
	return err
}

func (sweep *MusicBrainzTTLSweep) admit(ctx context.Context, source persistence.AutomaticFallbackProviderSource, candidate persistence.MusicBrainzTTLCandidate, ttl time.Duration, now time.Time) error {
	kind, limit := candidate.Kind+"_lookup", 0
	if candidate.Kind == "artist_discography" {
		kind, limit = "artist_discography", mbcatalog.ArtistDiscographyPageSize
	}
	operation, err := sweep.fetch.PrepareOperation(ctx, kind, candidate.MBID, 0, limit, false)
	if err != nil {
		return fmt.Errorf("prepare MusicBrainz TTL operation: %w", err)
	}
	// PrepareOperation re-reads configuration; do not admit a candidate
	// selected from a source that changed between the two reads.
	if *operation.ProviderSourceID != source.ID || *operation.ProviderConfigurationIdentity != source.ConfigurationIdentity {
		return errors.New("MusicBrainz configuration changed during TTL sweep")
	}
	var intent providerFetchIntent
	if err := json.Unmarshal(operation.InputSnapshot, &intent); err != nil {
		return fmt.Errorf("decode MusicBrainz TTL intent: %w", err)
	}
	intent.TTLRefresh = true
	operation.InputSnapshot, err = json.Marshal(intent)
	if err != nil {
		return fmt.Errorf("encode MusicBrainz TTL intent: %w", err)
	}
	args := ProviderFetchOperationArgs{OperationID: operation.ID, Discography: intent.Discography}
	if _, err := sweep.repository.AdmitMusicBrainzTTL(ctx, operation, sweep.river, MusicBrainzTTLBackgroundArgs(args), ttl, now, 4); err != nil {
		return fmt.Errorf("admit MusicBrainz TTL operation: %w", err)
	}
	return nil
}
