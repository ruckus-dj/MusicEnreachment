package persistence

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// Initial searches also start the clock for a catalog that was disabled or
// unavailable. Only a completed search can move last_success_at.
func startCatalogClocksTx(ctx context.Context, tx bun.IDB, groupID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_schedule(group_id,code)
		SELECT g.id,c.code FROM incoming_group g CROSS JOIN (VALUES ('local'),('musicbrainz')) c(code)
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE g.id=? AND `+automaticMatchingRequestSQL+` ORDER BY c.code ON CONFLICT (group_id,code) DO NOTHING`, groupID)
	return err
}

func catalogSearchSucceededTx(ctx context.Context, tx bun.Tx, groupID uuid.UUID, code string, sourceID *uuid.UUID, identity *string, runID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_schedule AS s
		(group_id,code,last_success_at,source_id,configuration_identity)
		SELECT g.id,?,now(),?,? FROM incoming_group g
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE g.id=? AND `+automaticMatchingRequestSQL+`
		ON CONFLICT (group_id,code) DO UPDATE SET last_success_at=EXCLUDED.last_success_at,
			source_id=EXCLUDED.source_id, configuration_identity=EXCLUDED.configuration_identity,
			delivery_id=NULL, retry_after=NULL,
			run_id=CASE WHEN s.run_id=? THEN s.run_id END,
			generation=CASE WHEN s.run_id=? THEN s.generation END`, code, sourceID, identity, groupID, runID, runID)
	return err
}

// A name or an edition that merely participated in scoring is not an
// association. A linked member can supply a catalog binding even when other
// members are still active. Published albums have a separate target.
const searchableIncomingSQL = `
	FROM catalog_search_schedule s
	JOIN incoming_group g ON g.id=s.group_id
	JOIN incoming_matching_generation m ON m.group_id=g.id
	LEFT JOIN catalog_policy policy ON policy.code=s.code
	LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
	WHERE COALESCE(policy.enabled,true) AND ` + automaticMatchingRequestSQL + `
	AND m.requested_generation=m.reconciled_generation AND m.requested_generation>0
	AND m.catalog_apply_receipt->>'generation' IS DISTINCT FROM m.requested_generation::text
	AND NOT EXISTS (SELECT FROM matching_run r JOIN operation parent ON parent.id=r.operation_id
		WHERE r.id=m.current_run_id AND parent.state IN ('queued','running')
		AND r.quiesced_at IS NULL AND r.state IN ('queued','running','waiting_provider','waiting_policy')
		AND NOT (s.code='local' AND s.delivery_id IS NOT NULL AND EXISTS (
			SELECT FROM catalog_search_schedule mb WHERE mb.group_id=m.group_id AND mb.code='musicbrainz'
			AND mb.generation=m.requested_generation AND mb.run_id=r.id)))
	AND NOT EXISTS (SELECT FROM matching_apply_request ar JOIN operation op ON op.id=ar.apply_operation_id
		WHERE ar.group_id=g.id AND op.state IN ('queued','running'))
	AND NOT EXISTS (SELECT FROM incoming_group_member u WHERE u.group_id=g.id
		AND (NOT u.ready OR u.variant_id=ANY(m.review_member_ids))
		AND NOT EXISTS (SELECT FROM incoming_group_member_media w JOIN track_source t ON t.media_variant_id=w.media_variant_id
			WHERE w.group_id=g.id AND w.variant_id=u.variant_id))
	AND EXISTS (SELECT FROM incoming_group_member member WHERE member.group_id=g.id AND member.ready
		AND NOT member.variant_id=ANY(m.review_member_ids)
		AND NOT EXISTS (SELECT FROM incoming_group_member_media w JOIN track_source t ON t.media_variant_id=w.media_variant_id
			WHERE w.group_id=g.id AND w.variant_id=member.variant_id))
	AND NOT EXISTS (
		SELECT FROM incoming_group_member_media w JOIN track_source t ON t.media_variant_id=w.media_variant_id
		LEFT JOIN release_track rt ON rt.track_id=t.track_id
		JOIN provider p ON p.code=s.code
		WHERE w.group_id=g.id AND (t.decision_method='manual'
			OR EXISTS (SELECT FROM provider_local_track b WHERE b.provider_id=p.id AND b.local_track_id=t.track_id)
			OR EXISTS (SELECT FROM provider_local_release b WHERE b.provider_id=p.id AND b.local_release_id=rt.release_id)
			OR EXISTS (SELECT FROM release_artist credit JOIN provider_local_artist b ON b.local_artist_id=credit.artist_id
				WHERE credit.release_id=rt.release_id AND b.provider_id=p.id)))
	AND COALESCE(s.last_success_at,s.first_seen_at) <= ?::timestamptz - COALESCE(policy.search_interval_hours,720)*interval '1 hour'`

