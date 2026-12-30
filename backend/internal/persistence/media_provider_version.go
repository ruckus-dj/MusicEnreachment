package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

const mediaVersionPrefix = "media-relations-v1:"

func mediaVersionKey(id uuid.UUID, attempt int) string {
	return fmt.Sprintf("%s%s:%d", mediaVersionPrefix, id, attempt)
}

// Preserve ordering and only the active public links used by the resolvers.
// Missing evidence is distinct from an explicitly empty relationship list.
func projectMediaRelations(kind string, raw []byte) ([]byte, error) {
	var fields struct {
		Relations []json.RawMessage `json:"relations"`
	}
	if json.Unmarshal(raw, &fields) != nil || fields.Relations == nil {
		return nil, nil
	}
	relations, err := musicbrainz.LookupURLRelations(raw)
	if err != nil {
		return nil, nil
	}
	links := make([]any, 0, len(relations))
	for _, rel := range relations {
		if rel.Ended {
			continue
		}
		resource, ok := applemusic.NormalizeAlbumURL(rel.URL)
		label := "streaming"
		if kind == "artist" {
			resource, ok = applemusic.NormalizeArtistURL(rel.URL)
			if !ok {
				u, err := url.Parse(rel.URL)
				if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
					u.Port() != "" && u.Port() != "443" {
					continue
				}
				label = strings.ToLower(rel.Type)
				ok = label == "image" && strings.EqualFold(u.Hostname(), "commons.wikimedia.org") && strings.HasPrefix(u.Path, "/wiki/File:") ||
					label == "wikidata" && strings.EqualFold(u.Hostname(), "www.wikidata.org") &&
						(strings.HasPrefix(u.Path, "/wiki/Q") || strings.HasPrefix(u.Path, "/entity/Q"))
				resource = u.String()
			}
		}
		if ok {
			links = append(links, map[string]any{"type": label, "url": map[string]string{"resource": resource}})
		}
	}
	return json.Marshal(map[string]any{"relations": links})
}

func lockMediaVersion(ctx context.Context, tx bun.Tx, key string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('media-version'),hashtext(?))`, key)
	return err
}

func mediaVersionDigest(key string, source uuid.UUID, identity, kind, mbid string, payload []byte) string {
	return mediaDigest(key, source.String(), identity, kind, mbid, string(payload))
}

// The immutable projection is owned by an application attempt. Its key and
// digest do not require the operation or either River job to survive cleanup.
func pinMediaVersion(ctx context.Context, tx bun.Tx, op *Operation, allowCreate bool) (string, error) {
	kind, mbid, valid := musicBrainzDirectLookupKey(*op.ProviderCacheKey)
	if !valid || op.Kind != "provider_"+kind+"_lookup" {
		return "", ErrMediaStorage
	}
	source, identity := *op.ProviderSourceID, *op.ProviderConfigurationIdentity
	key := mediaVersionKey(op.ID, op.Attempt)
	if err := lockMediaVersion(ctx, tx, key); err != nil {
		return "", err
	}
	var raw []byte
	err := tx.NewRaw(`SELECT payload FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, source, key).Scan(ctx, &raw)
	if err == nil {
		return mediaVersionDigest(key, source, identity, kind, mbid, raw), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if !allowCreate {
		return "", nil
	}
	// The companion carries effective authority-3 relations even when the
	// latest response omitted the field. Its generation need not advance.
	var provider uuid.UUID
	var companion bool
	err = tx.NewRaw(`SELECT c.provider_id,c.payload,c.cache_key<>? FROM provider_response_cache c
		JOIN provider_source s ON s.id=c.provider_source_id AND s.configuration_identity=?
		WHERE c.provider_source_id=? AND c.fetched_at IS NOT NULL AND
		((c.cache_key=? AND c.accepted_generation IS NOT NULL AND c.accepted_configuration_identity=?)
		 OR (?='release' AND c.cache_key=?))
		ORDER BY c.cache_key<>? DESC LIMIT 1`, *op.ProviderCacheKey, identity, source, *op.ProviderCacheKey,
		identity, kind, "release-url-lookup-v1:"+mbid, *op.ProviderCacheKey).Scan(ctx, &provider, &raw, &companion)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !companion {
		if _, err := musicbrainz.ProjectAcceptedLookup(kind, mbid, raw); err != nil {
			return "", nil
		}
	}
	projected, err := projectMediaRelations(kind, raw)
	if err != nil || projected == nil {
		return "", err
	}
	err = tx.Tx.QueryRowContext(ctx, `INSERT INTO provider_response_cache
		(provider_source_id,provider_id,cache_key,payload,fetched_at)
		VALUES ($1,$2,$3,$4::jsonb,clock_timestamp()) RETURNING payload`, source, provider, key, string(projected)).Scan(&raw)
	if err != nil {
		return "", err
	}
	return mediaVersionDigest(key, source, identity, kind, mbid, raw), nil
}

