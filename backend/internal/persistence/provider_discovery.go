package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func isMusicBrainzDiscoveryKey(key string) bool {
	return strings.HasPrefix(key, "artist-search:") || strings.HasPrefix(key, "release-search:") ||
		strings.HasPrefix(key, "recording-search:") || strings.HasPrefix(key, "artist-release-browse:")
}

// ApplySuccessfulDiscovery accepts one request's discovery response without
// reserving or persisting a shared response-cache entry.
func (repository *ProviderCacheRepository) ApplySuccessfulDiscovery(ctx context.Context, response ProviderSuccessfulResponse) error {
	return repository.applySuccessfulDiscovery(ctx, response, nil, nil, nil)
}

// ApplySuccessfulArtistBrowse saves the browse result and its artist-card
// delivery together, under the same configuration and operation fences.
func (repository *ProviderCacheRepository) ApplySuccessfulArtistBrowse(ctx context.Context, response ProviderSuccessfulResponse, client RiverInserter) error {
	ticket := response.Ticket
	target, ok := strings.CutPrefix(ticket.CacheKey, "artist-release-browse:")
	artist, _, hasPage := strings.Cut(target, ":")
	id, err := canonicalArtistMBID(artist)
	if !ok || !hasPage || err != nil || id == uuid.Nil || response.Delivery == nil {
		return fmt.Errorf("apply successful artist browse: invalid target or delivery")
	}
	return repository.applySuccessfulDiscovery(ctx, response, nil, nil, func(ctx context.Context, tx bun.Tx) error {
		return enqueueArtistCardTx(ctx, tx, client, MusicBrainzArtistCardArgs{
			SourceID: ticket.ProviderSourceID, ConfigurationIdentity: ticket.ConfigurationIdentity, ArtistMBID: id.String(),
		})
	})
}

func (repository *ProviderCacheRepository) ApplySuccessfulDiscographyPage(ctx context.Context, response ProviderSuccessfulResponse, owner ArtistDiscographyOwner, artist string, progress ArtistDiscographyProgress, previousOffset int, claim *ArtistDiscographyClaim) error {
	var accepted ArtistDiscographyProgress
	return repository.applySuccessfulDiscovery(ctx, response,
		func(ctx context.Context, tx bun.Tx) error {
			if err := lockArtistDiscographyOwner(ctx, tx, owner, response.Ticket.ProviderSourceID, response.Ticket.ConfigurationIdentity, artist); err != nil {
				return err
			}
			return nil
		},
		func(ctx context.Context, tx bun.Tx) error {
			key := ArtistDiscographyKey{ProviderSourceID: response.Ticket.ProviderSourceID, ConfigurationIdentity: response.Ticket.ConfigurationIdentity, ArtistMBID: artist}
			if err := lockArtistDiscographyClaim(ctx, tx, claim, owner, key); err != nil {
				return err
			}
			var err error
			accepted, err = validateArtistDiscographyProgress(ctx, tx, owner, response, artist, progress, previousOffset)
			return err
		},
		func(ctx context.Context, tx bun.Tx) error {
			return saveArtistDiscographyProgress(ctx, tx, owner, response.Ticket.ProviderSourceID, response.Ticket.ConfigurationIdentity, artist, accepted)
		})
}

func (repository *ProviderCacheRepository) applySuccessfulDiscovery(ctx context.Context, response ProviderSuccessfulResponse, beforeSource, beforeGraph, afterGraph func(context.Context, bun.Tx) error) error {
	var fetchOrder int64
	return retryProviderProjection(ctx, response, func(attempt ProviderSuccessfulResponse) error {
		return repository.applyDiscoveryAttempt(ctx, attempt, &fetchOrder, beforeSource, beforeGraph, afterGraph)
	})
}

