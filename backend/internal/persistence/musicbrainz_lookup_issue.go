package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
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
	ConflictReason  string `bun:"conflict_reason"`
	CanRematch      bool   `bun:"can_rematch"`
}

// PauseMusicBrainzDelivery releases a pre-dispatch claim without settling its
// dependencies. A completed reservation is refundable only for this exact epoch.
func (repository *ProviderCacheRepository) PauseMusicBrainzDelivery(ctx context.Context, fence ProviderDeliveryFence, budget *MandatoryArtistSearchBudget, reserved int, retryAt time.Time) (bool, error) {
	if budget != nil {
		if reserved == 0 {
			return repository.DeferMandatoryArtistSearch(ctx, fence, budget.Attempts, retryAt)
		}
		return repository.deferMandatoryArtistSearch(ctx, fence, reserved, retryAt, budget)
	}
	// A catalog pause releases the claim, not the direct lookup attempt.
	// Keep its original deadline across snoozes, even if it already expired.
	result, err := repository.db.ExecContext(ctx, operationWriteSQL(`UPDATE operation
		SET provider_delivery_claimed_at=NULL, provider_execution_epoch=provider_execution_epoch+1,
			state='queued', stage='queued', updated_at=clock_timestamp(),
			started_at=CASE WHEN kind IN ('provider_artist_lookup','provider_release_lookup','provider_recording_lookup')
				THEN started_at END
		WHERE id=? AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND kind IN ('provider_artist_lookup','provider_release_lookup','provider_recording_lookup',
			'provider_artist_search','provider_release_search','provider_recording_search','provider_artist_release_browse')
		AND NOT mandatory_artist_search AND state='running' AND provider_delivery_claimed_at IS NOT NULL`),
		fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch)
	if err != nil {
		return false, fmt.Errorf("pause MusicBrainz delivery: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

// ReleaseMusicBrainzLookupDeliveryForRetry invalidates only the exact running
// claim. The River job, durable attempt, and waiting dependencies are unchanged.
func (repository *ProviderCacheRepository) ReleaseMusicBrainzLookupDeliveryForRetry(ctx context.Context, fence ProviderDeliveryFence) (bool, error) {
	result, err := repository.db.ExecContext(ctx, operationWriteSQL(`UPDATE operation
		SET provider_delivery_claimed_at=NULL, provider_execution_epoch=provider_execution_epoch+1
		WHERE id=? AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND kind IN ('provider_artist_lookup','provider_release_lookup','provider_recording_lookup')
		AND state='running' AND provider_delivery_claimed_at IS NOT NULL`),
		fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch)
	if err != nil {
		return false, fmt.Errorf("release unsettled MusicBrainz lookup: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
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
	record := func(ctx context.Context, tx bun.Tx) error {
		if fence == nil {
			return recordMusicBrainzLookupIssue(ctx, tx, ticket, nil, issue)
		}
		delivery, err := observeProviderDelivery(ctx, tx, ticket, *fence)
		if err != nil {
			return fmt.Errorf("record MusicBrainz lookup issue: read delivery: %w", err)
		}
		if err := recordMusicBrainzLookupIssue(ctx, tx, ticket, &delivery, issue); err != nil {
			return err
		}
		if delivery.kind == "provider_release_lookup" && issue.Status == MusicBrainzLookupNotFound {
			_, mbid, _ := musicBrainzDirectLookupKey(ticket.CacheKey)
			return repository.captureAutomaticFallbackSearchReceipt(
				ctx,
				tx,
				*fence,
				ticket,
				MatchingFallbackReleaseLookupMiss(mbid),
				"",
			)
		}
		return nil
	}
	run := func() error {
		return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, record)
	}
	if ticket.catalogRefresh != nil {
		return retryProviderDBRollback(ctx, run)
	}
	return run()
}

func recordMusicBrainzLookupIssue(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, delivery *providerDeliveryObservation, issue MusicBrainzLookupIssue) error {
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
	if ticket.catalogRefresh != nil || ticket.recordingIdentity != nil {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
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
		if ticket.catalogRefresh != nil {
			return ErrCatalogMatchStale
		}
		return fmt.Errorf("record MusicBrainz lookup issue: configuration changed")
	}
	if delivery != nil && delivery.kind != "provider_"+kind+"_lookup" {
		return errors.New("record MusicBrainz lookup issue: delivery kind differs from ticket")
	}
	if delivery != nil {
		if err := delivery.checkRecordingIdentity(ticket); err != nil {
			return err
		}
	}
	if ticket.recordingIdentity != nil && (delivery == nil || issue.Status != MusicBrainzLookupNotFound) {
		return ErrRecordingIdentityBlocked
	}
	if ticket.catalogRefresh != nil {
		if delivery == nil {
			return ErrCatalogMatchStale
		}
		if err := lockCatalogRefresh(ctx, tx); err != nil {
			return err
		}
	}
	if delivery != nil {
		target, err := delivery.checkCatalogRefresh(ctx, tx, ticket)
		if err != nil {
			return err
		}
		if target.Action == "standard" && issue.Status != MusicBrainzLookupNotFound {
			return ErrCatalogMatchStale
		}
	}
	var providerID uuid.UUID
	var identity, providerCode string
	if err := tx.NewRaw(`SELECT s.provider_id,s.configuration_identity,p.code FROM provider_source s JOIN provider p ON p.id=s.provider_id WHERE s.id=? FOR SHARE OF s`, ticket.ProviderSourceID).Scan(ctx, &providerID, &identity, &providerCode); err != nil {
		return fmt.Errorf("record MusicBrainz lookup issue: read source: %w", err)
	}
	if providerID != ticket.ProviderID || identity != ticket.ConfigurationIdentity || providerCode != "musicbrainz" {
		return fmt.Errorf("record MusicBrainz lookup issue: source configuration changed")
	}
	graph := musicBrainzGraphCapture{providerID: providerID}
	var conflictReason, classifiedOrder any
	if issue.Status == MusicBrainzLookupReplacementPending {
		if err := graph.observe(ctx, tx, kind, mbid); err != nil {
			return err
		}
		var terminal, original string
		err := tx.NewRaw(`SELECT target_mbid::text,issue_target_mbid::text
			FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind=? AND old_mbid=?`,
			ticket.ProviderID, kind, mbid).Scan(ctx, &terminal, &original)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("record MusicBrainz lookup issue: read accepted alias: %w", err)
		}
		if err == nil {
			// Keep the observation as the first outcome for this reservation, but
			// keep it out of the replacement work queue. A nil reason indicates
			// an already accepted repeat rather than a conflict.
			classifiedOrder = ticket.FetchOrder
			if issue.ReplacementMBID != terminal && issue.ReplacementMBID != original {
				conflictReason = "accepted_alias_disagrees"
			}
		}
	}
	claimed, err := claimMusicBrainzLookupIssue(ctx, tx, ticket, issue)
	if err != nil {
		return err
	}
	if !claimed && ticket.catalogRefresh != nil && ticket.catalogRefresh.intent.Authority == "standard" {
		return ErrCatalogMatchStale
	}
	if r := ticket.recordingIdentity; r != nil {
		// With the exact cache row claimed, a 404 cannot replace a redirect
		// committed after admission. Roll back the claim on lost authority.
		if err := r.Intent.lookupDue(ctx, tx, ticket.ProviderSourceID, ticket.ConfigurationIdentity); err != nil {
			return err
		}
	}
	if delivery != nil && delivery.catalogMatchLookup() {
		// Roll back the reservation claim before saving a receipt or creating
		// a replacement that the periodic merge pass could apply. A 404 must
		// not overwrite an existing redirect either.
		if issue.Status == MusicBrainzLookupReplacementPending {
			return ErrCatalogMatchRefreshRequired
		}
		if err := guardCatalogMatchReplacement(ctx, tx, ticket, mbid); err != nil {
			return err
		}
	}
	if delivery != nil {
		if !claimed {
			if err := recordLookupIssueReplay(ctx, tx, ticket, issue); err != nil {
				return err
			}
		}
		// ObservedAt and classification are not part of the provider's
		// answer. A repeated redirect still owns the same outcome.
		payload, err := json.Marshal([2]string{issue.Status, issue.ReplacementMBID})
		if err != nil {
			return err
		}
		if err := delivery.save(ctx, tx, ticket, "issue", payload); err != nil {
			return err
		}
	}
	if !claimed {
		return nil
	}
	if ticket.catalogRefresh != nil {
		if err := lockCatalogResponseWrites(ctx, tx, ticket.ProviderID, nil); err != nil {
			return err
		}
	}
	evidence := musicBrainzGraphCapture{sourceID: ticket.ProviderSourceID}
	if err := evidence.observe(ctx, tx, kind, mbid); err != nil {
		return err
	}
	var oldTarget string
	if err := tx.NewRaw(`SELECT COALESCE(replacement_mbid::text,'') FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND configuration_identity=? AND entity_kind=? AND mbid=?`,
		ticket.ProviderSourceID, ticket.ConfigurationIdentity, kind, mbid).Scan(ctx, &oldTarget); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read previous MusicBrainz redirect: %w", err)
	}
	for _, target := range []string{oldTarget, issue.ReplacementMBID} {
		if target != "" {
			if err := evidence.observe(ctx, tx, kind, target); err != nil {
				return err
			}
		}
	}
	var targetChanged bool
	err = tx.NewRaw(`INSERT INTO musicbrainz_lookup_issue (provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order,merge_conflict_reason,merge_conflict_fetch_order)
   VALUES (?,?,?,?,?,NULLIF(?, '')::uuid,?,?,?,?,?)
   ON CONFLICT (provider_source_id,configuration_identity,entity_kind,mbid) DO UPDATE SET status=EXCLUDED.status,replacement_mbid=EXCLUDED.replacement_mbid,observed_at=EXCLUDED.observed_at,generation=EXCLUDED.generation,fetch_order=EXCLUDED.fetch_order,merge_conflict_reason=EXCLUDED.merge_conflict_reason,merge_conflict_fetch_order=EXCLUDED.merge_conflict_fetch_order
   WHERE musicbrainz_lookup_issue.fetch_order < EXCLUDED.fetch_order
   RETURNING (old.status,old.replacement_mbid,old.observed_at) IS DISTINCT FROM (new.status,new.replacement_mbid,new.observed_at)`,
		ticket.ProviderSourceID, ticket.ConfigurationIdentity, kind, mbid, issue.Status, issue.ReplacementMBID, issue.ObservedAt, ticket.Generation, ticket.FetchOrder, conflictReason, classifiedOrder).Scan(ctx, &targetChanged)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("record MusicBrainz lookup issue: conflicting or stale observation")
	}
	if err != nil {
		return fmt.Errorf("record MusicBrainz lookup issue: save observation: %w", err)
	}
	evidence.markChanged(kind, mbid)
	if targetChanged {
		for _, target := range []string{oldTarget, issue.ReplacementMBID} {
			if target != "" {
				evidence.markChanged(kind, target)
			}
		}
	}
	if err := evidence.advanceChanges(ctx, tx); err != nil {
		return err
	}
	if err := graph.advance(ctx, tx); err != nil {
		return err
	}
	return notifyMusicBrainzLookupIssueChange(ctx, tx, ticket.ProviderID, kind, mbid)
}

func recordLookupIssueReplay(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, issue MusicBrainzLookupIssue) error {
	result, err := tx.ExecContext(ctx, `UPDATE provider_response_cache
		SET delivery_replay_count=delivery_replay_count+1
		WHERE provider_source_id=? AND provider_id=? AND cache_key=? AND generation=? AND fetch_order=?
		AND lookup_issue_generation=generation AND lookup_issue_status=?
		AND lookup_issue_replacement IS NOT DISTINCT FROM NULLIF(?,'')::uuid`,
		ticket.ProviderSourceID, ticket.ProviderID, ticket.CacheKey, ticket.Generation, ticket.FetchOrder,
		issue.Status, issue.ReplacementMBID)
	if err != nil {
		return fmt.Errorf("record lookup issue replay: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count lookup issue replays: %w", err)
	}
	if n != 1 {
		return errProviderReservationSettled
	}
	return nil
}

// Keep the first outcome on the reservation, not just on the issue: an
// accepted merge removes the issue and must not let a replay recreate it.
func claimMusicBrainzLookupIssue(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, issue MusicBrainzLookupIssue) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE provider_response_cache
		SET lookup_issue_generation=generation,lookup_issue_status=?,lookup_issue_replacement=NULLIF(?,'')::uuid
		WHERE provider_source_id=? AND provider_id=? AND cache_key=? AND generation=? AND fetch_order=?
		AND (accepted_generation IS NULL OR accepted_generation<generation)
		AND (lookup_issue_generation IS NULL OR lookup_issue_generation<generation)`,
		issue.Status, issue.ReplacementMBID, ticket.ProviderSourceID, ticket.ProviderID, ticket.CacheKey, ticket.Generation, ticket.FetchOrder)
	if err != nil {
		return false, fmt.Errorf("claim lookup issue outcome: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count claimed lookup outcomes: %w", err)
	}
	if n == 1 {
		return true, nil
	}
	var replay bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_response_cache
		WHERE provider_source_id=? AND provider_id=? AND cache_key=? AND generation=? AND fetch_order=?
		AND lookup_issue_generation=generation AND lookup_issue_status=?
		AND lookup_issue_replacement IS NOT DISTINCT FROM NULLIF(?,'')::uuid)`,
		ticket.ProviderSourceID, ticket.ProviderID, ticket.CacheKey, ticket.Generation, ticket.FetchOrder,
		issue.Status, issue.ReplacementMBID).Scan(ctx, &replay); err != nil {
		return false, fmt.Errorf("check lookup issue replay: %w", err)
	}
	if !replay {
		return false, errors.New("record MusicBrainz lookup issue: stale reservation or conflicting outcome")
	}
	return false, nil
}