// A single reservation per catalog per minute bounds catch-up after an
// interval reduction. The outbox owns delivery. An expired reservation can
// be replaced without confusing a late delivery with its successor.
func (repository *ProviderCacheRepository) ScheduleIncomingCatalogSearch(ctx context.Context, code string, source *AutomaticFallbackProviderSource, now time.Time) error {
	var sourceID *uuid.UUID
	var identity *string
	if code == "musicbrainz" {
		if source == nil || source.ID == uuid.Nil || source.ConfigurationIdentity == "" {
			return ErrIncomingMatchConflict
		}
		sourceID, identity = &source.ID, &source.ConfigurationIdentity
	} else if code != "local" {
		return ErrIncomingMatchConflict
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
			return err
		}
		if code == "musicbrainz" {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
				return err
			}
			if err := validateAutomaticFallbackProviderSourceFence(ctx, tx, *source); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('catalog-search-schedule'))`); err != nil {
			return err
		}
		var groupID uuid.UUID
		err := tx.NewRaw(`SELECT s.group_id`+searchableIncomingSQL+`
			AND s.code=? AND (s.retry_after IS NULL OR s.retry_after<=?)
			AND NOT EXISTS (SELECT FROM catalog_search_schedule busy
				JOIN incoming_matching_generation owner ON owner.group_id=busy.group_id
					AND owner.requested_generation=busy.generation AND owner.reconciled_generation=busy.generation
					AND owner.catalog_apply_receipt->>'generation' IS DISTINCT FROM busy.generation::text
				WHERE (busy.code=s.code OR (busy.group_id=s.group_id AND busy.run_id IS NOT NULL))
				AND ((busy.delivery_id IS NOT NULL AND busy.retry_after>?) OR EXISTS (
					SELECT FROM matching_run active JOIN operation parent ON parent.id=active.operation_id
					WHERE active.id=busy.run_id AND active.quiesced_at IS NULL AND parent.state IN ('queued','running')
					AND active.state IN ('queued','running','waiting_provider','waiting_policy'))))
			AND NOT EXISTS (SELECT FROM incoming_grouping_state WHERE singleton AND needs_refresh)
			ORDER BY COALESCE(s.retry_after,s.last_success_at,s.first_seen_at),s.group_id
			LIMIT 1 FOR UPDATE OF m,s SKIP LOCKED`, now, code, now, now).Scan(ctx, &groupID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule s
			SET delivery_id=?,retry_after=?,generation=m.requested_generation,source_id=?,configuration_identity=?,run_id=NULL
			FROM incoming_matching_generation m WHERE m.group_id=s.group_id AND s.group_id=? AND s.code=?`,
			uuid.New(), now.Add(15*time.Minute), sourceID, identity, groupID, code); err != nil {
			return err
		}
		return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
	})
}

// Validate the exact token after locking the generation. The same schedule
// row is locked until the result or the provider admission commits.
func lockCatalogSearchTx(ctx context.Context, tx bun.Tx, groupID uuid.UUID, generation int64, code string, token uuid.UUID) error {
	if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
		return err
	}
	var id uuid.UUID
	err := tx.NewRaw(`SELECT s.delivery_id`+searchableIncomingSQL+`
		AND s.group_id=? AND s.generation=? AND s.generation=m.requested_generation
		AND s.code=? AND s.delivery_id=? AND s.run_id IS NULL AND s.retry_after>now() FOR UPDATE OF s`,
		bun.Safe("now()"), groupID, generation, code, token).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIncomingMatchConflict
	}
	return err
}

