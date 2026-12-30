package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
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
		}, false)
	})
}

func (repository *ProviderCacheRepository) ApplySuccessfulDiscographyPage(ctx context.Context, response ProviderSuccessfulResponse, owner ArtistDiscographyOwner, artist string, progress ArtistDiscographyProgress, previousOffset int, claim *ArtistDiscographyClaim) error {
	key := ArtistDiscographyKey{
		ProviderSourceID: response.Ticket.ProviderSourceID, ConfigurationIdentity: response.Ticket.ConfigurationIdentity,
		ArtistMBID: artist,
	}
	var page *artistDiscographyPageProgress
	return repository.applySuccessfulDiscovery(ctx, response,
		func(ctx context.Context, tx bun.Tx) error {
			return observeArtistDiscographyOwner(ctx, tx, owner, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID)
		},
		func(ctx context.Context, tx bun.Tx) error {
			if err := observeArtistDiscographyClaim(ctx, tx, claim, owner, key); err != nil {
				return err
			}
			// A projection retry must still advance the checkpoint that this page validated.
			if page != nil {
				return nil
			}
			var err error
			page, err = validateArtistDiscographyProgress(ctx, tx, owner, response, key, progress, previousOffset)
			return err
		},
		func(ctx context.Context, tx bun.Tx) error {
			if claim == nil || claim.Key != key {
				return ErrArtistDiscographyClaimStale
			}
			if err := renewArtistDiscographyClaim(ctx, tx, claim, owner); err != nil {
				return err
			}
			return saveArtistDiscographyProgress(ctx, tx, owner, key, page)
		})
}

func (repository *ProviderCacheRepository) applySuccessfulDiscovery(ctx context.Context, response ProviderSuccessfulResponse, beforeSource, beforeGraph, afterGraph func(context.Context, bun.Tx) error) error {
	var fetchOrder int64
	if tickets := deliveryTickets(ctx); tickets != nil {
		if tickets.DiscoveryOrder <= 0 || !tickets.fetched.Equal(response.FetchedAt) {
			return ErrMusicBrainzDeliveryJournal
		}
		fetchOrder = tickets.DiscoveryOrder
	}
	var retry mandatoryArtistSearchRetry
	if response.Delivery != nil {
		fence := *response.Delivery
		response.Delivery = &fence
	}
	err := repository.saveProviderProjection(ctx, response, func(attempt ProviderSuccessfulResponse) error {
		return repository.applyDiscoveryAttempt(ctx, attempt, &fetchOrder, beforeSource, beforeGraph, afterGraph, &retry)
	})
	if errors.Is(err, errArtistReceiptAlreadyCaptured) {
		return nil
	}
	return err
}

