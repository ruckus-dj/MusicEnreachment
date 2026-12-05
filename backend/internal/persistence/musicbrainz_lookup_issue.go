package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const (
	MusicBrainzLookupNotFound           = "not_found"
	MusicBrainzLookupReplacementPending = "replacement_pending"
)

// MusicBrainzLookupIssue is a reversible observation about one direct lookup.
// ReplacementMBID is populated only when the provider confirmed a replacement.
type MusicBrainzLookupIssue struct {
	Status          string
	ReplacementMBID string
	ObservedAt      time.Time
}

// ReleaseMusicBrainzLookupIssueDelivery makes only the unsettled lookup
// delivery retryable after a failed observation transaction.
func (repository *ProviderCacheRepository) ReleaseMusicBrainzLookupIssueDelivery(ctx context.Context, fence ProviderDeliveryFence) error {
	_, err := repository.db.ExecContext(ctx, `UPDATE operation
		SET provider_delivery_claimed_at=NULL, provider_execution_epoch=provider_execution_epoch+1
		WHERE id=? AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND kind IN ('provider_artist_lookup','provider_release_lookup','provider_recording_lookup')
		AND state='running' AND provider_delivery_claimed_at IS NOT NULL`,
		fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch)
	if err != nil {
		return fmt.Errorf("release unsettled MusicBrainz lookup: %w", err)
	}
	return nil
}

func musicBrainzDirectLookupKey(key string) (string, string, bool) {
	for _, kind := range []string{"artist", "release", "recording"} {
		if id, ok := strings.CutPrefix(key, kind+"-lookup:"); ok {
			parsed, err := uuid.Parse(id)
			return kind, id, err == nil && parsed != uuid.Nil && parsed.String() == id
		}
	}
	return "", "", false
}

// RecordMusicBrainzLookupIssue records only authoritative direct lookup outcomes;
// it never changes the last accepted response or normalized provider graph.
func (repository *ProviderCacheRepository) RecordMusicBrainzLookupIssue(ctx context.Context, ticket ProviderRefreshTicket, fence *ProviderDeliveryFence, issue MusicBrainzLookupIssue) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		return recordMusicBrainzLookupIssue(ctx, tx, ticket, fence, issue)
	})
}

