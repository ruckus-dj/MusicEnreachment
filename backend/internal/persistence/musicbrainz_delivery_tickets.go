package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

type musicBrainzTicketsKey struct{}

// One request or release walk. Only the original counters and hashes travel
// across claims. The current delivery must establish its own fence.
type musicBrainzTickets struct {
	Revision       int64
	Layout         string
	Orders         map[string][2]int64
	DiscoveryOrder int64
	ChargedEpoch   int64
	Discography    string `json:",omitempty"`
	Priority       int    `json:",omitempty"`
	claim          *ArtistDiscographyClaim
	obligation     string
	fingerprint    string
	fetched        time.Time
	replay         bool
	probeReleases  []string
	release        string
}

func WithMusicBrainzTickets(ctx context.Context) context.Context {
	if !musicbrainz.HasDelivery(ctx) {
		return ctx
	}
	return context.WithValue(ctx, musicBrainzTicketsKey{}, &musicBrainzTickets{Orders: make(map[string][2]int64)})
}

// Inline catalog walks have no provider operation ID. Use the fenced
// obligation and artist to resume only this walk across River successors.
func InlineDiscographyOwner(ctx context.Context, source uuid.UUID, artist string) (*ArtistDiscographyOwner, error) {
	job, _ := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery)
	if job == nil {
		return &ArtistDiscographyOwner{Inline: uuid.New()}, nil
	}
	// Keep the lease fence independent of the provider's mutable request state.
	d := &musicBrainzDelivery{db: job.db, job: job.job, args: job.args}
	if err := d.transaction(ctx, false, func(bun.Tx) error { return nil }); err != nil {
		return nil, err
	}
	id := uuid.NewSHA1(source, []byte(d.owner.scope+":"+artist))
	return &ArtistDiscographyOwner{Inline: id, delivery: d}, nil
}

func WithDiscographyTickets(ctx context.Context, owner ArtistDiscographyOwner, claim *ArtistDiscographyClaim) context.Context {
	ctx = WithMusicBrainzTickets(ctx)
	if t := deliveryTickets(ctx); t != nil {
		t.claim = claim
		if owner.delivery != nil {
			t.Discography = owner.Inline.String()
		}
	}
	return ctx
}

func WithRecordingBrowseTickets(ctx context.Context, release string, revision int64) context.Context {
	ctx = WithMusicBrainzTickets(ctx)
	if t := deliveryTickets(ctx); t != nil {
		t.Revision = revision
		t.Layout = fmt.Sprintf("%x", sha256.Sum256([]byte(release)))
	}
	return ctx
}

func WithRecordingProbeReplay(ctx context.Context, releases []string) context.Context {
	ctx = WithMusicBrainzTickets(ctx)
	if t := deliveryTickets(ctx); t != nil {
		t.probeReleases = append([]string{}, releases...)
	}
	return ctx
}

func deliveryTickets(ctx context.Context) *musicBrainzTickets {
	t, _ := ctx.Value(musicBrainzTicketsKey{}).(*musicBrainzTickets)
	return t
}

func MusicBrainzFetchedAt(ctx context.Context, fallback time.Time) time.Time {
	if t := deliveryTickets(ctx); t != nil && !t.fetched.IsZero() {
		return t.fetched
	}
	return fallback
}

func (t *musicBrainzTickets) snapshot() (*string, error) {
	if t == nil {
		return nil, nil
	}
	data, err := json.Marshal(t)
	s := string(data)
	return &s, err
}

func (t *musicBrainzTickets) restore(data []byte, fetched time.Time) error {
	if t == nil && len(data) == 0 {
		return nil
	}
	var saved musicBrainzTickets
	if t == nil || json.Unmarshal(data, &saved) != nil || saved.Orders == nil || fetched.IsZero() {
		return ErrMusicBrainzDeliveryJournal
	}
	if t.probeReleases != nil {
		for _, release := range t.probeReleases {
			if saved.Layout == fmt.Sprintf("%x", sha256.Sum256([]byte(release))) {
				t.release = release
				break
			}
		}
		if t.release == "" || saved.Revision <= 0 {
			return ErrMatchingCanonicalDependenciesStale
		}
		t.Revision, t.Layout = saved.Revision, saved.Layout
	}
	if saved.Revision != t.Revision || saved.Layout != t.Layout || saved.Discography != t.Discography {
		return ErrMatchingCanonicalDependenciesStale
	}
	t.DiscoveryOrder, t.ChargedEpoch = saved.DiscoveryOrder, saved.ChargedEpoch
	t.Orders, t.replay, t.fetched = saved.Orders, true, fetched
	return nil
}

func refreshCounterKey(source uuid.UUID, identity, key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(source.String()+"\x00"+identity+"\x00"+key)))
}

func reserveRefreshCounters(ctx context.Context, tx bun.Tx, source, provider uuid.UUID, identity, key string) (int64, int64, error) {
	t := deliveryTickets(ctx)
	var hash string
	if t != nil {
		if t.probeReleases != nil && !t.replay {
			return 0, 0, ErrMusicBrainzDeliveryJournal
		}
		hash = refreshCounterKey(source, identity, key)
		if t.replay {
			order := t.Orders[hash]
			var current bool
			err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_response_cache WHERE
				provider_source_id=? AND provider_id=? AND cache_key=? AND generation=? AND fetch_order=?)`,
				source, provider, key, order[0], order[1]).Scan(ctx, &current)
			if err != nil {
				return 0, 0, err
			}
			if !current || order[0] <= 0 || order[1] <= 0 {
				return 0, 0, ErrMatchingCanonicalDependenciesStale
			}
			return order[0], order[1], nil
		}
	}
	var generation, fetchOrder int64
	err := tx.NewRaw(`INSERT INTO provider_response_cache (provider_source_id,provider_id,cache_key,generation,fetch_order)
		VALUES (?,?,?,1,nextval('provider_fetch_order_seq'))
		ON CONFLICT (provider_source_id,cache_key) DO UPDATE SET generation=provider_response_cache.generation+1,
		fetch_order=nextval('provider_fetch_order_seq') WHERE provider_response_cache.provider_id=EXCLUDED.provider_id
		RETURNING generation,fetch_order`, source, provider, key).Scan(ctx, &generation, &fetchOrder)
	if t != nil && err == nil {
		t.Orders[hash] = [2]int64{generation, fetchOrder}
	}
	return generation, fetchOrder, err
}
