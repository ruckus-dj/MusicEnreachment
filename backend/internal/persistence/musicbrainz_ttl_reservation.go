package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

type MusicBrainzReservationMode int

var errInvalidMusicBrainzTTL = errors.New("invalid configured MusicBrainz TTL")

func musicBrainzCardTTLHours(ctx context.Context, tx bun.Tx) (int, error) {
	var value string
	err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`, appsettings.MusicBrainzMetadataTTLHoursKey).Scan(ctx, &value)
	if errors.Is(err, sql.ErrNoRows) {
		return appsettings.DefaultMusicBrainzMetadataTTLHours, nil
	}
	if err != nil {
		return 0, err
	}
	hours, err := strconv.Atoi(value)
	if err != nil || hours < appsettings.MinMusicBrainzMetadataTTLHours || hours > appsettings.MaxMusicBrainzMetadataTTLHours {
		return 0, errInvalidMusicBrainzTTL
	}
	return hours, nil
}

const (
	MusicBrainzReserveTTL MusicBrainzReservationMode = iota
	MusicBrainzReserveInitialRelease
	MusicBrainzReserveRematchCandidate
	MusicBrainzReserveCatalogMatch
	// Only ReserveCatalogMatchRefresh supplies the required delivery proof.
	musicBrainzReserveExplicitEdition
	musicBrainzReserveIdentity
)

// ReserveMusicBrainzCardIfNeeded checks current evidence and reserves a
// generation only if the graph and evidence used in the decision still hold.
// The transaction commits before the caller sends any network request.
func (repository *ProviderCacheRepository) ReserveMusicBrainzCardIfNeeded(ctx context.Context, sourceID uuid.UUID, identity, kind, mbid string, mode MusicBrainzReservationMode) (ProviderRefreshTicket, bool, error) {
	if sourceID == uuid.Nil || identity == "" || !validCanonicalKey(MatchingCanonicalKey{Kind: kind, MBID: mbid}) ||
		mode < MusicBrainzReserveTTL || mode > MusicBrainzReserveCatalogMatch ||
		(mode == MusicBrainzReserveRematchCandidate && kind != "release" && kind != "artist") ||
		((mode == MusicBrainzReserveInitialRelease || mode == MusicBrainzReserveCatalogMatch) && kind != "release") {
		return ProviderRefreshTicket{}, false, errors.New("invalid MusicBrainz conditional reservation")
	}
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		ticket, fresh, err := repository.tryReserveMusicBrainzCard(ctx, sourceID, identity, kind, mbid, mode, nil, nil)
		if err == nil {
			return ticket, fresh, nil
		}
		if attempt == maxAttempts || ctx.Err() != nil ||
			(!errors.Is(err, errMusicBrainzMergeStale) && !isMatchingWriteContention(err)) {
			return ProviderRefreshTicket{}, false, err
		}
	}
}

func (repository *ProviderCacheRepository) tryReserveMusicBrainzCard(ctx context.Context, sourceID uuid.UUID, identity, kind, mbid string, mode MusicBrainzReservationMode, refresh *catalogRefreshReservation, recording *recordingIdentityReservation) (ProviderRefreshTicket, bool, error) {
	var ticket ProviderRefreshTicket
	var fresh bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if refresh != nil || recording != nil {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: lock configuration: %w", err)
		}
		var current string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &current); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: read configuration: %w", err)
		}
		if current != identity {
			if refresh != nil {
				return ErrCatalogMatchStale
			}
			return errors.New("reserve MusicBrainz card: configuration changed")
		}
		var source ProviderSource
		var code string
		if err := tx.NewRaw(`SELECT s.id,s.provider_id,s.configuration_identity,p.code FROM provider_source s JOIN provider p ON p.id=s.provider_id WHERE s.id=? FOR SHARE OF s`, sourceID).
			Scan(ctx, &source.ID, &source.ProviderID, &source.ConfigurationIdentity, &code); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: lock source: %w", err)
		}
		if source.ConfigurationIdentity != identity || code != "musicbrainz" {
			if refresh != nil {
				return ErrCatalogMatchStale
			}
			return errors.New("reserve MusicBrainz card: source changed")
		}
		var target catalogRefreshTarget
		if refresh != nil {
			if err := lockCatalogRefresh(ctx, tx); err != nil {
				return err
			}
			ticket = ProviderRefreshTicket{ProviderSourceID: sourceID, ProviderID: source.ProviderID, CacheKey: "release-lookup:" + mbid, ConfigurationIdentity: identity, catalogRefresh: refresh}
			delivery, err := observeProviderDelivery(ctx, tx, ticket, refresh.fence)
			if err != nil {
				return err
			}
			target, err = delivery.checkCatalogRefresh(ctx, tx, ticket)
			if err != nil {
				return err
			}
		}
		graph := musicBrainzGraphCapture{providerID: source.ProviderID}
		evidence := musicBrainzGraphCapture{sourceID: source.ID}
		if err := graph.observe(ctx, tx, kind, mbid); err != nil {
			return err
		}
		if err := evidence.observe(ctx, tx, kind, mbid); err != nil {
			return err
		}
		if mode == musicBrainzReserveIdentity {
			if recording == nil || kind != "recording" || recording.Intent.TargetID.String() != mbid {
				return ErrRecordingIdentityInvalid
			}
			ticket = ProviderRefreshTicket{ProviderSourceID: sourceID, ProviderID: source.ProviderID,
				ConfigurationIdentity: identity, CacheKey: recording.Intent.lookupKey(), recordingIdentity: recording}
			delivery, err := observeProviderDelivery(ctx, tx, ticket, recording.Fence)
			if err != nil {
				return err
			}
			if err := delivery.checkRecordingIdentity(ticket); err != nil {
				return err
			}
			if err := recording.Intent.authorizeLookup(ctx, tx, sourceID, identity); err != nil {
				return err
			}
		}
		var releaseBindings []catalogEdgeObservation
		if mode == MusicBrainzReserveTTL && kind == "release" {
			var err error
			releaseBindings, err = observeMusicBrainzTTLReleaseEndpoints(ctx, tx, &graph, sourceID, identity, mbid)
			if err != nil {
				return err
			}
		}
		hours := appsettings.DefaultMusicBrainzMetadataTTLHours
		if mode != MusicBrainzReserveInitialRelease {
			var err error
			hours, err = musicBrainzCardTTLHours(ctx, tx)
			if err != nil {
				return fmt.Errorf("reserve MusicBrainz card: read TTL: %w", err)
			}
		}
		var card struct {
			Name      string        `bun:"name"`
			Authority int           `bun:"authority"`
			Fields    []byte        `bun:"fields"`
			Evidence  []byte        `bun:"field_evidence"`
			Complete  bool          `bun:"complete"`
			Revision  sql.NullInt64 `bun:"content_revision"`
			Checked   sql.NullTime  `bun:"last_successful_check_at"`
		}
		err := tx.NewRaw(`SELECT name,authority,fields,field_evidence,complete,content_revision,last_successful_check_at FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, sourceID, kind, mbid).Scan(ctx, &card)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reserve MusicBrainz card: read evidence: %w", err)
		}
		versioned := exists && card.Revision.Valid && card.Revision.Int64 > 0
		var now time.Time
		if err := tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &now); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: read time: %w", err)
		}
		due := versioned && card.Checked.Valid && !card.Checked.Time.After(now.Add(-time.Duration(hours)*time.Hour))
		canonical := false
		if versioned && (mode == MusicBrainzReserveInitialRelease || mode == MusicBrainzReserveRematchCandidate) {
			_, canonical, err = canonicalMatchingDirectFields(kind, card.Name, card.Fields, card.Evidence, card.Complete)
			if err != nil && mode == MusicBrainzReserveInitialRelease {
				return err
			}
		}
		switch mode {
		case MusicBrainzReserveCatalogMatch, musicBrainzReserveExplicitEdition, musicBrainzReserveIdentity:
			// Retirement does not mask a current accepted map. Even an
			// incomplete recent card must wait for TTL. Status checks the
			// full projection independently, without a second request.
			if mode == musicBrainzReserveExplicitEdition && refresh == nil {
				return ErrCatalogMatchInvalid
			}
			fresh = versioned && card.Checked.Valid && !due
			if fresh && refresh != nil {
				if err := target.invalidate(ctx, tx, refresh.intent.ReleaseID); err != nil {
					return err
				}
			}
		case MusicBrainzReserveTTL:
			fresh = !due
			pending, aliased, err := musicBrainzPendingTargetState(ctx, tx, sourceID, identity, kind, mbid)
			if err != nil {
				return err
			}
			if aliased {
				fresh = true
			} else if pending {
				fresh = false
			}
		case MusicBrainzReserveInitialRelease:
			fresh = canonical
		case MusicBrainzReserveRematchCandidate:
			if canonical && card.Authority == 3 && card.Checked.Valid && !due {
				var payload []byte
				err := tx.NewRaw(`SELECT c.payload
				FROM provider_source_entity e
				JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id AND c.provider_id=e.provider_id
					AND c.cache_key=? AND c.accepted_generation IS NOT NULL
					AND c.accepted_configuration_identity=? AND c.payload=e.raw_source
				WHERE e.provider_source_id=? AND e.provider_id=? AND e.entity_kind=? AND e.provider_key=?
					AND ((?='release' AND EXISTS (SELECT 1 FROM provider_release p WHERE p.provider_id=e.provider_id AND p.provider_key=e.provider_key))
						OR (?='artist' AND EXISTS (SELECT 1 FROM provider_artist p WHERE p.provider_id=e.provider_id AND p.provider_key=e.provider_key)))
					AND NOT EXISTS (
					SELECT 1 FROM musicbrainz_lookup_issue i
					WHERE i.provider_source_id=? AND i.configuration_identity=? AND i.entity_kind=?
						AND i.mbid=?::uuid
				) AND NOT EXISTS (
					SELECT 1 FROM musicbrainz_accepted_alias a
					WHERE a.provider_id=? AND a.entity_kind=? AND a.old_mbid=?::uuid
				)`, kind+"-lookup:"+mbid, identity, sourceID, source.ProviderID, kind, mbid,
					kind, kind, sourceID, identity, kind, mbid, source.ProviderID, kind, mbid).Scan(ctx, &payload)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("reserve MusicBrainz card: read candidate proof: %w", err)
				}
				fresh = err == nil && musicbrainz.ValidateLookupPayload(kind, mbid, payload) == nil
			}
		}
		if fresh {
			return validateFreshMusicBrainzReservation(ctx, tx, graph, evidence, releaseBindings, kind, mbid)
		}
		cacheKey := kind + "-lookup:" + mbid
		if recording != nil {
			op := Operation{Kind: "provider_recording_lookup", ProviderSourceID: &sourceID,
				ProviderConfigurationIdentity: &identity, ProviderCacheKey: &cacheKey}
			cooling, err := musicBrainzTTLCooling(ctx, tx, &op, now)
			if err != nil {
				return err
			}
			if cooling {
				return ErrMusicBrainzTTLCooling
			}
		}
		var generation, fetchOrder int64
		if err := tx.NewRaw(`INSERT INTO provider_response_cache (provider_source_id,provider_id,cache_key,generation,fetch_order)
			VALUES (?,?,?,1,nextval('provider_fetch_order_seq'))
			ON CONFLICT (provider_source_id,cache_key) DO UPDATE SET generation=provider_response_cache.generation+1,
			fetch_order=nextval('provider_fetch_order_seq') WHERE provider_response_cache.provider_id=EXCLUDED.provider_id
			RETURNING generation,fetch_order`, sourceID, source.ProviderID, cacheKey).Scan(ctx, &generation, &fetchOrder); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: reserve generation: %w", err)
		}
		// Take the cache row before advancing revisions, like response acceptance.
		// A stale decision rolls back the generation rather than publishing a ticket.
		if err := advanceCatalogEdgeRevisions(ctx, tx, releaseBindings); err != nil {
			return err
		}
		if err := graph.advance(ctx, tx); err != nil {
			return err
		}
		if err := evidence.advance(ctx, tx); err != nil {
			return err
		}
		// Recheck after the cache and revision writes acquired their locks.
		// A disabled catalog rolls back the provisional generation.
		if err := CheckCatalogEnabled(ctx, tx, code); err != nil {
			return err
		}
		if recording != nil {
			// Match response acceptance order: cache, revisions, then operation.
			// A claim during reservation must roll back the provisional generation.
			var epoch int64
			err := tx.NewRaw(`SELECT provider_execution_epoch FROM operation WHERE id=? FOR SHARE`,
				recording.Fence.OperationID).Scan(ctx, &epoch)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && epoch != recording.Fence.ExecutionEpoch) {
				return ErrRecordingIdentityStale
			}
			if err != nil {
				return fmt.Errorf("reserve recording identity: lock delivery: %w", err)
			}
			delivery, err := observeProviderDelivery(ctx, tx, ticket, recording.Fence)
			if err != nil {
				return err
			}
			if err := delivery.checkRecordingIdentity(ticket); err != nil {
				return err
			}
		}
		ticket = ProviderRefreshTicket{ProviderSourceID: sourceID, ProviderID: source.ProviderID, CacheKey: cacheKey, Generation: generation, FetchOrder: fetchOrder, ConfigurationIdentity: identity}
		ticket.recordingIdentity = recording
		if refresh != nil {
			current, err := readCatalogRefreshTarget(ctx, tx, refresh.intent.ReleaseID, refresh.intent.LookupOperationID,
				catalogRefreshQuestion{admittedMBID: mbid})
			if err != nil {
				return err
			}
			if !refresh.intent.matches(current) || current.MBID != target.MBID || current.revision != target.revision ||
				current.source != target.source {
				return ErrCatalogMatchStale
			}
			refresh.token = current.RefreshToken
			ticket.catalogRefresh = refresh
		}
		return nil
	})
	return ticket, fresh, err
}