func claimScheduledMusicBrainzTx(ctx context.Context, tx bun.Tx, groupID uuid.UUID, generation int64, token, runID, sourceID uuid.UUID, identity string) error {
	if err := lockCatalogSearchTx(ctx, tx, groupID, generation, "musicbrainz", token); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule SET delivery_id=NULL,run_id=?
		WHERE group_id=? AND code='musicbrainz' AND source_id=? AND configuration_identity=? AND delivery_id=?`,
		runID, groupID, sourceID, identity, token)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrIncomingMatchConflict
	}
	return nil
}

// Only a delivery still owned by this exact scheduled generation may
// inherit the background priority or suppress a primary refresh.
func scheduledMusicBrainzRun(ctx context.Context, tx bun.Tx, runID uuid.UUID) (bool, error) {
	var scheduled bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT FROM catalog_search_schedule s
		JOIN incoming_matching_generation m ON m.group_id=s.group_id AND m.current_run_id=s.run_id
			AND m.requested_generation=s.generation AND m.reconciled_generation=s.generation
		WHERE s.code='musicbrainz' AND s.run_id=?)`, runID).Scan(ctx, &scheduled)
	return scheduled, err
}

func scheduledMusicBrainzOpts(ctx context.Context, tx bun.Tx, runID uuid.UUID, opts *river.InsertOpts) (*river.InsertOpts, error) {
	scheduled, err := scheduledMusicBrainzRun(ctx, tx, runID)
	if err != nil || !scheduled {
		return opts, err
	}
	var background river.InsertOpts
	if opts != nil {
		background = *opts
	}
	background.Priority = 4
	return &background, nil
}

// A scheduled run must never reopen the primary fan-out just because Local
// evidence is missing or stale. Its own clock will supply the next Local
// decision, which rechecks the saved MusicBrainz result before applying.
func refreshCatalogChoiceTx(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID) error {
	if scheduled, err := scheduledMusicBrainzRun(ctx, tx, runID); err != nil || scheduled {
		return err
	}
	return requestMatchingRunRefresh(ctx, tx, runID, groupID)
}

// An unavailable scheduled source keeps its own retry clock. A delivery
// attached to an already admitted run resumes a saved Local decision only.
func deferScheduledOutageTx(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID) error {
	var resume bool
	err := tx.NewRaw(`UPDATE catalog_search_schedule s SET retry_after=now()+interval '1 hour',
		delivery_id=CASE WHEN m.local_catalog_result->>'generation'=s.generation::text
			AND m.local_catalog_result#>>'{evidence,evaluation_decision,outcome}'='unique'
			AND m.pending_local_editions='{}'::jsonb
			AND NOT EXISTS (SELECT FROM catalog_policy WHERE code='local' AND NOT enabled)
			THEN s.run_id END
		FROM incoming_matching_generation m
		WHERE s.group_id=? AND s.code='musicbrainz' AND s.run_id=? AND m.group_id=s.group_id
		RETURNING s.delivery_id IS NOT NULL`, groupID, runID).Scan(ctx, &resume)
	if err != nil || !resume {
		return err
	}
	return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
}

// ResumeScheduledLocal neither runs a search nor acknowledges a generation.
// applySelectedLocal revalidates the target, active members, Local evidence
// and publication authority before materializing anything.
func (repository *IncomingMatchCandidateRepository) ResumeScheduledLocal(ctx context.Context, groupID uuid.UUID, generation int64, runID uuid.UUID) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		locked, err := repository.lockCatalogSelection(ctx, tx, groupID, generation)
		if err != nil || locked.ReconciledGeneration != generation || locked.CurrentRunID == nil || *locked.CurrentRunID != runID {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule SET delivery_id=NULL
			WHERE group_id=? AND code='musicbrainz' AND generation=? AND run_id=? AND delivery_id=run_id`, groupID, generation, runID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return err
		}
		if locked.HasLocalChanges {
			// A newer edit owns the comparison. Consume only this wake and
			// keep the exact pending IDs for the ordinary edit handler.
			return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
		}
		receipt, err := readCatalogApplyReceipt(ctx, tx, groupID, generation)
		if err != nil || receipt.Generation != 0 {
			return err
		}
		outage, err := currentMatchingMusicBrainzOutage(ctx, tx, groupID)
		if err != nil || outage != runID {
			return err
		}
		choice, err := readCatalogSelection(ctx, tx, groupID)
		if err != nil || choice.code != "local" {
			return err
		}
		err = repository.applySelectedLocal(ctx, tx, groupID, locked, choice.local)
		if errors.Is(err, ErrMatchingAlbumReview) || errors.Is(err, ErrMatchingManualProtection) || errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
			return nil
		}
		return err
	})
}
