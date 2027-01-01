package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func musicBrainzDeliveryInterruption(ctx context.Context, err error) error {
	if musicbrainz.DeliveryDeferred(ctx) || errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
		return musicbrainz.ErrDeliveryDeferred
	}
	if errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
		return err
	}
	return nil
}

type recordingLoad int

const (
	recordingMissing recordingLoad = iota
	recordingForce
	recordingDue
	recordingManual
	recordingBackground
)

// browseRecordingCards runs only in delivery or live acquisition. Callers pass
// already filtered dependencies and keep the usual D path for the remainder.
func (service *ProviderFetchService) browseRecordingCards(ctx context.Context, scope persistence.MatchingCanonicalScope,
	releases, needed []string, mode recordingLoad,
) ([]string, error) {
	_, stamped := deliverydiagnostic.ExecutionStampFromContext(ctx)
	canProbe := mode == recordingManual || stamped && mode == recordingMissing
	if canProbe {
		prior, _, err := service.cache.RecordingProbe(ctx, scope, mode == recordingManual, "")
		if err != nil {
			return nil, err
		}
		if prior.MBID != "" {
			if !prior.Accepted && musicbrainz.HasDelivery(ctx) {
				config, err := service.registry.GetMusicBrainzConfig(ctx)
				if err != nil {
					return nil, err
				}
				if config.Identity != scope.ConfigurationIdentity {
					return nil, mbcatalog.ErrSourceChanged
				}
				provider, err := service.factory.MusicBrainzForConfig(ctx, config)
				if err != nil {
					return nil, err
				}
				replay := persistence.WithRecordingProbeReplay(ctx, releases)
				if err := service.probeRecording(replay, scope, mode == recordingManual, provider, prior.MBID,
					persistence.ProviderRefreshTicket{}, prior); err != nil {
					return nil, err
				}
				return service.afterRecordingProbe(ctx, scope, prior.MBID, needed)
			}
			remaining, err := service.afterRecordingProbe(ctx, scope, prior.MBID, needed)
			if err == nil && !prior.Accepted && len(remaining) != 0 {
				return nil, musicbrainz.ErrTemporarilyUnavailable
			}
			return remaining, err
		}
	}
	if len(needed) < 2 || len(releases) == 0 {
		return needed, nil
	}
	layouts, revisions, err := service.cache.RecordingBrowseLayouts(ctx, scope, releases, needed)
	if err != nil {
		return nil, err
	}
	var probed string
	remaining, err := mbcatalog.BrowseRecordingTargets(ctx, layouts, needed, func(ctx context.Context, release string, positions, targets []string) ([]string, error) {
		if probed != "" {
			return nil, nil
		}
		config, err := service.registry.GetMusicBrainzConfig(ctx)
		if err != nil {
			return nil, err
		}
		if config.Identity != scope.ConfigurationIdentity {
			return nil, mbcatalog.ErrSourceChanged
		}
		provider, err := service.factory.MusicBrainzForConfig(ctx, config)
		if err != nil {
			return nil, err
		}
		// Targets are unique and sorted, so overlapping batches take the same
		// gate order. No transaction spans a provider request.
		var tickets map[string]persistence.ProviderRefreshTicket
		var covered []string
		for _, id := range targets {
			key := providerFetchKey{scope.ProviderSourceID, config.Identity, mbcatalog.LookupKey("recording", id)}
			releaseGate, err := service.fetchGate.acquire(ctx, key)
			if err != nil {
				return nil, err
			}
			defer releaseGate()
			if service.fetchGate.cooldownRemaining(key) > 0 {
				return nil, musicbrainz.ErrTemporarilyUnavailable
			}
		}
		ctx = persistence.WithRecordingBrowseTickets(ctx, release, revisions[release])
		wire := musicbrainz.WithPreWireCheck(ctx, func(ctx context.Context) error {
			current, err := service.registry.GetMusicBrainzConfig(ctx)
			if err != nil {
				return err
			}
			if current.Identity != config.Identity {
				return mbcatalog.ErrSourceChanged
			}
			if err := service.cache.CheckRecordingBrowseEnabled(ctx); err != nil {
				return err
			}
			// One reservation per target for the entire walk, including short
			// pages. TTL is checked after rate admission.
			if tickets == nil {
				tickets, covered, err = service.reserveRecordingTargets(ctx, scope, targets, mode)
				if err != nil {
					return err
				}
			}
			if len(tickets) <= (len(positions)+musicbrainz.RecordingBrowseLimit-1)/musicbrainz.RecordingBrowseLimit {
				return ErrMusicBrainzMetadataFresh
			}
			return nil
		})
		items, err := provider.BrowseRecordingsByRelease(wire, release, positions)
		if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
			return nil, stop
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			if errors.Is(err, ErrMusicBrainzMetadataFresh) {
				return covered, nil
			}
			code, status, _ := musicbrainz.FailureDiagnostic(err)
			if canProbe && len(tickets) > 0 && errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) && recordingProbeAllowed(code, status) {
				slog.InfoContext(ctx, "musicbrainz recording browse probe", "reason", code, "status", status)
				for _, id := range targets {
					if ticket, ok := tickets[id]; ok {
						err := service.probeRecording(ctx, scope, mode == recordingManual, provider, id, ticket, persistence.RecordingProbe{})
						if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
							return nil, stop
						}
						if errors.Is(err, ErrMusicBrainzMetadataFresh) {
							continue
						}
						probed = id
						return nil, err
					}
				}
				return nil, err
			}
			if !errors.Is(err, musicbrainz.ErrInvalidResponse) && !errors.Is(err, musicbrainz.ErrEmptyResponse) &&
				status != http.StatusNotFound && status != http.StatusBadRequest {
				if errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
					for id := range tickets {
						service.fetchGate.pause(providerFetchKey{scope.ProviderSourceID, config.Identity, mbcatalog.LookupKey("recording", id)})
					}
				}
				return nil, err
			}
			slog.InfoContext(ctx, "musicbrainz recording browse fallback", "reason", code, "status", status, "targets", len(tickets))
			return covered, nil
		}
		checked := persistence.MusicBrainzFetchedAt(ctx, service.now().UTC())
		var stale, invalid int
		for _, id := range targets {
			item, found := items[id]
			ticket, reserved := tickets[id]
			if !found || !reserved {
				continue
			}
			graph, err := normalizeBrowsedRecording(item)
			if err != nil {
				invalid++
				continue
			}
			err = service.cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
				Ticket: ticket, Payload: item.Raw, FetchedAt: checked, Graph: graph,
				Browse: &persistence.RecordingBrowseObservation{Item: item, Revision: revisions[release]},
			})
			if errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) {
				stale++
				continue
			}
			if err != nil {
				return nil, err
			}
			covered = append(covered, id)
		}
		if missing := len(targets) - len(covered); missing > 0 {
			slog.InfoContext(ctx, "musicbrainz recording browse fallback", "reason", "unresolved_recordings",
				"targets", missing, "stale", stale, "normalization_failed", invalid)
		}
		return covered, nil
	})
	if err != nil || probed == "" {
		return remaining, err
	}
	return service.afterRecordingProbe(ctx, scope, probed, needed)
}

