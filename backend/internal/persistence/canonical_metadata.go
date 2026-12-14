package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// upsertCanonicalMetadataResult keeps one current metadata row per SHA. The
// latest observation wins after cover observations are prioritized, with the
// winning capture UUID as a stable tie-breaker. Winning capture facts move as
// one unit; metadata from separate observations is never mixed.
func upsertCanonicalMetadataResult(ctx context.Context, tx bun.IDB, digest []byte, candidate SourceMetadataResult) (*SourceMetadataResult, error) {
	if len(digest) != 32 || candidate.ID == uuid.Nil {
		return nil, fmt.Errorf("upsert canonical source metadata: valid digest and candidate identity are required")
	}
	// Use the same digest row as SHA promotion and fingerprint arbitration.
	// It also protects the first insertion, when no metadata row exists yet.
	if err := tx.NewRaw(`SELECT id FROM media_variant WHERE source_sha256=? FOR NO KEY UPDATE`, digest).Scan(ctx, new(uuid.UUID)); err != nil {
		return nil, fmt.Errorf("upsert canonical source metadata: lock source digest: %w", err)
	}
	var candidateDigest []byte
	var candidateExists bool
	if err := tx.NewRaw(`SELECT source_sha256 FROM media_metadata_result WHERE id=? FOR UPDATE`, candidate.ID).Scan(ctx, &candidateDigest); err == nil {
		candidateExists = true
	} else if err != sql.ErrNoRows {
		return nil, fmt.Errorf("upsert canonical source metadata: lock candidate: %w", err)
	}
	if len(candidateDigest) != 0 && string(candidateDigest) != string(digest) {
		return nil, fmt.Errorf("upsert canonical source metadata: candidate belongs to another SHA identity")
	}

	canonical := new(SourceMetadataResult)
	if err := tx.NewRaw(`SELECT * FROM media_metadata_result WHERE source_sha256=? FOR UPDATE`, digest).Scan(ctx, canonical); err != nil {
		if err != sql.ErrNoRows {
			return nil, fmt.Errorf("upsert canonical source metadata: lock canonical row: %w", err)
		}
		if candidateExists && len(candidateDigest) == 0 {
			if _, err := artistSearchWrite(tx, artistSearchMetadataMutation, `UPDATE media_metadata_result SET source_sha256=?,winning_result_id=? WHERE id=? AND source_sha256 IS NULL`, digest, candidate.WinningResultID, candidate.ID).Exec(ctx); err != nil {
				return nil, fmt.Errorf("upsert canonical source metadata: promote candidate: %w", err)
			}
			candidate.SourceSHA256 = append([]byte(nil), digest...)
			return &candidate, nil
		}
		candidate.SourceSHA256 = append([]byte(nil), digest...)
		if _, err := tx.NewInsert().Model(&candidate).Exec(ctx); err != nil {
			return nil, fmt.Errorf("upsert canonical source metadata: insert canonical row: %w", err)
		}
		return &candidate, nil
	}

	candidateWins := candidate.ID != canonical.ID && metadataCandidateWins(candidate, *canonical)
	if candidateWins {
		// A new observation of the same original text must not recreate a
		// correction the user explicitly declined. Do not transfer any decision
		// when the underlying evidence differs.
		if err := updateIncomingMetadataResult(ctx, tx, `UPDATE media_metadata_result SET observed_tags=?,provenance=?,
			tag_encoding=CASE WHEN observed_tags=?::jsonb AND jsonb_exists(tag_encoding, 'user_revision')
				AND NOT COALESCE(jsonb_exists(?::jsonb, 'user_revision'),false) THEN tag_encoding ELSE ?::jsonb END,
			cover_observed=?,cover_error=?,cover_data=?,cover_mime=?,cover_sha256=?,cover_size_bytes=?,
			properties=?,observed_at=?,winning_result_id=?,applied_operation_id=? WHERE id=?`,
			candidate.ObservedTags, candidate.Provenance, candidate.ObservedTags,
			nullableJSON(candidate.TagEncoding), nullableJSON(candidate.TagEncoding),
			candidate.CoverObserved, candidate.CoverError, nullableBytes(candidate.CoverData), candidate.CoverMIME,
			nullableBytes(candidate.CoverSHA256), candidate.CoverSizeBytes, nullableJSON(candidate.Properties),
			candidate.ObservedAt, candidate.WinningResultID, candidate.AppliedOperationID, canonical.ID); err != nil {
			return nil, fmt.Errorf("upsert canonical source metadata: update winning capture: %w", err)
		}
	}
	if candidateExists && candidate.ID != canonical.ID {
		// Arbitration discards the losing capture, but a digestless capture can
		// hold the only explicit tag correction for identical raw tags. Carry
		// that report before references move and the row is deleted. An explicit
		// report already on the canonical observation wins; reports are never
		// merged, and observed metadata is not mixed.
		if !candidateWins && len(candidateDigest) == 0 {
			if err := updateIncomingMetadataResult(ctx, tx, `UPDATE media_metadata_result dst SET tag_encoding=src.tag_encoding
				FROM media_metadata_result src WHERE dst.id=? AND src.id=?
					AND dst.observed_tags=src.observed_tags
					AND NOT COALESCE(jsonb_exists(dst.tag_encoding, 'user_revision'), false)
					AND jsonb_exists(src.tag_encoding, 'user_revision')`,
				canonical.ID, candidate.ID); err != nil {
				return nil, fmt.Errorf("upsert canonical source metadata: carry losing tag correction: %w", err)
			}
		}
		if _, err := artistSearchWrite(tx, artistSearchWorkChildMutation, `UPDATE source_analysis_step SET success_metadata_result_id=? WHERE success_metadata_result_id=?`, canonical.ID, candidate.ID).Exec(ctx); err != nil {
			return nil, fmt.Errorf("upsert canonical source metadata: move selected references: %w", err)
		}
		if _, err := trackSourceWrite(tx, `UPDATE track_source SET source_metadata_result_id=? WHERE source_metadata_result_id=?`, canonical.ID, candidate.ID).Exec(ctx); err != nil {
			return nil, fmt.Errorf("upsert canonical source metadata: move track source references: %w", err)
		}
		if err := deleteUnreferencedSourceMetadataResult(ctx, tx, candidate.ID); err != nil {
			return nil, fmt.Errorf("upsert canonical source metadata: remove losing candidate: %w", err)
		}
	}
	canonicalID := canonical.ID
	canonical = new(SourceMetadataResult)
	if err := tx.NewRaw(`SELECT * FROM media_metadata_result WHERE id=?`, canonicalID).Scan(ctx, canonical); err != nil {
		return nil, fmt.Errorf("upsert canonical source metadata: read canonical row: %w", err)
	}
	return canonical, nil
}

func metadataCandidateWins(candidate, current SourceMetadataResult) bool {
	if candidate.CoverObserved != current.CoverObserved {
		return candidate.CoverObserved
	}
	candidateAt := candidate.ObservedAt.UTC().Truncate(time.Microsecond)
	currentAt := current.ObservedAt.UTC().Truncate(time.Microsecond)
	if candidateAt.Equal(currentAt) {
		return candidate.WinningResultID.String() > current.WinningResultID.String()
	}
	return candidateAt.After(currentAt)
}

func deleteUnreferencedSourceMetadataResult(ctx context.Context, tx bun.IDB, resultID uuid.UUID) error {
	if resultID == uuid.Nil {
		return nil
	}
	if _, err := artistSearchWrite(tx, artistSearchMetadataMutation, `DELETE FROM media_metadata_result result WHERE result.id=? AND result.source_sha256 IS NULL
		AND NOT EXISTS (SELECT 1 FROM source_analysis_step step WHERE step.success_metadata_result_id=result.id)
		AND NOT EXISTS (SELECT 1 FROM track_source source WHERE source.source_metadata_result_id=result.id)`, resultID).Exec(ctx); err != nil {
		return fmt.Errorf("delete unreferenced source metadata result: %w", err)
	}
	return nil
}
