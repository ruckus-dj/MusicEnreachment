package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// PublishedAlbum holds the common inputs for scoring the incumbent and challengers.
type PublishedAlbum struct {
	CurrentKey  string
	Positions   map[uuid.UUID]domain.MediaVariantID
	Generations map[uuid.UUID]uuid.UUID
	Captures    []IncomingGroupingCapture
	Threshold   float64
	Snapshot    ProviderMatchingSnapshot
}

// Reuse the admitted album choice. A secondary MB binding alone does not
// make a published Local album eligible for an intra-catalog replacement.
const publishedMBFrom = `
	FROM metadata_edition d
	JOIN provider_local_release b ON b.local_release_id=d.release_id
		AND b.provider_id=d.provider_id AND b.provider_release_id=d.provider_release_id
	JOIN provider p ON p.id=b.provider_id AND p.code='musicbrainz'
	JOIN provider_source s ON s.provider_id=p.id AND s.id=? AND s.configuration_identity=?
	JOIN app_setting a ON a.setting_name='musicbrainz_config_identity'
		AND a.setting_value=s.configuration_identity
	JOIN release_track r ON r.release_id=d.release_id
	JOIN track_publication t ON t.position_id=r.id
	JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
	WHERE d.position_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM catalog_policy WHERE code=p.code AND NOT enabled)`

// The caller owns list freshness, manual authority, coverage and transaction
// retries. Missing original evidence invalidates the entire comparison.
func readPublishedAlbum(ctx context.Context, tx bun.Tx, releaseID, sourceID uuid.UUID, configurationIdentity string, delta MusicBrainzEditionDelta) (PublishedAlbum, error) {
	var scope struct {
		Endpoint   string
		CurrentKey string
	}
	table, key := delta.tableAndKey()
	if err := tx.NewRaw(`SELECT s.endpoint,b.binding_provider_key AS current_key`+publishedMBFrom+publishedMembership+`
		AND d.release_id=? LIMIT 1`,
		sourceID, configurationIdentity, table, key, delta.ListMBID, delta.Kind, delta.ListMBID, delta.Kind, delta.ListMBID, releaseID).Scan(ctx, &scope); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PublishedAlbum{}, ErrIncomingMatchConflict
		}
		return PublishedAlbum{}, fmt.Errorf("read published album membership: %w", err)
	}
	album, err := readPublishedCurrent(ctx, tx, releaseID)
	if err != nil {
		return PublishedAlbum{}, err
	}
	album.CurrentKey = scope.CurrentKey
	keys := append([]string{album.CurrentKey}, delta.Keys...)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	if err := ensurePublishedRecordings(ctx, tx, sourceID, configurationIdentity, keys); err != nil {
		return PublishedAlbum{}, err
	}
	// M19 proves list readiness with release-only data. Scoring needs the
	// actual position overrides, embedded credits and accepted recordings.
	album.Snapshot, err = readCanonicalMatchingProjection(ctx, tx, scope.Endpoint, configurationIdentity, keys, nil, true, false)
	if err != nil {
		return PublishedAlbum{}, err
	}
	if album.Snapshot.CanonicalDependencies == nil || album.Snapshot.Source.ID != sourceID || len(album.Snapshot.Releases) != len(keys) {
		return PublishedAlbum{}, ErrIncomingMatchConflict
	}
	return album, nil
}

func readPublishedCurrent(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) (PublishedAlbum, error) {
	return readPublishedInputs(ctx, tx, releaseID, true)
}