func recordMusicBrainzLookupIssue(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, fence *ProviderDeliveryFence, issue MusicBrainzLookupIssue) error {
	kind, mbid, ok := musicBrainzDirectLookupKey(ticket.CacheKey)
	if !ok || ticket.ProviderSourceID == uuid.Nil || ticket.ProviderID == uuid.Nil || ticket.ConfigurationIdentity == "" || ticket.Generation < 1 || ticket.FetchOrder < 1 || issue.ObservedAt.IsZero() {
		return fmt.Errorf("record MusicBrainz lookup issue: invalid ticket or observation")
	}
	if issue.Status != MusicBrainzLookupNotFound && issue.Status != MusicBrainzLookupReplacementPending {
		return fmt.Errorf("record MusicBrainz lookup issue: invalid status")
	}
	if issue.Status == MusicBrainzLookupNotFound && issue.ReplacementMBID != "" {
		return fmt.Errorf("record MusicBrainz lookup issue: not found cannot have a replacement")
	}
	if issue.Status == MusicBrainzLookupReplacementPending {
		id, err := uuid.Parse(issue.ReplacementMBID)
		if err != nil || id == uuid.Nil || id.String() != issue.ReplacementMBID || issue.ReplacementMBID == mbid {
			return fmt.Errorf("record MusicBrainz lookup issue: invalid replacement")
		}
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
		return fmt.Errorf("record MusicBrainz lookup issue: lock configuration: %w", err)
	}
	var currentIdentity string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &currentIdentity); err != nil {
		return fmt.Errorf("record MusicBrainz lookup issue: read configuration: %w", err)
	}
	if currentIdentity != ticket.ConfigurationIdentity {
		return fmt.Errorf("record MusicBrainz lookup issue: configuration changed")
	}
	if fence != nil {
		if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
			return fmt.Errorf("record MusicBrainz lookup issue: invalid delivery fence")
		}
		var operationKind, state, identity, key string
		var attempt int
		var job sql.NullInt64
		var epoch int64
		var source uuid.UUID
		if err := tx.NewRaw(`SELECT kind, state, attempt, river_job_id, provider_source_id, provider_configuration_identity, provider_cache_key, provider_execution_epoch FROM operation WHERE id=? FOR UPDATE`, fence.OperationID).Scan(ctx, &operationKind, &state, &attempt, &job, &source, &identity, &key, &epoch); err != nil {
			return fmt.Errorf("record MusicBrainz lookup issue: read delivery: %w", err)
		}
		if !isProviderOperationKind(operationKind) || state != "running" || attempt != fence.Attempt || !job.Valid || job.Int64 != fence.RiverJobID || epoch != fence.ExecutionEpoch || source != ticket.ProviderSourceID || identity != ticket.ConfigurationIdentity || key != ticket.CacheKey {
			return fmt.Errorf("record MusicBrainz lookup issue: delivery is stale")
		}
	}
	var providerID uuid.UUID
	var identity, providerCode string
	if err := tx.NewRaw(`SELECT s.provider_id,s.configuration_identity,p.code FROM provider_source s JOIN provider p ON p.id=s.provider_id WHERE s.id=? FOR UPDATE OF s`, ticket.ProviderSourceID).Scan(ctx, &providerID, &identity, &providerCode); err != nil {
		return fmt.Errorf("record MusicBrainz lookup issue: read source: %w", err)
	}
	if providerID != ticket.ProviderID || identity != ticket.ConfigurationIdentity || providerCode != "musicbrainz" {
		return fmt.Errorf("record MusicBrainz lookup issue: source configuration changed")
	}
	var generation, order int64
	var accepted sql.NullInt64
	if err := tx.NewRaw(`SELECT generation,fetch_order,accepted_generation FROM provider_response_cache WHERE provider_source_id=? AND provider_id=? AND cache_key=? FOR UPDATE`, ticket.ProviderSourceID, ticket.ProviderID, ticket.CacheKey).Scan(ctx, &generation, &order, &accepted); err != nil {
		return fmt.Errorf("record MusicBrainz lookup issue: read reservation: %w", err)
	}
	if generation != ticket.Generation || order != ticket.FetchOrder || (accepted.Valid && accepted.Int64 >= ticket.Generation) {
		return fmt.Errorf("record MusicBrainz lookup issue: reservation is stale or already accepted")
	}
	result, err := tx.NewRaw(`INSERT INTO musicbrainz_lookup_issue (provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
   VALUES (?,?,?,?,?,NULLIF(?, '')::uuid,?,?,?)
   ON CONFLICT (provider_source_id,configuration_identity,entity_kind,mbid) DO UPDATE SET status=EXCLUDED.status,replacement_mbid=EXCLUDED.replacement_mbid,observed_at=EXCLUDED.observed_at,generation=EXCLUDED.generation,fetch_order=EXCLUDED.fetch_order
   WHERE musicbrainz_lookup_issue.fetch_order < EXCLUDED.fetch_order OR (musicbrainz_lookup_issue.fetch_order = EXCLUDED.fetch_order AND musicbrainz_lookup_issue.status = EXCLUDED.status AND musicbrainz_lookup_issue.replacement_mbid IS NOT DISTINCT FROM EXCLUDED.replacement_mbid)`, ticket.ProviderSourceID, ticket.ConfigurationIdentity, kind, mbid, issue.Status, issue.ReplacementMBID, issue.ObservedAt, ticket.Generation, ticket.FetchOrder).Exec(ctx)
	if err != nil {
		return fmt.Errorf("record MusicBrainz lookup issue: save observation: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("record MusicBrainz lookup issue: inspect observation: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("record MusicBrainz lookup issue: conflicting or stale observation")
	}
	return notifyMusicBrainzLookupIssueChange(ctx, tx, ticket.ProviderID, kind, mbid)
}

func notifyMusicBrainzLookupIssueChange(ctx context.Context, tx bun.Tx, providerID uuid.UUID, kind, mbid string) error {
	if kind != "release" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT public.notify_data_change('library-release', binding.local_release_id)
		FROM provider_release r JOIN provider_local_release binding
		ON binding.provider_id=r.provider_id AND binding.provider_release_id=r.id
		WHERE r.provider_id=? AND r.provider_key=?`, providerID, mbid)
	if err != nil {
		return fmt.Errorf("notify library of MusicBrainz status change: %w", err)
	}
	return nil
}

// GetMusicBrainzLookupIssue reads the observation for a source, configuration,
// entity kind and MBID. A missing observation is returned as nil.
func (repository *ProviderCacheRepository) GetMusicBrainzLookupIssue(ctx context.Context, sourceID uuid.UUID, configurationIdentity, kind, mbid string) (*MusicBrainzLookupIssue, error) {
	parsedKind, _, valid := musicBrainzDirectLookupKey(kind + "-lookup:" + mbid)
	if sourceID == uuid.Nil || configurationIdentity == "" || !valid || parsedKind != kind {
		return nil, fmt.Errorf("get MusicBrainz lookup issue: invalid identity")
	}
	var issue MusicBrainzLookupIssue
	err := repository.db.NewRaw(`SELECT status, COALESCE(replacement_mbid::text, ''), observed_at FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND configuration_identity=? AND entity_kind=? AND mbid=?`, sourceID, configurationIdentity, kind, mbid).Scan(ctx, &issue.Status, &issue.ReplacementMBID, &issue.ObservedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get MusicBrainz lookup issue: %w", err)
	}
	return &issue, nil
}
