package persistence

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// targets selects local catalog IDs as (kind, id). The caller must have
// changed a visible row; even an unbound provider entity wakes library lists.
func notifyProviderLibraryTargets(ctx context.Context, tx bun.IDB, targets string, args ...any) error {
	return notifyLibraryTargetQuery(ctx, tx, true, true, targets, args...)
}

func notifyProviderLocalBindings(ctx context.Context, tx bun.IDB, kind string, ids ...uuid.UUID) error {
	if kind == "track" || len(ids) == 0 {
		return nil
	}
	return notifyProviderLibraryTargets(ctx, tx, `SELECT ?::text, unnest(ARRAY[?]::uuid[])`, kind, bun.List(ids))
}

// providerLibraryChanges batches writes to a source's entity and edge graph.
// The provider keys are exact, whereas the artist MBIDs used by release
// credits and photos historically resolve case-insensitively across providers.
type providerLibraryChanges struct {
	artists, recordings, releases, creditedArtists []string
	releaseEdges                                   []uuid.UUID
}

func (c *providerLibraryChanges) entity(kind, key string, fields ...string) {
	switch kind {
	case "artist":
		c.artists = append(c.artists, key)
	case "recording":
		c.recordings = append(c.recordings, key)
	case "release":
		c.releases = append(c.releases, key)
		for _, raw := range fields {
			c.releaseCredits(raw)
		}
	}
}

var providerCreditMBID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (c *providerLibraryChanges) releaseCredits(fields string) {
	var release map[string]json.RawMessage
	var credits []json.RawMessage
	if json.Unmarshal([]byte(fields), &release) != nil || json.Unmarshal(release["artist-credit"], &credits) != nil {
		return
	}
	for _, raw := range credits {
		var credit, artist map[string]json.RawMessage
		var id string
		if json.Unmarshal(raw, &credit) != nil || json.Unmarshal(credit["artist"], &artist) != nil {
			continue
		}
		if json.Unmarshal(artist["id"], &id) == nil && providerCreditMBID.MatchString(id) {
			c.creditedArtists = append(c.creditedArtists, strings.ToLower(id))
		}
	}
}

func (c *providerLibraryChanges) notify(ctx context.Context, tx bun.Tx, providerID uuid.UUID) error {
	if len(c.artists)+len(c.recordings)+len(c.releases)+len(c.creditedArtists)+len(c.releaseEdges) == 0 {
		return nil
	}
	return notifyProviderLibraryTargets(ctx, tx, `
		SELECT 'artist', b.local_artist_id FROM provider_local_artist b
		JOIN provider_artist a ON (a.provider_id,a.id)=(b.provider_id,b.provider_artist_id)
		WHERE (a.provider_id=? AND a.provider_key IN (?)) OR lower(a.provider_key) IN (?)
		UNION
		SELECT 'recording', b.local_recording_id FROM provider_local_recording b
		JOIN provider_recording r ON (r.provider_id,r.id)=(b.provider_id,b.provider_recording_id)
		WHERE r.provider_id=? AND r.provider_key IN (?)
		UNION
		SELECT 'release', b.local_release_id FROM (
			SELECT local_release_id,provider_id,provider_release_id FROM provider_local_release
			UNION ALL
			SELECT release_id,provider_id,provider_release_id FROM metadata_edition
		) b JOIN provider_release r ON (r.provider_id,r.id)=(b.provider_id,b.provider_release_id)
		WHERE r.provider_id=? AND (r.provider_key IN (?) OR r.id IN (?))`,
		providerID, bun.List(c.artists), bun.List(c.creditedArtists),
		providerID, bun.List(c.recordings), providerID, bun.List(c.releases), bun.List(c.releaseEdges))
}
