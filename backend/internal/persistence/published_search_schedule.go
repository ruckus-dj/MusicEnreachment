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

type PublishedSearchArgs struct {
	EditionEvent          uuid.UUID `json:"edition_event,omitzero"`
	LocalChanges          bool      `json:"local_changes,omitempty"`
	ReleaseID             uuid.UUID `json:"release_id"`
	DeliveryID            uuid.UUID `json:"delivery_id"`
	Code                  string    `json:"code"`
	SourceID              uuid.UUID `json:"source_id"`
	ConfigurationIdentity string    `json:"configuration_identity"`
}

func (PublishedSearchArgs) Kind() string { return "published_search_v1" }

func (args PublishedSearchArgs) InsertOpts() river.InsertOpts {
	queue := MatchingLocalQueue
	if args.Code == "musicbrainz" {
		queue = MusicBrainzFetchQueue
	}
	return river.InsertOpts{Queue: queue, Priority: 4}
}

func (args PublishedSearchArgs) sourceFields() (*uuid.UUID, *string) {
	if args.Code == "local" {
		return nil, nil
	}
	return &args.SourceID, &args.ConfigurationIdentity
}

func lockPublishedCatalog(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, source *AutomaticFallbackProviderSource) error {
	if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
		return err
	}
	if args.Code == "local" && args.SourceID == uuid.Nil && args.ConfigurationIdentity == "" {
		return nil
	}
	if args.Code != "musicbrainz" || args.SourceID == uuid.Nil || args.ConfigurationIdentity == "" {
		return ErrIncomingMatchConflict
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
		return err
	}
	var providerID uuid.UUID
	var endpoint string
	err := tx.NewRaw(`SELECT s.provider_id,s.endpoint FROM provider_source s
		JOIN provider p ON p.id=s.provider_id AND p.code='musicbrainz'
		JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
		WHERE s.id=? AND s.configuration_identity=? FOR SHARE OF s`, args.SourceID, args.ConfigurationIdentity).Scan(ctx, &providerID, &endpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIncomingMatchConflict
	}
	if err != nil {
		return err
	}
	if source != nil && (source.ProviderID != providerID || source.Endpoint != endpoint) {
		return ErrIncomingMatchConflict
	}
	return nil
}

// A pin protects the publication choice, not catalog discovery.
const publishedSearchFrom = `
	FROM metadata_edition d
	JOIN provider p ON p.code=?
	LEFT JOIN catalog_policy policy ON policy.code=p.code
	JOIN LATERAL (
		SELECT min(t.validated_at) AS first_at FROM release_track r
		JOIN track_publication t ON t.position_id=r.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
		WHERE r.release_id=d.release_id
	) pub ON pub.first_at IS NOT NULL
	`

const publishedSearchScope = `WHERE d.position_id IS NULL AND COALESCE(policy.enabled,true)`

const noPublishedBinding = `NOT EXISTS (SELECT FROM provider_local_release b
		WHERE b.local_release_id=d.release_id AND b.provider_id=p.id)`

const noManualPublishedBinding = `NOT EXISTS (SELECT FROM provider_local_release link
		WHERE link.local_release_id=d.release_id AND link.provider_id=p.id AND link.method='manual')`

const publishedArtistLinked = `EXISTS (SELECT FROM release_artist a JOIN provider_local_artist b ON b.local_artist_id=a.artist_id
		WHERE a.release_id=d.release_id AND b.provider_id=p.id)`

const publishedSearchEligible = publishedSearchScope + ` AND ` + noPublishedBinding + ` AND NOT ` + publishedArtistLinked

const publishedSearchDue = publishedSearchEligible + `
	AND GREATEST(COALESCE(s.last_success_at,s.first_seen_at),(s.edition_score_outcomes->>'wait:search')::timestamptz)
		<= ?::timestamptz - COALESCE(policy.search_interval_hours,720)*interval '1 hour'`

// Match Replay's two settled states, including saved refusals. The live
// owner can be a successor that hasn't started or a snoozed job whose
// attempt was refunded. Neither the attempt count nor the writer's job ID
// identifies the logical obligation. Only a running execution can still
// settle its own reserved request. That exception never authorizes replay.
const publishedLiveOwner = `s.code='musicbrainz' AND NOT s.edition_reserved
	AND j.id=s.mb_river_job_id AND j.kind='published_search_v1' AND j.queue='` + MusicBrainzFetchQueue + `'
	AND j.state IN ('available','scheduled','running','retryable')
	AND j.args->>'delivery_id'=s.delivery_id::text AND j.args->>'release_id'=s.release_id::text
	AND j.args->>'code'=s.code AND j.args->>'source_id'=s.source_id::text
	AND j.args->>'configuration_identity'=s.configuration_identity
	AND NOT jsonb_exists_any(j.metadata,ARRAY['cancel_attempted_at','mb_successor','mb_terminal'])`