func ReadMediaLookupVersion(ctx context.Context, db bun.IDB, id uuid.UUID, attempt int, version, identity, kind, mbid string) ([]byte, error) {
	key := mediaVersionKey(id, attempt)
	var raw []byte
	var source uuid.UUID
	err := db.NewRaw(`SELECT c.provider_source_id,c.payload FROM provider_response_cache c
		JOIN provider_source s ON s.id=c.provider_source_id AND s.configuration_identity=?
		JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
		WHERE c.cache_key=? AND c.accepted_generation IS NULL AND c.generation=0 AND c.fetch_order=0`,
		identity, key).Scan(ctx, &source, &raw)
	if err != nil {
		return nil, err
	}
	if version != mediaVersionDigest(key, source, identity, kind, mbid, raw) {
		return nil, ErrMediaStorage
	}
	return raw, nil
}

func CleanupMediaLookupTx(ctx context.Context, tx bun.Tx, id uuid.UUID, attempt int) error {
	key := mediaVersionKey(id, attempt)
	if err := lockMediaVersion(ctx, tx, key); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM provider_response_cache WHERE cache_key=? AND accepted_generation IS NULL
		AND NOT EXISTS (SELECT FROM library_artwork_delivery WHERE mb_operation_id=? AND mb_attempt=?
			AND mb_checkpoint->>'stage'<>'done' AND mb_checkpoint->>'outcome' IN ('pending','success')
		UNION ALL SELECT FROM publication_automatic_album_cover_demand WHERE mb_operation_id=? AND mb_attempt=?
			AND mb_checkpoint->>'outcome' IN ('pending','success'))`, key, id, attempt, id, attempt)
	return err
}

// Cascading removal can bypass normal consumption. Reuse the provider
// listener's startup/reconnect catch-up, then recheck under the same lock
// as pinning. Never expire a version by age.
func cleanupOrphanedMediaVersions(ctx context.Context, db *bun.DB) error {
	var candidates []struct {
		ID      uuid.UUID
		Attempt int
	}
	err := db.NewRaw(`SELECT split_part(cache_key,':',2)::uuid AS id,split_part(cache_key,':',3)::integer AS attempt
		FROM provider_response_cache c WHERE cache_key LIKE 'media-relations-v1:%' AND accepted_generation IS NULL
		AND NOT EXISTS (SELECT FROM library_artwork_delivery WHERE mb_checkpoint->>'stage'<>'done'
			AND c.cache_key=concat('media-relations-v1:',mb_operation_id,':',mb_attempt)
		UNION ALL SELECT FROM publication_automatic_album_cover_demand
			WHERE c.cache_key=concat('media-relations-v1:',mb_operation_id,':',mb_attempt))`).Scan(ctx, &candidates)
	if err != nil {
		return err
	}
	for _, v := range candidates {
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return CleanupMediaLookupTx(ctx, tx, v.ID, v.Attempt)
		}); err != nil {
			return err
		}
	}
	return nil
}