func notifyMusicBrainzLookupIssueChange(ctx context.Context, tx bun.Tx, providerID uuid.UUID, kind, mbid string) error {
	var query string
	switch kind {
	case "release":
		query = `SELECT pg_notify(?, jsonb_build_object('scope','library-release','id',b.local_release_id)::text)
			FROM provider_release r JOIN provider_local_release b
			ON (b.provider_id,b.provider_release_id)=(r.provider_id,r.id)
			WHERE r.provider_id=? AND r.provider_key=?`
	case "artist":
		query = `SELECT pg_notify(?, jsonb_build_object('scope','library-artist','id',b.local_artist_id)::text)
			FROM provider_artist a JOIN provider_local_artist b
			ON (b.provider_id,b.provider_artist_id)=(a.provider_id,a.id)
			WHERE a.provider_id=? AND a.provider_key=?`
	case "recording":
		query = `SELECT pg_notify(?, jsonb_build_object('scope','library-release','id',affected.release_id)::text) FROM (
			SELECT DISTINCT p.release_id
			FROM provider_recording r JOIN provider_local_recording b
			ON (b.provider_id,b.provider_recording_id)=(r.provider_id,r.id)
			JOIN release_track p ON p.recording_id=b.local_recording_id
			WHERE r.provider_id=? AND r.provider_key=?
		) affected`
	default:
		return nil
	}
	_, err := tx.ExecContext(ctx, query, DataChangeChannel, providerID, mbid)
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
	err := repository.db.NewRaw(`SELECT status, COALESCE(replacement_mbid::text, ''), observed_at,
		CASE WHEN merge_conflict_fetch_order=fetch_order THEN COALESCE(merge_conflict_reason,'') ELSE '' END
		FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND configuration_identity=? AND entity_kind=? AND mbid=?`,
		sourceID, configurationIdentity, kind, mbid).Scan(ctx, &issue.Status, &issue.ReplacementMBID, &issue.ObservedAt, &issue.ConflictReason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get MusicBrainz lookup issue: %w", err)
	}
	return &issue, nil
}