// A transport retry carries its debit across physical jobs in the same
// scope, even without a single accepted page. A pre-wire deferral alone
// carries no debit. Neither this predicate nor recovery grants a send.
const publishedCheckpoint = `EXISTS (SELECT FROM provider_musicbrainz_delivery page
		WHERE page.obligation=j.metadata->>'mb_scope' AND (page.state IN ('complete','failed')
			OR (page.state='pending' AND page.attempts BETWEEN 1 AND 2)))`

const publishedInFlight = `j.state='running' AND page.obligation=j.metadata->>'mb_scope'
	AND page.state='reserved' AND page.job_id=j.id AND page.river_attempt=j.attempt
	AND page.attempted_at=j.attempted_at`

const publishedPageOwner = publishedLiveOwner + " AND (" + publishedCheckpoint +
	" OR EXISTS (SELECT FROM provider_musicbrainz_delivery page WHERE " + publishedInFlight + "))"

func (repository *ProviderCacheRepository) SchedulePublishedSearch(ctx context.Context, client RiverInserter, code string, source *AutomaticFallbackProviderSource, now time.Time) error {
	args := PublishedSearchArgs{Code: code, DeliveryID: uuid.New()}
	if code == "musicbrainz" && source != nil {
		args.SourceID, args.ConfigurationIdentity = source.ID, source.ConfigurationIdentity
	}
	if client == nil {
		return errors.New("published search requires a River client")
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockPublishedCatalog(ctx, tx, args, source); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('catalog-search-schedule'))`); err != nil {
			return err
		}
		// Freeze the first observation even when nothing is due yet. A later
		// rewrite may update validated_at but cannot restart this clock.
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_schedule(release_id,code,first_seen_at)
			SELECT d.release_id,p.code,pub.first_at`+publishedSearchFrom+publishedSearchScope+`
			AND ((`+noPublishedBinding+` AND NOT `+publishedArtistLinked+`)
				OR (p.code='local' AND `+publishedSecondaryOrMissing+` AND `+noManualPublishedBinding+` AND `+publishedArtistLinked+`))
			AND NOT EXISTS (SELECT FROM catalog_search_schedule s WHERE s.release_id=d.release_id AND s.code=p.code)
			ORDER BY pub.first_at,d.release_id LIMIT 32 ON CONFLICT (release_id,code) DO NOTHING`, code); err != nil {
			return err
		}
		// Expired reservations move behind albums that were already due.
		sourceID, identity := args.sourceFields()
		err := tx.NewRaw(`SELECT s.release_id,changes.due AND pairs.event IS NULL,COALESCE(pairs.event,?::uuid)
			FROM catalog_search_schedule s JOIN provider p ON p.code=s.code LEFT JOIN catalog_policy policy ON policy.code=p.code
			LEFT JOIN LATERAL (SELECT s.edition_event AS event`+publishedEditionPairsFrom+`
				AND COALESCE((s.edition_score_outcomes->>'wait:pairs')::timestamptz <= ?::timestamptz - interval '15 minutes',true)
				AND (p.code='local' OR (s.edition_source_id=? AND s.edition_configuration=? AND EXISTS (
					SELECT FROM provider_source_entity e WHERE e.provider_source_id=s.edition_source_id
					AND e.entity_kind='release' AND e.provider_key=b.binding_provider_key
					AND e.content_revision=s.edition_revision AND `+directReleaseTracksSQL+`
					AND NOT `+missingPublishedRecordingsSQL+`)))) pairs ON true
			CROSS JOIN LATERAL (SELECT p.code='local' AND COALESCE(policy.enabled,true) AND
				COALESCE((s.edition_score_outcomes->>'wait:changes')::timestamptz <= ?::timestamptz - interval '15 minutes',true) AND
				(s.pending_local_editions<>'{}'::jsonb OR EXISTS (
					SELECT 1`+publishedLocalArtistsFrom+` AND `+noManualPublishedBinding+`
					AND d.release_id=s.release_id AND NOT (b.provider_artist_id::text=ANY(s.reviewed_artist_keys))
				)) AS due) changes
			WHERE s.release_id IS NOT NULL AND s.code=? AND (
				pairs.event IS NOT NULL OR changes.due OR (s.pending_local_editions='{}'::jsonb AND EXISTS (SELECT 1`+publishedSearchFrom+publishedSearchDue+`
					AND d.release_id=s.release_id)))
			AND (s.retry_after IS NULL OR s.retry_after<=?)
			AND NOT EXISTS (SELECT FROM river_job j WHERE pairs.event IS NULL
				AND s.source_id=? AND s.configuration_identity=?
				AND `+publishedPageOwner+`)
			AND NOT EXISTS (SELECT FROM catalog_search_schedule busy
				WHERE busy.release_id IS NOT NULL AND busy.code=p.code
				AND busy.delivery_id IS NOT NULL AND busy.retry_after>?)
			ORDER BY GREATEST(COALESCE(s.retry_after,s.last_success_at,s.first_seen_at),
				(s.edition_score_outcomes->>CASE WHEN pairs.event IS NOT NULL THEN 'wait:pairs'
					WHEN changes.due THEN 'wait:changes' ELSE 'wait:search' END)::timestamptz),s.release_id
			LIMIT 1 FOR UPDATE OF s SKIP LOCKED`, uuid.Nil, now, sourceID, identity, now, code, code, now, now, sourceID, identity, now).
			Scan(ctx, &args.ReleaseID, &args.LocalChanges, &args.EditionEvent)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// An edition event has its own source. Preserve the scope of artist reviews.
		pairs := args.EditionEvent != uuid.Nil
		if code == "musicbrainz" && !pairs {
			// finish locks the schedule before settling a request, but need
			// not update that row. The selection snapshot may still have
			// seen reserved. Read again after FOR UPDATE, before inserting.
			var retained bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM catalog_search_schedule s
				JOIN river_job j ON j.id=s.mb_river_job_id
				WHERE s.release_id=? AND s.source_id=? AND s.configuration_identity=?
				AND `+publishedPageOwner+`)`, args.ReleaseID, sourceID, identity).Scan(ctx, &retained); err != nil {
				return err
			}
			if retained {
				return nil
			}
		}
		opts := args.InsertOpts()
		insert, err := client.InsertTx(ctx, tx.Tx, args, &opts)
		if err != nil {
			return err
		}
		var owner *int64
		if code == "musicbrainz" && !pairs {
			if insert == nil || insert.UniqueSkippedAsDuplicate || insert.Job == nil || insert.Job.ID <= 0 {
				return ErrMusicBrainzDeliveryJournal
			}
			owner = &insert.Job.ID
		}
		return writeCurrentMatchingRow(ctx, tx, "reserve published catalog search",
			`UPDATE catalog_search_schedule SET delivery_id=?,mb_river_job_id=?,retry_after=?,edition_reserved=?,
			source_id=CASE WHEN ? THEN source_id ELSE ? END,
			configuration_identity=CASE WHEN ? THEN configuration_identity ELSE ? END,
			reviewed_artist_keys=CASE WHEN ? THEN reviewed_artist_keys ELSE ARRAY[]::text[] END
			WHERE release_id=? AND code=?`, args.DeliveryID, owner, now.Add(15*time.Minute), pairs,
			pairs, sourceID, pairs, identity,
			pairs || args.LocalChanges, args.ReleaseID, code)
	})
}

// The caller holds the output admission gate both when reading the album
// and when committing the result. The final UPDATE takes the schedule lock
// after CURRENT and compares the delivery again, like publication settlement.
func lockPublishedSearch(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, now time.Time) (uuid.UUID, error) {
	provider, until, err := publishedSearchLease(ctx, tx, args, now)
	// Only defer expiry to the final locked checkpoint check for a bounded
	// MusicBrainz execution. Local and unstamped reads still require time.
	d, _ := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery)
	if err == nil && !until.After(now) {
		if args.Code != "musicbrainz" || d == nil {
			return uuid.Nil, ErrIncomingMatchConflict
		}
		if err := checkPublishedWorkerDeadline(ctx); err != nil {
			return uuid.Nil, err
		}
	}
	return provider, err
}

func publishedSearchLease(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, now time.Time) (uuid.UUID, time.Time, error) {
	if err := lockPublishedCatalog(ctx, tx, args, nil); err != nil {
		return uuid.Nil, time.Time{}, err
	}
	var providerID uuid.UUID
	var until time.Time
	sourceID, identity := args.sourceFields()
	var owner *int64
	if job, _ := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery); job != nil && args.Code == "musicbrainz" {
		owner = &job.job.ID
	}
	err := tx.NewRaw(`SELECT p.id,s.retry_after`+publishedSearchFrom+`
		JOIN catalog_search_schedule s ON s.release_id=d.release_id AND s.code=p.code
		`+publishedSearchDue+`
		AND s.pending_local_editions='{}'::jsonb
		AND d.release_id=? AND s.delivery_id=?
		AND s.source_id IS NOT DISTINCT FROM ?
		AND s.configuration_identity IS NOT DISTINCT FROM ?
		AND (?::bigint IS NULL OR s.mb_river_job_id=?)`, args.Code, now, args.ReleaseID, args.DeliveryID, sourceID, identity, owner, owner).Scan(ctx, &providerID, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, time.Time{}, ErrIncomingMatchConflict
	}
	return providerID, until, err
}