func recordingProbeAllowed(code string, status int) bool {
	return code == "network_failure" && status == 0 || code == "http_status" && (status == http.StatusInternalServerError ||
		status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout)
}

// The browse already holds the sorted fetch gates and a reservation per MBID.
// Re-entering the catalog worker here would wait on the same gate.
func (service *ProviderFetchService) probeRecording(ctx context.Context, scope persistence.MatchingCanonicalScope,
	manual bool, provider *musicbrainz.Provider, id string, ticket persistence.ProviderRefreshTicket, probe persistence.RecordingProbe,
) error {
	recovering := probe.MBID != ""
	wire := musicbrainz.WithPreWireCheck(musicbrainz.WithRecordingProbe(ctx), func(ctx context.Context) error {
		if recovering {
			return musicbrainz.ErrTemporarilyUnavailable
		}
		if err := service.cache.CheckRecordingBrowseEnabled(ctx); err != nil {
			return err
		}
		ready, err := service.cache.MusicBrainzCatalogEntityReady(ctx, scope.ProviderSourceID, scope.ConfigurationIdentity, "recording", id)
		if err != nil {
			return err
		}
		if ready {
			return ErrMusicBrainzMetadataFresh
		}
		if musicbrainz.HasDelivery(ctx) {
			return nil
		}
		var claimed bool
		probe, claimed, err = service.cache.RecordingProbe(ctx, scope, manual, id)
		if err != nil {
			return err
		}
		if !claimed {
			return musicbrainz.ErrTemporarilyUnavailable
		}
		return nil
	})
	if !recovering && musicbrainz.HasDelivery(ctx) {
		wire = persistence.WithRecordingProbeReservation(wire, scope, manual, id, &probe)
	}
	result, err := provider.LookupRecording(wire, id)
	if err != nil {
		return err
	}
	graph, err := NormalizeMusicBrainzRecordingLookup(result)
	if err != nil {
		return musicbrainz.ErrInvalidResponse
	}
	if recovering {
		// Replay restores the original counters. A superseded response may
		// settle the probe, but cannot displace the newer card.
		ticket, err = service.cache.BeginRefresh(ctx, scope.ProviderSourceID, mbcatalog.LookupKey("recording", id), scope.ConfigurationIdentity)
		if !manual && errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) {
			return service.cache.AcceptSupersededRecordingProbe(ctx, probe)
		}
		if err != nil {
			return err
		}
	}
	return service.cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: persistence.MusicBrainzFetchedAt(ctx, service.now().UTC()), Payload: result.Raw, Graph: graph, RecordingProbe: &probe,
	})
}