// The target's evidence revision protects the inbound pending bucket, but a
// manual release retirement can change whether an old endpoint counts without
// changing the issue. A live rebind can also undo retirement without deleting
// the receipt. Capture both the logical release and its live binding revision.
func observeMusicBrainzTTLReleaseEndpoints(ctx context.Context, tx bun.Tx, graph *musicBrainzGraphCapture, sourceID uuid.UUID, identity, mbid string) ([]catalogEdgeObservation, error) {
	keys := []string{mbid}
	var oldKeys []string
	if err := tx.NewRaw(`SELECT mbid::text FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND configuration_identity=? AND entity_kind='release'
		AND status='replacement_pending' AND replacement_mbid=?::uuid`,
		sourceID, identity, mbid).Scan(ctx, &oldKeys); err != nil {
		return nil, fmt.Errorf("observe MusicBrainz pending release endpoints: %w", err)
	}
	if err := graph.observe(ctx, tx, "release", oldKeys...); err != nil {
		return nil, err
	}
	keys = append(keys, oldKeys...)
	var bindings []catalogEdgeObservation
	if err := tx.NewRaw(`SELECT DISTINCT r.scope,r.owner_id,r.revision FROM musicbrainz_manual_release_receipt retired
		JOIN provider_release p ON p.provider_id=retired.provider_id AND p.provider_key=retired.retired_mbid::text
		JOIN catalog_edge_revision r ON r.scope='provider_release' AND r.owner_id=p.id
		WHERE retired.provider_id=? AND retired.retired_mbid IN (?)`,
		graph.providerID, bun.List(keys)).Scan(ctx, &bindings); err != nil {
		return nil, fmt.Errorf("observe MusicBrainz release binding revisions: %w", err)
	}
	return bindings, nil
}

