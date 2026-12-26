package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var (
	ErrCatalogEntityInvalid = errors.New("invalid MusicBrainz catalog entity job")
	ErrCatalogEntityStale   = errors.New("MusicBrainz catalog entity configuration changed")
)

// ExecuteCatalogEntity fills a missing direct card without refreshing accepted data.
func (service *ProviderFetchService) ExecuteCatalogEntity(ctx context.Context, args persistence.MusicBrainzCatalogEntityArgs) error {
	args.MBID = strings.ToLower(strings.TrimSpace(args.MBID))
	if args.SourceID == uuid.Nil || args.ConfigurationIdentity == "" || !validProviderMBID(args.MBID) ||
		(args.EntityKind != "release" && args.EntityKind != "recording") {
		return ErrCatalogEntityInvalid
	}
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return err
	}
	if config.Identity != args.ConfigurationIdentity {
		return ErrCatalogEntityStale
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return service.catalogEntityFenceError(ctx, args, err)
	}
	if source.ID != args.SourceID {
		return ErrCatalogEntityStale
	}
	if len(args.RecordingIDs) != 0 {
		return service.executeRecordingBatch(ctx, args)
	}
	key := args.EntityKind + "-lookup:" + args.MBID
	_, err = fetchProviderResponsePinnedAcceptedMissingOnly(service, ctx, config, source, key,
		func(provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
			current, err := service.registry.GetMusicBrainzConfig(ctx)
			if err != nil {
				return musicbrainz.LookupResult{}, persistence.ProviderGraph{}, nil, "", err
			}
			if current.Identity != args.ConfigurationIdentity {
				return musicbrainz.LookupResult{}, persistence.ProviderGraph{}, nil, "", ErrCatalogEntityStale
			}
			var result musicbrainz.LookupResult
			if args.EntityKind == "release" {
				result, err = provider.LookupRelease(ctx, args.MBID)
			} else {
				result, err = provider.LookupRecording(ctx, args.MBID)
			}
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			var graph persistence.ProviderGraph
			if args.EntityKind == "release" {
				graph, err = NormalizeMusicBrainzReleaseLookup(result)
			} else {
				graph, err = NormalizeMusicBrainzRecordingLookup(result)
			}
			return result, graph, result.Raw, "", err
		}, nil, true)
	if err != nil {
		return service.catalogEntityFenceError(ctx, args, err)
	}
	return nil
}

// Keep the generic retryable outage error, attaching only confirmed transport
// facts. Do not retain upstream error text or change the error's retry identity.
func catalogEntityUnavailable(cause error) error {
	code, status, _ := musicbrainz.FailureDiagnostic(cause)
	switch code {
	case "http_status":
		if status >= deliverydiagnostic.HTTPStatusMin && status <= deliverydiagnostic.HTTPStatusMax {
			return deliverydiagnostic.WithFacts(musicbrainz.ErrTemporarilyUnavailable, deliverydiagnostic.Facts{
				Reason: code, HTTPStatus: status,
			})
		}
	case "http_deadline":
		return deliverydiagnostic.WithFacts(musicbrainz.ErrTemporarilyUnavailable, deliverydiagnostic.Facts{Reason: code})
	case "network_failure":
		return deliverydiagnostic.WithFacts(musicbrainz.ErrTemporarilyUnavailable, deliverydiagnostic.Facts{Reason: "network_error"})
	}
	return musicbrainz.ErrTemporarilyUnavailable
}

func (service *ProviderFetchService) catalogEntityFenceError(ctx context.Context, args persistence.MusicBrainzCatalogEntityArgs, cause error) error {
	if errors.Is(cause, ErrCatalogEntityStale) {
		return cause
	}
	current, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return errors.Join(cause, fmt.Errorf("recheck MusicBrainz configuration: %w", err))
	}
	if current.Identity != args.ConfigurationIdentity {
		return ErrCatalogEntityStale
	}
	return cause
}
