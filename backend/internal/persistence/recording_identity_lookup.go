package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type recordingIdentityReservation struct {
	Intent RecordingIdentityIntent
	Fence  ProviderDeliveryFence
}

// Share the per-key pause on actual provider failures. A rejected admission
// or a competing binding change must never postpone normal TTL work.
func recordingIdentityLookupFailed(op *Operation) bool {
	if op.Kind != "provider_recording_lookup" || op.ProviderSourceID == nil ||
		op.ProviderConfigurationIdentity == nil || op.ProviderCacheKey == nil {
		return false
	}
	switch op.Stage {
	case "provider_entity_not_found", "provider_entity_replaced", MusicBrainzUnavailableStage:
		var input struct {
			Identity *RecordingIdentityIntent `json:"recording_identity"`
		}
		return json.Unmarshal(op.InputSnapshot, &input) == nil && input.Identity != nil
	default:
		return false
	}
}

func (i *RecordingIdentityIntent) lookupKey() string {
	return "recording-lookup:" + i.TargetID.String()
}

// A lookup may create the target registry row. It cannot require an issue,
// an existing target, or publication of every position sharing this owner.
func (i *RecordingIdentityIntent) authorizeLookup(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, config string) error {
	if !i.valid() || i.Provider != "musicbrainz" {
		return ErrRecordingIdentityInvalid
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE app_setting,catalog_policy,musicbrainz_accepted_alias,
		provider_local_recording IN SHARE MODE NOWAIT`); err != nil {
		return err
	}
	if err := CheckCatalogEnabled(ctx, tx, i.Provider); err != nil {
		return err
	}
	source, found, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return err
	}
	if !found || source.ID != sourceID || source.ConfigurationIdentity != config {
		return ErrRecordingIdentityStale
	}
	var allowed bool
	err = tx.NewRaw(`SELECT true FROM release_track rt
		JOIN release_track pos ON pos.release_id=rt.release_id
		JOIN track_publication p ON p.position_id=pos.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
		JOIN provider_local_recording x ON x.local_recording_id=rt.recording_id AND x.provider_id=?
		JOIN provider_recording a ON (a.provider_id,a.id,a.binding_provider_key)=
			(x.provider_id,x.provider_recording_id,x.binding_provider_key)
		WHERE rt.release_id=? AND rt.recording_id=? AND a.provider_key=?
		LIMIT 1 FOR SHARE OF rt,pos,p,a,x NOWAIT`, source.ProviderID, i.ReleaseID, i.RecordingID,
		i.CurrentID.String()).Scan(ctx, &allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRecordingIdentityStale
	}
	if err != nil {
		return err
	}
	// A successful check alone could enable the merge worker. Refuse both
	// ends of a pending replacement, including an as-yet unknown target.
	var blocked bool
	err = tx.NewRaw(`SELECT EXISTS (SELECT FROM musicbrainz_accepted_alias WHERE provider_id=?
			AND entity_kind='recording' AND old_mbid IN (?,?))
		OR EXISTS (SELECT FROM provider_local_recording WHERE provider_id=? AND binding_provider_key=?)
		OR EXISTS (SELECT FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND configuration_identity=?
			AND entity_kind='recording' AND status='replacement_pending' AND (mbid=? OR replacement_mbid=?))`,
		source.ProviderID, i.CurrentID, i.TargetID, source.ProviderID, i.TargetID.String(),
		sourceID, config, i.TargetID, i.TargetID).Scan(ctx, &blocked)
	if err == nil && blocked {
		return ErrRecordingIdentityBlocked
	}
	return err
}

// Check TTL even for a malformed or incomplete projection. Missing proof
// does not authorize a forced fetch. The worker repeats this at the wire.
func (i *RecordingIdentityIntent) lookupDue(ctx context.Context, tx bun.Tx, source uuid.UUID, config string) error {
	if err := i.authorizeLookup(ctx, tx, source, config); err != nil {
		return err
	}
	hours, err := musicBrainzCardTTLHours(ctx, tx)
	if errors.Is(err, errInvalidMusicBrainzTTL) {
		return ErrRecordingIdentityBlocked
	}
	if err != nil {
		return err
	}
	var recent, cooling bool
	err = tx.NewRaw(`SELECT EXISTS (SELECT FROM provider_source_entity WHERE provider_source_id=?
			AND entity_kind='recording' AND provider_key=? AND last_successful_check_at>clock_timestamp()-?*interval '1 hour'),
		EXISTS (SELECT FROM provider_musicbrainz_ttl_cooldown WHERE provider_source_id=? AND configuration_identity=?
			AND operation_kind='provider_recording_lookup' AND provider_cache_key=? AND cooldown_until>clock_timestamp())`,
		source, i.TargetID.String(), hours, source, config, i.lookupKey()).Scan(ctx, &recent, &cooling)
	if err != nil {
		return err
	}
	if recent {
		return ErrRecordingIdentityBlocked
	}
	if cooling {
		return ErrMusicBrainzTTLCooling
	}
	return nil
}

func (repository *ProviderCacheRepository) ReserveRecordingIdentityLookup(ctx context.Context, source uuid.UUID, config string, i RecordingIdentityIntent, fence ProviderDeliveryFence) (ProviderRefreshTicket, bool, error) {
	if !i.valid() || i.Provider != "musicbrainz" {
		return ProviderRefreshTicket{}, false, ErrRecordingIdentityInvalid
	}
	var ticket ProviderRefreshTicket
	var fresh bool
	err := retryProviderDBRollback(ctx, func() error {
		var err error
		ticket, fresh, err = repository.tryReserveMusicBrainzCard(ctx, source, config, "recording", i.TargetID.String(),
			musicBrainzReserveIdentity, nil, &recordingIdentityReservation{i, fence})
		return err
	})
	return ticket, fresh, err
}

func (o providerDeliveryObservation) checkRecordingIdentity(ticket ProviderRefreshTicket) error {
	var input struct {
		MBID     string                   `json:"mbid"`
		Identity *RecordingIdentityIntent `json:"recording_identity"`
	}
	if o.kind == "provider_recording_lookup" {
		if err := json.Unmarshal([]byte(o.input), &input); err != nil {
			return err
		}
	}
	r := ticket.recordingIdentity
	if r == nil && input.Identity == nil {
		return nil
	}
	if r == nil || input.Identity == nil || *input.Identity != r.Intent || o.fence != r.Fence ||
		ticket.CacheKey != r.Intent.lookupKey() || input.MBID != r.Intent.TargetID.String() {
		return ErrRecordingIdentityStale
	}
	return nil
}
