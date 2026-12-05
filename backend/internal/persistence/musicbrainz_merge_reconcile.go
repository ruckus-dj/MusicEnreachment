package persistence

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const musicBrainzReplacementBudget = 8

var errMusicBrainzMergeStale = errors.New("musicbrainz merge capture is stale")

// ReconcileMusicBrainzReplacements considers only targets already verified by
// an independent direct lookup. This pass never performs network or file I/O.
func (repository *ProviderCacheRepository) ReconcileMusicBrainzReplacements(
	ctx context.Context, source AutomaticFallbackProviderSource, freshAfter time.Time,
) error {
	var candidates []struct {
		Namespace                string `bun:"namespace"`
		Kind                     string `bun:"entity_kind"`
		OldMBID                  string `bun:"old_mbid"`
		TargetMBID               string `bun:"target_mbid"`
		IssueFetchOrder          int64  `bun:"fetch_order"`
		TargetContentRevision    int64  `bun:"content_revision"`
		TargetAcceptedGeneration int64  `bun:"accepted_generation"`
		TargetPayloadSHA256      []byte `bun:"accepted_payload_sha256"`
	}
	err := repository.db.NewRaw(`SELECT s.namespace, i.entity_kind, i.mbid::text AS old_mbid, i.replacement_mbid::text AS target_mbid,
			i.fetch_order, e.content_revision, c.accepted_generation, c.accepted_payload_sha256
		FROM musicbrainz_lookup_issue i
		JOIN provider_source s ON s.id=i.provider_source_id AND s.configuration_identity=i.configuration_identity
		JOIN provider_source_entity e ON e.provider_source_id=s.id AND e.provider_id=s.provider_id
			AND e.entity_kind=i.entity_kind AND e.provider_key=i.replacement_mbid::text
		JOIN provider_response_cache c ON c.provider_source_id=s.id AND c.provider_id=s.provider_id
			AND c.cache_key=i.entity_kind || '-lookup:' || i.replacement_mbid::text
		WHERE s.id=? AND s.provider_id=? AND s.endpoint=? AND s.configuration_identity=?
			AND i.status='replacement_pending' AND i.merge_conflict_fetch_order IS DISTINCT FROM i.fetch_order
			AND (e.entity_kind<>'release' OR e.complete) AND e.authority=3
			AND e.content_revision IS NOT NULL AND e.last_successful_check_at>=?
			AND c.accepted_configuration_identity=i.configuration_identity
			AND c.accepted_generation IS NOT NULL AND c.accepted_payload_sha256 IS NOT NULL
			AND lower(c.payload->>'id')=i.replacement_mbid::text AND e.raw_source=c.payload
			AND e.last_successful_check_at>=i.observed_at
			AND NOT EXISTS (
				SELECT 1 FROM musicbrainz_accepted_alias accepted
				WHERE accepted.provider_id=s.provider_id AND accepted.entity_kind=i.entity_kind AND accepted.old_mbid=i.mbid
			)
			AND (i.entity_kind<>'release' OR NOT EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
				AND previous.provider_id=s.provider_id AND previous.provider_key IN (i.mbid::text,i.replacement_mbid::text)))
			AND NOT EXISTS (
				SELECT 1 FROM musicbrainz_manual_entity_receipt receipt
				WHERE receipt.provider_id=s.provider_id AND receipt.entity_kind=i.entity_kind AND (
					(i.entity_kind='artist' AND EXISTS (SELECT 1 FROM provider_artist p
						WHERE p.provider_id=s.provider_id AND p.id=receipt.old_provider_entity_id
							AND p.provider_key IN (i.mbid::text,i.replacement_mbid::text)))
					OR (i.entity_kind='recording' AND EXISTS (SELECT 1 FROM provider_recording p
						WHERE p.provider_id=s.provider_id AND p.id=receipt.old_provider_entity_id
							AND p.provider_key IN (i.mbid::text,i.replacement_mbid::text)))
				)
			)
			AND NOT EXISTS (
				SELECT 1 FROM musicbrainz_lookup_issue blocked
				WHERE blocked.provider_source_id=i.provider_source_id AND blocked.configuration_identity=i.configuration_identity
				  AND blocked.entity_kind=i.entity_kind AND blocked.mbid=i.replacement_mbid
			)
		ORDER BY i.observed_at, i.entity_kind, i.mbid LIMIT ?`,
		source.ID, source.ProviderID, source.Endpoint, source.ConfigurationIdentity, freshAfter, musicBrainzReplacementBudget).Scan(ctx, &candidates)
	if err != nil {
		return fmt.Errorf("list verified MusicBrainz replacements: %w", err)
	}
	var result error
	for _, row := range candidates {
		var move musicBrainzMergeMove
		switch row.Kind {
		case "artist":
			move = moveMusicBrainzArtistBinding
		case "release":
			move = moveMusicBrainzReleaseBinding
		case "recording":
			move = moveMusicBrainzRecordingBinding
		}
		_, err := repository.acceptMusicBrainzMerge(ctx, musicBrainzMerge{
			Source: ProviderSource{
				ID: source.ID, ProviderID: source.ProviderID, Namespace: row.Namespace,
				Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
			},
			Kind: row.Kind, OldMBID: row.OldMBID, TargetMBID: row.TargetMBID, IssueFetchOrder: row.IssueFetchOrder,
			TargetContentRevision: row.TargetContentRevision, TargetAcceptedGeneration: row.TargetAcceptedGeneration,
			TargetPayloadSHA256: row.TargetPayloadSHA256,
			FreshAfter:          freshAfter,
		}, move)
		if !errors.Is(err, errMusicBrainzMergeStale) {
			result = errors.Join(result, err)
		}
	}
	return result
}
