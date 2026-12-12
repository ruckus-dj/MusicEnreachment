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

const (
	MusicBrainzReserveTTL MusicBrainzReservationMode = iota
	MusicBrainzReserveInitialRelease
	MusicBrainzReserveRematchCandidate
)

// ReserveMusicBrainzCardIfNeeded checks current evidence and reserves its
// generation under the same entity lock used by response acceptance. The
// transaction is committed before the caller sends any network request.
func (repository *ProviderCacheRepository) ReserveMusicBrainzCardIfNeeded(ctx context.Context, sourceID uuid.UUID, identity, kind, mbid string, mode MusicBrainzReservationMode) (ProviderRefreshTicket, bool, error) {
	var ticket ProviderRefreshTicket
	if sourceID == uuid.Nil || identity == "" || !validCanonicalKey(MatchingCanonicalKey{Kind: kind, MBID: mbid}) ||
		mode < MusicBrainzReserveTTL || mode > MusicBrainzReserveRematchCandidate || (mode == MusicBrainzReserveInitialRelease && kind != "release") {
		return ticket, false, errors.New("invalid MusicBrainz conditional reservation")
	}
	var fresh bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: lock configuration: %w", err)
		}
		var current string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &current); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: read configuration: %w", err)
		}
		if current != identity {
			return errors.New("reserve MusicBrainz card: configuration changed")
		}
		var source ProviderSource
		var code string
		if err := tx.NewRaw(`SELECT s.id,s.provider_id,s.configuration_identity,p.code FROM provider_source s JOIN provider p ON p.id=s.provider_id WHERE s.id=? FOR SHARE OF s`, sourceID).
			Scan(ctx, &source.ID, &source.ProviderID, &source.ConfigurationIdentity, &code); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: lock source: %w", err)
		}
		if source.ConfigurationIdentity != identity || code != "musicbrainz" {
			return errors.New("reserve MusicBrainz card: source changed")
		}
		if err := lockMusicBrainzGraphKeys(ctx, tx, source.ProviderID, true, musicBrainzGraphKey(kind, mbid)); err != nil {
			return err
		}
		hours := appsettings.DefaultMusicBrainzMetadataTTLHours
		if mode != MusicBrainzReserveInitialRelease {
			var savedTTL string
			err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`, appsettings.MusicBrainzMetadataTTLHoursKey).Scan(ctx, &savedTTL)
			if err == nil {
				hours, err = strconv.Atoi(savedTTL)
				if err != nil || hours < appsettings.MinMusicBrainzMetadataTTLHours || hours > appsettings.MaxMusicBrainzMetadataTTLHours {
					return errors.New("reserve MusicBrainz card: invalid configured TTL")
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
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
				err := tx.NewRaw(`SELECT c.payload FROM provider_response_cache c
				JOIN provider_source_entity e ON e.provider_source_id=c.provider_source_id AND e.provider_id=c.provider_id
					AND e.entity_kind=? AND e.provider_key=?
				WHERE c.provider_source_id=? AND c.provider_id=? AND c.cache_key=?
					AND c.accepted_generation IS NOT NULL AND c.accepted_configuration_identity=?
					AND e.raw_source=c.payload
					AND ((?='release' AND EXISTS (SELECT 1 FROM provider_release p WHERE p.provider_id=c.provider_id AND p.provider_key=e.provider_key))
						OR (?='artist' AND EXISTS (SELECT 1 FROM provider_artist p WHERE p.provider_id=c.provider_id AND p.provider_key=e.provider_key))
						OR (?='recording' AND EXISTS (SELECT 1 FROM provider_recording p WHERE p.provider_id=c.provider_id AND p.provider_key=e.provider_key)))
					AND NOT EXISTS (
					SELECT 1 FROM musicbrainz_lookup_issue i
					WHERE i.provider_source_id=? AND i.configuration_identity=? AND i.entity_kind=?
						AND i.mbid=?::uuid
				) AND NOT EXISTS (
					SELECT 1 FROM musicbrainz_accepted_alias a
					WHERE a.provider_id=? AND a.entity_kind=? AND a.old_mbid=?::uuid
				)`, kind, mbid, sourceID, source.ProviderID, kind+"-lookup:"+mbid, identity,
					kind, kind, kind, sourceID, identity, kind, mbid, source.ProviderID, kind, mbid).Scan(ctx, &payload)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("reserve MusicBrainz card: read candidate proof: %w", err)
				}
				fresh = err == nil && musicbrainz.ValidateLookupPayload(kind, mbid, payload) == nil
			}
		}
		if fresh {
			return nil
		}
		cacheKey := kind + "-lookup:" + mbid
		var generation, fetchOrder int64
		if err := tx.NewRaw(`INSERT INTO provider_response_cache (provider_source_id,provider_id,cache_key,generation,fetch_order)
			VALUES (?,?,?,1,nextval('provider_fetch_order_seq'))
			ON CONFLICT (provider_source_id,cache_key) DO UPDATE SET generation=provider_response_cache.generation+1,
			fetch_order=nextval('provider_fetch_order_seq') WHERE provider_response_cache.provider_id=EXCLUDED.provider_id
			RETURNING generation,fetch_order`, sourceID, source.ProviderID, cacheKey).Scan(ctx, &generation, &fetchOrder); err != nil {
			return fmt.Errorf("reserve MusicBrainz card: reserve generation: %w", err)
		}
		ticket = ProviderRefreshTicket{ProviderSourceID: sourceID, ProviderID: source.ProviderID, CacheKey: cacheKey, Generation: generation, FetchOrder: fetchOrder, ConfigurationIdentity: identity}
		return nil
	})
	return ticket, fresh, err
}