// Read all current revisions in one statement. Matching revisions mean the
// earlier reads agree with this snapshot, including keys still absent; unlike
// the reservation path this doesn't take revision write locks or create rows.
func validateFreshMusicBrainzReservation(ctx context.Context, tx bun.Tx, graph, evidence musicBrainzGraphCapture, bindings []catalogEdgeObservation, kind, mbid string) error {
	keys := make([]string, 0, len(graph.observed))
	revisions := make([]int64, 0, len(graph.observed))
	for key, revision := range graph.observed {
		keys = append(keys, key.key)
		revisions = append(revisions, revision)
	}
	query := `SELECT NOT EXISTS (
		SELECT 1 FROM unnest(ARRAY[?]::text[],ARRAY[?]::bigint[]) AS e(provider_key,revision)
		LEFT JOIN musicbrainz_graph_revision r ON r.provider_id=? AND r.entity_kind=? AND r.provider_key=e.provider_key
		WHERE COALESCE(r.revision,0)<>e.revision
	) AND COALESCE((SELECT revision FROM musicbrainz_evidence_revision
		WHERE provider_source_id=? AND entity_kind=? AND provider_key=?),0)=?`
	args := []any{bun.List(keys), bun.List(revisions), graph.providerID, kind, evidence.sourceID, kind, mbid,
		evidence.observed[graphIdentity{kind, mbid}]}
	if len(bindings) != 0 {
		ids := make([]uuid.UUID, 0, len(bindings))
		versions := make([]int64, 0, len(bindings))
		for _, binding := range bindings {
			ids = append(ids, binding.OwnerID)
			versions = append(versions, binding.Revision)
		}
		query += ` AND NOT EXISTS (
			SELECT 1 FROM unnest(ARRAY[?]::uuid[],ARRAY[?]::bigint[]) AS e(owner_id,revision)
			LEFT JOIN catalog_edge_revision r ON r.scope='provider_release' AND r.owner_id=e.owner_id
			WHERE r.revision IS DISTINCT FROM e.revision)`
		args = append(args, bun.List(ids), bun.List(versions))
	}
	var valid bool
	if err := tx.NewRaw(query, args...).Scan(ctx, &valid); err != nil {
		return fmt.Errorf("validate fresh MusicBrainz reservation: %w", err)
	}
	if !valid {
		return fmt.Errorf("validate fresh MusicBrainz reservation: %w", errMusicBrainzMergeStale)
	}
	return nil
}