func (repository *ProviderCacheRepository) applyDiscoveryAttempt(ctx context.Context, response ProviderSuccessfulResponse, fetchOrder *int64, beforeSource, beforeGraph, afterGraph func(context.Context, bun.Tx) error) error {
	ticket := response.Ticket
	kind := ""
	for prefix, operation := range map[string]string{
		"artist-search:":         "provider_artist_search",
		"release-search:":        "provider_release_search",
		"recording-search:":      "provider_recording_search",
		"artist-release-browse:": "provider_artist_release_browse",
	} {
		if strings.HasPrefix(ticket.CacheKey, prefix) {
			kind = operation
			break
		}
	}
	if kind == "" || ticket.ProviderSourceID == uuid.Nil || ticket.ProviderID == uuid.Nil ||
		ticket.ConfigurationIdentity == "" || ticket.Generation != 0 || ticket.FetchOrder != 0 || response.FetchedAt.IsZero() {
		return fmt.Errorf("apply successful discovery: invalid ticket or fetch time")
	}
	if err := validProviderJSON(response.Payload, false); err != nil {
		return fmt.Errorf("apply successful discovery: invalid payload: %w", err)
	}
	if response.Graph.Complete {
		return fmt.Errorf("apply successful discovery: graph must be sparse")
	}
	for _, entity := range response.Graph.Entities {
		if entity.Authority > 2 || entity.Complete || entity.Kind == "recording" {
			return fmt.Errorf("apply successful discovery: graph contains authoritative content")
		}
		for _, evidence := range entity.FieldEvidence {
			if evidence.Authority > 2 {
				return fmt.Errorf("apply successful discovery: graph contains authoritative evidence")
			}
		}
	}
	if err := validateDirectRecordingObservation(response, "musicbrainz", kind); err != nil {
		return err
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var mandatory *mandatoryArtistSearchScope
		if kind == "provider_artist_search" && response.Delivery != nil {
			var err error
			mandatory, err = lockMandatoryArtistSearchScope(ctx, tx, response.Delivery.OperationID)
			if err != nil {
				return err
			}
			if mandatory != nil {
				if err := mandatory.validateDelivery(*response.Delivery); err != nil {
					return err
				}
				if epoch := mandatory.Operation.MandatoryArtistSearchLastChargedEpoch; epoch == nil || *epoch != response.Delivery.ExecutionEpoch {
					return ErrMandatoryArtistSearchStale
				}
			}
		}
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("apply successful discovery: acquire output admission gate: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("apply successful discovery: lock configuration: %w", err)
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("apply successful discovery: read configuration: %w", err)
		}
		if identity != ticket.ConfigurationIdentity {
			return fmt.Errorf("apply successful discovery: configuration changed")
		}
		if beforeSource != nil {
			if err := beforeSource(ctx, tx); err != nil {
				return err
			}
		}
		if response.Delivery != nil {
			fence := response.Delivery
			if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
				return fmt.Errorf("apply successful discovery: invalid operation delivery fence")
			}
			var operationKind, state, operationIdentity, key string
			var attempt int
			var epoch int64
			var jobID sql.NullInt64
			var sourceID uuid.UUID
			if err := tx.NewRaw(`SELECT kind,state,attempt,river_job_id,provider_source_id,provider_configuration_identity,provider_cache_key,provider_execution_epoch
				FROM operation WHERE id=? FOR UPDATE`, fence.OperationID).Scan(ctx, &operationKind, &state, &attempt, &jobID, &sourceID, &operationIdentity, &key, &epoch); err != nil {
				return fmt.Errorf("apply successful discovery: read operation delivery: %w", err)
			}
			if operationKind != kind || state != "running" || attempt != fence.Attempt || !jobID.Valid || jobID.Int64 != fence.RiverJobID ||
				epoch != fence.ExecutionEpoch || sourceID != ticket.ProviderSourceID || operationIdentity != ticket.ConfigurationIdentity || key != ticket.CacheKey {
				return fmt.Errorf("apply successful discovery: operation delivery is stale")
			}
		}
		var source ProviderSource
		var code string
		if err := tx.NewRaw(`SELECT source.id,source.provider_id,source.endpoint,source.configuration_identity,provider.code
			FROM provider_source source JOIN provider ON provider.id=source.provider_id WHERE source.id=? FOR SHARE OF source`, ticket.ProviderSourceID).
			Scan(ctx, &source.ID, &source.ProviderID, &source.Endpoint, &source.ConfigurationIdentity, &code); err != nil {
			return fmt.Errorf("apply successful discovery: read source: %w", err)
		}
		if code != "musicbrainz" || source.ProviderID != ticket.ProviderID || source.ConfigurationIdentity != ticket.ConfigurationIdentity {
			return fmt.Errorf("apply successful discovery: source configuration changed")
		}
		if beforeGraph != nil {
			if err := beforeGraph(ctx, tx); err != nil {
				return err
			}
		}
		if err := lockProviderGraphWriteKeys(ctx, tx, source.ProviderID, ticket.CacheKey, response.Graph); err != nil {
			return err
		}
		// A database retry is not a newer provider observation.
		if *fetchOrder == 0 {
			if err := tx.NewRaw(`SELECT nextval('provider_fetch_order_seq')`).Scan(ctx, fetchOrder); err != nil {
				return fmt.Errorf("apply successful discovery: allocate fetch order: %w", err)
			}
		}
		ticket.FetchOrder = *fetchOrder
		ticket.Generation = 1
		cards, err := observeProviderCards(ctx, tx, ticket.ProviderSourceID, response.Graph)
		if err != nil {
			return err
		}
		accepted, err := applyProviderSourceGraph(ctx, tx, ticket, response.Graph)
		if err != nil {
			return fmt.Errorf("apply successful discovery: save source projection: %w", err)
		}
		if err := applyProviderGraph(ctx, tx, ticket, response.Graph, accepted); err != nil {
			return fmt.Errorf("apply successful discovery: save graph: %w", err)
		}
		if afterGraph != nil {
			if err := afterGraph(ctx, tx); err != nil {
				return err
			}
		}
		if mandatory != nil {
			if err := captureMandatoryArtistSearch(ctx, tx, mandatory, response.Payload, nullablePointer(response.Revision)); err != nil {
				return fmt.Errorf("apply successful discovery: capture mandatory artist search: %w", err)
			}
		} else if response.Delivery != nil {
			fence := *response.Delivery
			if err := captureMatchingArtistResponse(ctx, tx, fence, source, ticket.CacheKey, response.Payload, nullablePointer(response.Revision)); err != nil {
				return fmt.Errorf("apply successful discovery: capture artist response: %w", err)
			}
			if err := repository.captureManualPickerSearchResult(ctx, tx, fence, ticket, response.Payload, response.Revision); err != nil {
				return fmt.Errorf("apply successful discovery: capture manual picker result: %w", err)
			}
			if err := repository.captureAutomaticFallbackSearchReceipt(ctx, tx, fence, ticket, response.Payload, response.Revision); err != nil {
				return fmt.Errorf("apply successful discovery: capture fallback response: %w", err)
			}
			if err := captureLibraryRecordingSearchResult(ctx, tx, fence, ticket, response.Payload); err != nil {
				return fmt.Errorf("apply successful discovery: capture library recording response: %w", err)
			}
		}
		if err := requestProviderRefreshPublicationReconciliation(ctx, tx, ticket, accepted); err != nil {
			return fmt.Errorf("apply successful discovery: request publication reconciliation: %w", err)
		}
		return cards.validateCardWrites(ctx, tx)
	})
}