func (service *ProviderFetchService) afterRecordingProbe(ctx context.Context, scope persistence.MatchingCanonicalScope,
	probed string, needed []string,
) ([]string, error) {
	keys := make([]persistence.MatchingCanonicalKey, 0, len(needed)+1)
	keys = append(keys, persistence.MatchingCanonicalKey{Kind: "recording", MBID: probed})
	for _, id := range needed {
		if id != probed {
			keys = append(keys, persistence.MatchingCanonicalKey{Kind: "recording", MBID: id})
		}
	}
	cards, err := service.cache.ReadCanonicalMatchingData(ctx, scope, keys, nil)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, key := range cards.Missing {
		if key.MBID == probed {
			return nil, musicbrainz.ErrTemporarilyUnavailable
		}
		missing = append(missing, key.MBID)
	}
	return missing, nil
}

func (service *ProviderFetchService) reserveRecordingTargets(ctx context.Context, scope persistence.MatchingCanonicalScope,
	targets []string, mode recordingLoad,
) (map[string]persistence.ProviderRefreshTicket, []string, error) {
	tickets := make(map[string]persistence.ProviderRefreshTicket)
	var covered []string
	for _, id := range targets {
		var ticket persistence.ProviderRefreshTicket
		var ready bool
		var err error
		if mode == recordingDue {
			ticket, ready, err = service.cache.ReserveMusicBrainzCardIfNeeded(ctx, scope.ProviderSourceID, scope.ConfigurationIdentity,
				"recording", id, persistence.MusicBrainzReserveTTL)
		} else {
			if mode != recordingForce {
				ready, err = service.cache.MusicBrainzCatalogEntityReady(ctx, scope.ProviderSourceID, scope.ConfigurationIdentity, "recording", id)
			}
			if !ready && err == nil {
				ticket, err = service.cache.BeginRefresh(ctx, scope.ProviderSourceID, mbcatalog.LookupKey("recording", id), scope.ConfigurationIdentity)
			}
		}
		if err != nil {
			return nil, nil, err
		}
		if ready {
			covered = append(covered, id)
		} else {
			tickets[id] = ticket
		}
	}
	return tickets, covered, nil
}

func (transport catalogTransport) BrowseMissingRecordings(ctx context.Context, scope persistence.MatchingCanonicalScope, releases, needed []string, force bool) ([]string, error) {
	mode := recordingBackground
	if transport.recovery {
		mode = recordingMissing
	}
	if force {
		mode = recordingForce
	}
	return transport.service.browseRecordingCards(ctx, scope, releases, needed, mode)
}

func (service *ProviderFetchService) executeRecordingBatch(ctx context.Context, args persistence.MusicBrainzCatalogEntityArgs) error {
	if args.EntityKind != "recording" || args.TTL && args.Manual {
		return ErrCatalogEntityInvalid
	}
	for _, id := range args.RecordingIDs {
		if !validProviderMBID(id) {
			return ErrCatalogEntityInvalid
		}
	}
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: args.SourceID, ConfigurationIdentity: args.ConfigurationIdentity}
	mode := recordingBackground
	if args.TTL {
		mode = recordingDue
	} else if args.Manual {
		mode = recordingManual
	}
	remaining, err := service.browseRecordingCards(ctx, scope, []string{args.MBID}, args.RecordingIDs, mode)
	if err != nil || len(remaining) == 0 {
		return err
	}
	if args.TTL {
		repository, ok := service.operations.(musicBrainzTTLSweepRepository)
		if !ok {
			return ErrCatalogEntityInvalid
		}
		source, err := service.ResolveCurrentMusicBrainzSource(ctx)
		if err != nil {
			return err
		}
		if source.ID != args.SourceID || source.ConfigurationIdentity != args.ConfigurationIdentity {
			return ErrCatalogEntityStale
		}
		hours, err := service.registry.GetMusicBrainzMetadataTTLHours(ctx)
		if err != nil {
			return err
		}
		sweep := NewMusicBrainzTTLSweep(service, repository, service.river)
		for _, id := range remaining {
			candidate := persistence.MusicBrainzTTLCandidate{Kind: "recording", MBID: id}
			if err := sweep.admit(ctx, source, candidate, time.Duration(hours)*time.Hour, service.now().UTC()); err != nil {
				return err
			}
		}
		return nil
	}
	if !args.Manual {
		// The enrichment ledger owns the uncovered IDs and hands them to
		// independent direct jobs when this browse completes.
		return nil
	}
	starter, ok := service.operations.(activeProviderOperationStarter)
	if !ok {
		return ErrCatalogEntityInvalid
	}
	for _, id := range remaining {
		op, err := service.PrepareOperation(ctx, "recording_lookup", id, 0, 0, true)
		if err != nil {
			return err
		}
		if *op.ProviderSourceID != args.SourceID || *op.ProviderConfigurationIdentity != args.ConfigurationIdentity {
			return ErrCatalogEntityStale
		}
		if _, err := starter.StartOrReuseActiveProviderOperation(ctx, op, service.river, ProviderFetchOperationArgs{OperationID: op.ID}); err != nil {
			return err
		}
	}
	return nil
}
