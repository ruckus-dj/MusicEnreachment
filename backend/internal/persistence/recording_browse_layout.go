package persistence

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// RecordingBrowseLayouts reads the complete position list even when the caller
// needs only a subset. Without an explicit selection, use known track links.
func (repository *ProviderCacheRepository) RecordingBrowseLayouts(ctx context.Context, scope MatchingCanonicalScope, releases, needed []string) ([]catalogdb.MatchingRelease, map[string]int64, error) {
	if len(needed) < 2 {
		return nil, nil, nil
	}
	query := `SELECT e.provider_key, e.content_revision, e.fields->'normalized_tracks' AS tracks
		FROM provider_source_entity e
		JOIN provider_source s ON s.id=e.provider_source_id AND s.configuration_identity=?
		WHERE e.provider_source_id=? AND e.entity_kind='release' AND e.content_revision>0
		AND ` + directReleaseTracksSQL + ` AND e.provider_key IN (`
	args := []any{scope.ConfigurationIdentity, scope.ProviderSourceID}
	if len(releases) != 0 {
		query += "?)"
		args = append(args, bun.List(releases))
	} else {
		query += `SELECT r.provider_key FROM provider_source_release_track t
			JOIN provider_recording c ON c.id=t.recording_id
			JOIN provider_release r ON r.id=t.release_id
			WHERE t.provider_source_id=? AND t.present AND c.provider_key IN (?)
			GROUP BY r.provider_key HAVING count(DISTINCT c.provider_key)>1)`
		args = append(args, scope.ProviderSourceID, bun.List(needed))
	}
	var rows []struct {
		ProviderKey     string
		ContentRevision int64
		Tracks          json.RawMessage
	}
	if err := repository.db.NewRaw(query, args...).Scan(ctx, &rows); err != nil {
		return nil, nil, err
	}
	layouts := make([]catalogdb.MatchingRelease, 0, len(rows))
	revisions := make(map[string]int64, len(rows))
	for _, row := range rows {
		var tracks []struct {
			ID string `json:"recording_provider_key"`
		}
		if !validCanonicalID(row.ProviderKey) || json.Unmarshal(row.Tracks, &tracks) != nil {
			continue
		}
		layout := catalogdb.MatchingRelease{ProviderKey: row.ProviderKey, Complete: true}
		for _, track := range tracks {
			if !validCanonicalID(track.ID) {
				layout.Complete = false
				break
			}
			layout.Tracks = append(layout.Tracks, catalogdb.MatchingReleaseTrack{RecordingProviderKey: track.ID})
		}
		layouts = append(layouts, layout)
		revisions[row.ProviderKey] = row.ContentRevision
	}
	return layouts, revisions, nil
}

// EnqueueDueRecordingBrowse leaves provider I/O on the existing background queue.
func (repository *ProviderCacheRepository) EnqueueDueRecordingBrowse(ctx context.Context, client RiverInserter, scope MatchingCanonicalScope, release string, targets []string) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		args := MusicBrainzCatalogEntityArgs{SourceID: scope.ProviderSourceID, ConfigurationIdentity: scope.ConfigurationIdentity,
			EntityKind: "recording", MBID: release, RecordingIDs: targets, TTL: true}
		_, _, _, err := enqueueCatalogEnrichmentTx(ctx, tx, client, args)
		return err
	})
}

// Claim the batch atomically with the first send of each page. Only the same
// walk may continue an unchanged obligation. A concurrent sweep losing any
// target must replan on its next tick, without consuming an HTTP attempt.
func rememberTTLRecordingBrowse(ctx context.Context, tx bun.Tx, args MusicBrainzCatalogEntityArgs, root int64) error {
	tickets := deliveryTickets(ctx)
	if tickets == nil || tickets.Revision <= 0 {
		return ErrMusicBrainzDeliveryJournal
	}
	hours, err := musicBrainzCardTTLHours(ctx, tx)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO provider_recording_ttl_browse AS b
		(provider_source_id, configuration_identity, recording_mbid, release_mbid, obligation, root_job_id)
		SELECT t.*, ? FROM (`+ttlRecordingBrowseObligations+`
			AND r.content_revision=?
			AND c.last_successful_check_at<=clock_timestamp()-(? * interval '1 hour')
			AND NOT EXISTS (SELECT 1 FROM provider_musicbrainz_ttl_cooldown cd
				WHERE cd.provider_source_id=s.id AND cd.configuration_identity=s.configuration_identity
				AND cd.operation_kind='provider_recording_lookup' AND cd.provider_cache_key='recording-lookup:' || c.provider_key
				AND cd.cooldown_until>clock_timestamp())
		) t ORDER BY t.recording_mbid
		ON CONFLICT (provider_source_id, configuration_identity, recording_mbid, release_mbid)
		DO UPDATE SET obligation=excluded.obligation, root_job_id=excluded.root_job_id
		WHERE (b.root_job_id=excluded.root_job_id AND b.obligation=excluded.obligation)
			OR (b.root_job_id<>excluded.root_job_id AND b.obligation<>excluded.obligation)`,
		root, args.ConfigurationIdentity, args.SourceID, args.MBID, bun.List(args.RecordingIDs), tickets.Revision, hours)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != int64(len(args.RecordingIDs)) {
		return river.JobCancel(errors.New("MusicBrainz TTL recording browse superseded"))
	}
	return nil
}
