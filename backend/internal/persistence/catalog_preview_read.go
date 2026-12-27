package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// Compare the admitted decision (including disabled catalogs) with a new
// ranking. Only the coverage check applies individual position pins.
const catalogPreviewSQL = `WITH published AS (
	SELECT a.id, p.epoch, ` + albumSnapshotTokenSQL + `,
		bool_or(` + matchingManualMetadataSQL + `) AS manual
	` + albumSnapshotFromSQL + `
	GROUP BY a.id,p.epoch
)
SELECT album.id AS release_id, published.token, published.epoch,
	(` + activeAlbumReviewSQL + `) AS review,
	(COALESCE(saved.pinned,false) OR published.manual OR EXISTS (` + matchingManualSourcesSQL + `)) AS fixed,
	saved.provider_release_id AS current_id, provider.code AS current_code, previous.title AS current_title,
	best.provider_release_id AS candidate_id, best.code AS candidate_code, candidate.title AS candidate_title,
	CASE WHEN entity.field_evidence->'title' IS NOT NULL THEN entity.fields->>'title' END AS accepted_title,
	CASE WHEN entity.field_evidence->'disambiguation' IS NOT NULL THEN entity.fields->>'disambiguation' END AS disambiguation,
	coverage.total, coverage.covered, coverage.pinned_positions
FROM published JOIN local_release album ON album.id=published.id
LEFT JOIN metadata_edition saved ON saved.release_id=album.id AND saved.position_id IS NULL
LEFT JOIN provider ON provider.id=saved.provider_id
LEFT JOIN provider_release previous ON previous.id=saved.provider_release_id
LEFT JOIN LATERAL (` + metadataEditionSQL + `) best ON true
LEFT JOIN provider_release candidate ON candidate.id=best.provider_release_id
LEFT JOIN provider_source_entity entity ON entity.provider_source_id=? AND entity.entity_kind='release'
	AND entity.provider_key=CASE WHEN best.code='musicbrainz' THEN candidate.provider_key
		WHEN provider.code='musicbrainz' THEN previous.provider_key END
CROSS JOIN LATERAL (` + albumCoverageSQL + `) coverage
ORDER BY album.id`

func (repository *SetupManagerRepository) PreviewCatalogPriorities(ctx context.Context) (CatalogPriorityPreview, error) {
	var preview CatalogPriorityPreview
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		preview, err = readCatalogPriorityPreview(ctx, tx)
		return err
	})
	if err != nil {
		return CatalogPriorityPreview{}, fmt.Errorf("preview catalog priorities: %w", err)
	}
	return preview, nil
}

func readCatalogPriorityPreview(ctx context.Context, tx bun.Tx) (CatalogPriorityPreview, error) {
	var preview CatalogPriorityPreview
	policies, err := readCatalogPolicies(ctx, tx)
	if err != nil {
		return CatalogPriorityPreview{}, err
	}
	source, available, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return CatalogPriorityPreview{}, err
	}
	rows, err := readCatalogPriorityRows(ctx, tx, source.ID)
	if err != nil {
		return CatalogPriorityPreview{}, err
	}

	// Ordered rows include the private CURRENT revision, never returned as album data.
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	if err := encoder.Encode([]any{policies, source.ID, rows}); err != nil {
		return CatalogPriorityPreview{}, err
	}
	if available {
		// Bound the amount of release and credit data held in memory at once.
		for batch := range slices.Chunk(rows, 100) {
			ids := make([]uuid.UUID, len(batch))
			for i := range batch {
				ids[i] = batch[i].ReleaseID
			}
			revisions, err := albumProjectionRevisions(ctx, tx, source, ids)
			if err != nil {
				return CatalogPriorityPreview{}, err
			}
			if err := encoder.Encode(revisions); err != nil {
				return CatalogPriorityPreview{}, err
			}
		}
	}
	preview.Token = hex.EncodeToString(hash.Sum(nil))
	preview.Albums = make([]CatalogPriorityAlbum, len(rows))
	for i, row := range rows {
		if row.AcceptedTitle != "" {
			title := domain.ReleaseTitle(row.AcceptedTitle, row.Disambiguation)
			if row.CurrentCode == "musicbrainz" {
				row.CurrentTitle = title
			}
			if row.CandidateCode == "musicbrainz" {
				row.CandidateTitle = title
			}
		}
		preview.Albums[i] = row.album()
	}
	return preview, nil
}

func readCatalogPriorityRows(ctx context.Context, tx bun.Tx, sourceID uuid.UUID) ([]catalogPreviewRow, error) {
	album := bun.Ident("album.id")
	var rows []catalogPreviewRow
	if err := tx.NewRaw(catalogPreviewSQL, localProviderID, album, album, uuid.Nil, false, album, sourceID,
		bun.Ident("best.provider_release_id"), album).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}