// Automatic comparison requires complete evidence and locks its inputs.
// Manual suggestions use the transaction snapshot and skip missing evidence.
func readPublishedInputs(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, automatic bool) (PublishedAlbum, error) {
	var rows []struct {
		PositionID uuid.UUID
		Generation uuid.UUID
		Source     domain.MediaVariantID `bun:"source_sha256"`
	}
	if err := tx.NewRaw(`SELECT t.position_id,t.generation,t.source_sha256
		FROM release_track r JOIN track_publication t ON t.position_id=r.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
		WHERE r.release_id=? ORDER BY r.medium,r.position,r.id`, releaseID).Scan(ctx, &rows); err != nil {
		return PublishedAlbum{}, fmt.Errorf("read published album positions: %w", err)
	}
	if automatic && len(rows) == 0 {
		return PublishedAlbum{}, ErrIncomingMatchConflict
	}
	album := PublishedAlbum{
		Positions:   make(map[uuid.UUID]domain.MediaVariantID, len(rows)),
		Generations: make(map[uuid.UUID]uuid.UUID, len(rows)),
		Captures:    make([]IncomingGroupingCapture, 0, len(rows)),
	}
	for _, row := range rows {
		// The rewrite reader follows CURRENT's original SHA and probe even
		// after source cleanup. It also reads saved AcoustID evidence.
		capture, err := publicationRewriteCapture(ctx, tx, row.PositionID, row.Generation, automatic)
		if err != nil {
			return PublishedAlbum{}, err
		}
		if capture == nil || capture.VariantID == nil || *capture.VariantID != row.Source {
			if automatic {
				return PublishedAlbum{}, ErrMatchingAlbumReview
			}
			continue
		}
		album.Positions[row.PositionID] = row.Source
		album.Generations[row.PositionID] = row.Generation
		album.Captures = append(album.Captures, *capture)
	}
	raw, err := readMatchingLayoutPairThreshold(ctx, tx, automatic)
	if err != nil {
		return PublishedAlbum{}, err
	}
	album.Threshold, err = parseMatchingLayoutPairThreshold(raw)
	if err != nil {
		return PublishedAlbum{}, err
	}
	return album, nil
}

const missingPublishedRecordingsSQL = `EXISTS (SELECT FROM jsonb_array_elements(e.fields->'normalized_tracks') AS t
			WHERE NOT EXISTS (SELECT FROM provider_source_entity
				WHERE provider_source_id=e.provider_source_id AND entity_kind='recording'
				AND provider_key=lower(t->>'recording_provider_key') AND content_revision>0 AND ` + storedRecordingMarkerSQL + `))`

// A cached Release may predate enrichment or have exhausted its deliveries.
// Only wake the existing cursor when idle. Live jobs and repair own the ledger.
func ensurePublishedRecordings(ctx context.Context, tx bun.Tx, source uuid.UUID, identity string, keys []string) error {
	var cards []struct {
		MBID           uuid.UUID
		Revision       int64
		Missing, Renew bool
	}
	if err := tx.NewRaw(`SELECT e.provider_key::uuid AS mbid,e.content_revision AS revision,
		`+missingPublishedRecordingsSQL+` AS missing,
		EXISTS (SELECT FROM provider_musicbrainz_enrichment
			WHERE provider_source_id=e.provider_source_id AND configuration_identity=? AND predecessor_kind='release'
			AND predecessor_mbid=e.provider_key::uuid AND content_revision=e.content_revision
			AND outstanding_deliveries='{}'::jsonb AND settled_at<=now()-? * interval '1 second') AS renew
		FROM provider_source_entity e WHERE e.provider_source_id=? AND e.entity_kind='release'
		AND e.provider_key IN (?) AND e.content_revision>0 AND `+directReleaseTracksSQL+`
		ORDER BY e.provider_key FOR SHARE OF e`, identity, musicBrainzTTLFailurePause.Seconds(), source, bun.List(keys)).Scan(ctx, &cards); err != nil {
		return err
	}
	if len(cards) != len(keys) {
		return ErrMatchingCanonicalGraphUnavailable
	}
	var pending error
	for _, card := range cards {
		if !card.Missing {
			continue
		}
		if err := recordMusicBrainzEnrichmentIntentTx(ctx, tx, source, identity, musicBrainzEnrichmentRelease, card.MBID, card.Revision, card.Renew); err != nil {
			return err
		}
		pending = ErrMatchingRecordingCardsUnavailable
	}
	return pending
}
