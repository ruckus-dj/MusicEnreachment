package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// A terminal lookup outcome, never proof of a saved response or permission
// to refresh. The worker records this stage only after acceptance rolls back.
const CatalogMatchRefreshRequiredStage = "refresh_required"

var ErrCatalogMatchRefreshRequired = errors.New("catalog match requires a separate MusicBrainz refresh")

func (o providerDeliveryObservation) catalogMatchLookup() bool {
	if o.kind != "provider_release_lookup" {
		return false
	}
	var intent struct {
		Release *uuid.UUID `json:"catalog_match_release_id"`
	}
	return json.Unmarshal([]byte(o.input), &intent) == nil && intent.Release != nil
}

// Even equal content advances checked_at and can verify a pending target.
// The card evidence CAS also covers concurrent changes to inbound redirects.
func guardCatalogMatchReplacement(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, mbid string) error {
	var pending bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND configuration_identity=? AND entity_kind='release'
		AND status='replacement_pending' AND (mbid=?::uuid OR replacement_mbid=?::uuid))`,
		ticket.ProviderSourceID, ticket.ConfigurationIdentity, mbid, mbid).Scan(ctx, &pending)
	if err != nil {
		return err
	}
	if pending {
		return ErrCatalogMatchRefreshRequired
	}
	return nil
}

type CatalogMatchEdition struct {
	Provider  string    `json:"provider"`
	ID        uuid.UUID `json:"id"`
	EditionID uuid.UUID `json:"edition_id"`
}

// Local selection names a provider_release row. MusicBrainz selection names
// a completed library lookup, never an incoming or specialized rematch job.
// Reuse the candidate's proof in the same snapshot as the key translation.
func (repository *LibraryRepository) ResolveCatalogMatchEdition(ctx context.Context, release uuid.UUID, provider string, id uuid.UUID) (CatalogMatchEdition, error) {
	result := CatalogMatchEdition{Provider: provider}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var source catalogdb.Source
		plan := catalogMatchPlan{provider: localProviderID}
		switch provider {
		case "local":
			if err := catalogMatchAccess(ctx, tx, release, provider); err != nil {
				return err
			}
			if err := tx.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND id=?`,
				localProviderID, id).Scan(ctx, &result.EditionID); err != nil {
				return err
			}
			result.ID = id
		case "musicbrainz":
			var err error
			source, err = catalogMatchSource(ctx, tx, release)
			if err != nil {
				return err
			}
			plan.provider = source.ProviderID
			err = tx.NewRaw(`SELECT r.id,r.provider_key FROM operation op
				JOIN provider_release r ON r.provider_id=? AND r.provider_key=op.input_snapshot->>'mbid'
				JOIN provider_response_cache c ON c.provider_source_id=op.provider_source_id
					AND c.provider_id=r.provider_id AND c.cache_key=op.provider_cache_key
				WHERE op.id=? AND op.kind='provider_release_lookup' AND op.state='succeeded'
					AND op.provider_source_id=? AND op.provider_configuration_identity=?
					AND op.input_snapshot->>'catalog_match_release_id'=?
					AND op.input_snapshot->>'rematch_candidate' IS NULL
					AND op.provider_cache_key='release-lookup:'||r.provider_key
					AND (op.stage='provider_cache_fresh' OR (op.stage='provider_response_saved'
						AND op.provider_result_kind='response' AND op.provider_result_epoch=op.provider_execution_epoch
						AND op.provider_result_generation=c.accepted_generation
						AND op.provider_result_digest=sha256(convert_to(c.payload::text,'UTF8'))))`,
				source.ProviderID, id, source.ID, source.ConfigurationIdentity, release.String()).Scan(ctx, &result.EditionID, &result.ID)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrCatalogMatchStale
			}
			if err != nil {
				return err
			}
		default:
			return ErrCatalogMatchInvalid
		}
		plan.preview.EditionID = result.EditionID
		snapshot, _, err := plan.projection(ctx, tx, source, false)
		if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingRecordingCardsUnavailable) {
			return ErrCatalogMatchBlocked
		}
		if err != nil {
			return err
		}
		if len(snapshot.Releases) != 1 || snapshot.Releases[0].ID != result.EditionID || len(snapshot.Releases[0].Tracks) == 0 ||
			(provider == "musicbrainz" && snapshot.Releases[0].ProviderKey != result.ID.String()) {
			return ErrCatalogMatchBlocked
		}
		return nil
	})
	if err != nil {
		return CatalogMatchEdition{}, err
	}
	return result, nil
}