func (repository *ProviderCacheRepository) applyDiscoveryAttempt(ctx context.Context, response ProviderSuccessfulResponse, fetchOrder *int64, beforeSource, beforeGraph, afterGraph func(context.Context, bun.Tx) error, retry *mandatoryArtistSearchRetry) error {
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
			mandatory, err = retry.observe(ctx, tx, response.Delivery.OperationID)
			if err != nil {
				return err
			}
			if mandatory != nil {
				if err := mandatory.validateDelivery(*response.Delivery); err != nil {
					return err
				}
			}
		}
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("apply successful discovery: acquire output admission gate: %w", err)
		}
		if mandatory == nil {
			if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
				return fmt.Errorf("apply successful discovery: lock configuration: %w", err)
			}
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
		var delivery providerDeliveryObservation
		if mandatory != nil {
			child := mandatory.Operation
			if child.State != "running" || *child.ProviderSourceID != ticket.ProviderSourceID ||
				*child.ProviderConfigurationIdentity != ticket.ConfigurationIdentity || *child.ProviderCacheKey != ticket.CacheKey {
				return ErrMandatoryArtistSearchStale
			}
			// Use the same child observation that established matching
			// authority, not a second read that can see a different result.
			delivery = providerDeliveryObservation{
				fence: *response.Delivery, kind: child.Kind, input: string(child.InputSnapshot),
				revision: child.ProviderResultRevision, mandatory: child,
			}
			if !mandatory.chargedInEpoch(delivery.fence.ExecutionEpoch) {
				// Rescue changes the lease, never the epoch that paid for the GET.
				// Bind the exact bytes to the last debit and the current River claim.
				t := deliveryTickets(ctx)
				stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
				if t == nil || !t.replay || !ok || stamp.JobID != delivery.fence.RiverJobID ||
					!mandatory.chargedInEpoch(t.ChargedEpoch) || t.ChargedEpoch >= delivery.fence.ExecutionEpoch {
					return ErrMandatoryArtistSearchStale
				}
				var confirmed bool
				err := tx.Tx.QueryRowContext(ctx, `SELECT true FROM river_job j JOIN provider_musicbrainz_delivery d
					ON d.obligation=j.metadata->>'mb_scope' AND d.job_id=j.id
					WHERE j.id=$1 AND j.state='running' AND j.attempt=$2 AND j.attempted_at=$3
					AND NOT jsonb_exists(j.metadata,'cancel_attempted_at') AND j.args->>'operation_id'=$4
					AND (j.metadata->>'mb_application_attempt')::int=$5 AND d.fingerprint=$6
					AND d.state='complete' AND d.attempts=$7 AND d.payload=$8 AND d.obligation=$11
					AND (d.authority->>'ChargedEpoch')::bigint=$9 AND (d.authority->>'DiscoveryOrder')::bigint=$10
					FOR SHARE OF j,d`, stamp.JobID, stamp.Attempt, stamp.AttemptedAt, child.ID.String(), child.Attempt,
					t.fingerprint, child.MandatoryArtistSearchAttempts, []byte(response.Payload), t.ChargedEpoch, *fetchOrder, t.obligation).Scan(&confirmed)
				if errors.Is(err, sql.ErrNoRows) {
					return ErrMandatoryArtistSearchStale
				}
				if err != nil {
					return err
				}
				delivery.replayedCharge = t.ChargedEpoch
			}
		} else if response.Delivery != nil {
			var err error
			delivery, err = observeProviderDelivery(ctx, tx, ticket, *response.Delivery)
			if err != nil {
				return fmt.Errorf("apply successful discovery: read operation delivery: %w", err)
			}
			if delivery.kind != kind {
				return fmt.Errorf("apply successful discovery: operation delivery is stale")
			}
		}
		var source ProviderSource
		var code string
		sourceQuery := `SELECT source.id,source.provider_id,source.endpoint,source.configuration_identity,provider.code
			FROM provider_source source JOIN provider ON provider.id=source.provider_id WHERE source.id=?`
		if mandatory == nil {
			sourceQuery += ` FOR SHARE OF source`
		}
		if err := tx.NewRaw(sourceQuery, ticket.ProviderSourceID).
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
		accepted, err := applyProviderSourceGraph(ctx, tx, ticket, response.Graph, &cards)
		if err != nil {
			return fmt.Errorf("apply successful discovery: save source projection: %w", err)
		}
		if err := applyProviderGraph(ctx, tx, ticket, response.Graph, accepted); err != nil {
			return fmt.Errorf("apply successful discovery: save graph: %w", err)
		}
		if response.Delivery != nil {
			if err := delivery.save(ctx, tx, ticket, "discovery", response.Payload); err != nil {
				return err
			}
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
			if err := mandatory.confirmDelivery(ctx, tx); err != nil {
				return err
			}
			// A lock wait at either late write can outlast the claim even
			// when the competing transaction leaves the row unchanged.
			if err := mandatory.readClock(ctx, tx); err != nil {
				return err
			}
			if !mandatory.claimLive() {
				return ErrMandatoryArtistSearchExpired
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
			if err := captureLibraryRecordingSearchResult(ctx, tx, delivery, ticket, response.Payload); err != nil {
				return fmt.Errorf("apply successful discovery: capture library recording response: %w", err)
			}
		}
		if err := requestProviderRefreshPublicationReconciliation(ctx, tx, ticket, accepted); err != nil {
			return fmt.Errorf("apply successful discovery: request publication reconciliation: %w", err)
		}
		if err := cards.advanceChanges(ctx, tx); err != nil {
			return err
		}
		return cards.validateCardWrites(ctx, tx)
	})
}
