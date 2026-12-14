package persistence

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

// sourceResultPruning contains only results whose references the current
// transaction may remove. Callers fence the inventory owners before taking
// the affected result anchors.
type sourceResultPruning struct {
	variants, fingerprints, metadata []uuid.UUID
}

// collectScanResults compares the previous links with the exact candidate
// snapshot the caller will write, not a second read of mutable candidate rows.
func (pruning *sourceResultPruning) collectScanResults(ctx context.Context, tx bun.Tx, root SourceRoot, candidates map[string]SourceScanCandidateInput) ([]uuid.UUID, error) {
	var locations []struct {
		RelativePath   string    `bun:"relative_path"`
		SizeBytes      int64     `bun:"size_bytes"`
		Mtime          time.Time `bun:"mtime"`
		ProbeStatus    string    `bun:"probe_status"`
		MediaVariantID uuid.UUID `bun:"media_variant_id"`
	}
	if err := tx.NewRaw(`SELECT relative_path,size_bytes,mtime,probe_status,media_variant_id
		FROM source_location WHERE source_root_id=? AND media_variant_id IS NOT NULL`, root.ID).Scan(ctx, &locations); err != nil {
		return nil, fmt.Errorf("read previous scan links: %w", err)
	}
	var missing []uuid.UUID
	for _, location := range locations {
		candidate, seen := candidates[location.RelativePath]
		if !seen {
			missing = append(missing, location.MediaVariantID)
		}
		// Prepared analysis may relink even unchanged files. Otherwise match
		// insertSourceLocations' rules for retaining the previous link.
		sameStatus := candidate.ProbeStatus == location.ProbeStatus || (location.ProbeStatus == "probe_error" && candidate.ProbeStatus == "audio")
		if !seen || root.Stale() || candidate.PreparedAnalysis != nil || !sameStatus ||
			!fileversion.Same(candidate.SizeBytes, candidate.Mtime, location.SizeBytes, location.Mtime) {
			pruning.variants = append(pruning.variants, location.MediaVariantID)
		}
	}
	return missing, nil
}

func (pruning *sourceResultPruning) collectPreparedScanWorkResults(ctx context.Context, tx bun.Tx, rootID uuid.UUID, paths []string) error {
	var works []struct {
		ID      uuid.UUID  `bun:"id"`
		Variant *uuid.UUID `bun:"media_variant_id"`
	}
	if err := tx.NewRaw(`SELECT work.id, identity.media_variant_id FROM source_location location
		JOIN source_analysis_work work ON work.current_location_id=location.id AND work.location_id=location.id
		LEFT JOIN source_work_variant_identity identity ON identity.work_id=work.id
		WHERE location.source_root_id=? AND location.relative_path IN (?)`, rootID, bun.List(paths)).Scan(ctx, &works); err != nil {
		return fmt.Errorf("read work overwritten by prepared scan: %w", err)
	}
	workIDs := make([]uuid.UUID, 0, len(works))
	for _, work := range works {
		workIDs = append(workIDs, work.ID)
		if work.Variant != nil {
			pruning.variants = append(pruning.variants, *work.Variant)
		}
	}
	return pruning.collectWorkResults(ctx, tx, workIDs)
}

func (pruning *sourceResultPruning) collectWorkResults(ctx context.Context, tx bun.Tx, workIDs []uuid.UUID) error {
	if len(workIDs) == 0 {
		return nil
	}
	var selected []struct {
		SHA         *uuid.UUID `bun:"success_sha_variant_id"`
		Probe       *uuid.UUID `bun:"success_probe_variant_id"`
		Fingerprint *uuid.UUID `bun:"success_fingerprint_result_id"`
		Metadata    *uuid.UUID `bun:"success_metadata_result_id"`
	}
	if err := tx.NewRaw(`SELECT success_sha_variant_id, success_probe_variant_id,
		success_fingerprint_result_id, success_metadata_result_id
		FROM source_analysis_step WHERE work_id IN (?)
		AND (success_sha_variant_id IS NOT NULL OR success_probe_variant_id IS NOT NULL
			OR success_fingerprint_result_id IS NOT NULL OR success_metadata_result_id IS NOT NULL)`,
		bun.List(workIDs)).Scan(ctx, &selected); err != nil {
		return fmt.Errorf("collect analysis work results for pruning: %w", err)
	}
	for _, step := range selected {
		if step.SHA != nil {
			pruning.variants = append(pruning.variants, *step.SHA)
		}
		if step.Probe != nil {
			pruning.variants = append(pruning.variants, *step.Probe)
		}
		if step.Fingerprint != nil {
			pruning.fingerprints = append(pruning.fingerprints, *step.Fingerprint)
		}
		if step.Metadata != nil {
			pruning.metadata = append(pruning.metadata, *step.Metadata)
		}
	}
	return nil
}

// deleteUnlocatedTrackSources removes associations only for variants whose
// locations are being removed. Capture metadata references dropped with them.
func (pruning *sourceResultPruning) deleteUnlocatedTrackSources(ctx context.Context, tx bun.Tx, variantIDs []uuid.UUID) error {
	if err := lockSourcePruningVariants(ctx, tx, variantIDs); err != nil {
		return err
	}
	for batch := range sourcePruningBatches(variantIDs) {
		if _, err := pruning.deleteTrackSources(ctx, tx, `DELETE FROM track_source association
			WHERE association.media_variant_id IN (?)
			AND NOT EXISTS (
				SELECT 1 FROM source_location location WHERE location.media_variant_id = association.media_variant_id
			)`, bun.List(batch)); err != nil {
			return fmt.Errorf("delete track sources without locations: %w", err)
		}
	}
	return nil
}

func lockSourcePruningVariants(ctx context.Context, tx bun.Tx, variantIDs []uuid.UUID) error {
	if len(variantIDs) == 0 {
		return nil
	}
	// Match the order used by matching readers and digest-aware publishers.
	if _, err := tx.NewRaw(`SELECT id FROM media_variant WHERE id=ANY(?::uuid[])
		ORDER BY source_sha256 NULLS LAST,id FOR UPDATE`, uuidArray(variantIDs)).Exec(ctx); err != nil {
		return fmt.Errorf("lock affected media variants for source pruning: %w", err)
	}
	return nil
}

// deleteTrackSources captures the metadata references actually removed by a
// caller's DELETE. An association can outlive the work that originally
// selected its metadata. Source inventory callers separately decide whether
// to prune variants; unlinking a library association isn't inventory pruning.
func (pruning *sourceResultPruning) deleteTrackSources(ctx context.Context, tx bun.Tx, statement string, args ...any) (int, error) {
	var removed []struct {
		Metadata *uuid.UUID `bun:"source_metadata_result_id"`
	}
	if err := trackSourceWrite(tx, statement, args...).Scan(ctx, &removed); err != nil {
		return 0, err
	}
	for _, row := range removed {
		if row.Metadata != nil {
			pruning.metadata = append(pruning.metadata, *row.Metadata)
		}
	}
	return len(removed), nil
}

func (pruning *sourceResultPruning) deleteOrphans(ctx context.Context, tx bun.Tx) error {
	for _, result := range []struct {
		table, references string
		ids               []uuid.UUID
		mutation          artistSearchMutation
	}{
		{"media_variant", `
			AND NOT EXISTS (SELECT 1 FROM source_location l WHERE l.media_variant_id = result.id)
			AND NOT EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.success_sha_variant_id = result.id OR s.success_probe_variant_id = result.id)
			AND NOT EXISTS (SELECT 1 FROM source_work_variant_identity i WHERE i.media_variant_id = result.id)
			AND NOT EXISTS (SELECT 1 FROM media_probe_cache c WHERE c.result_id = result.id)
			AND NOT EXISTS (SELECT 1 FROM track_source t WHERE t.media_variant_id = result.id)
			AND NOT EXISTS (SELECT 1 FROM publication_source_hold h WHERE h.media_variant_id = result.id)
			AND NOT EXISTS (SELECT 1 FROM source_cleanup_completion c WHERE c.media_variant_id = result.id)`, pruning.variants, artistSearchVariantMutation},
		{"media_fingerprint_result", `
			AND NOT EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.success_fingerprint_result_id = result.id)`, pruning.fingerprints, artistSearchFingerprintMutation},
		{"media_metadata_result", `
			AND NOT EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.success_metadata_result_id = result.id)
			AND NOT EXISTS (SELECT 1 FROM track_source t WHERE t.source_metadata_result_id = result.id)`, pruning.metadata, artistSearchMetadataMutation},
	} {
		for batch := range sourcePruningBatches(result.ids) {
			// A separate statement takes the FK anchor before DELETE takes its
			// READ COMMITTED snapshot. If a concurrent reference writer committed
			// while we waited, the new snapshot sees its reference. Active work
			// holds refer to results through steps, which are always checked.
			if _, err := tx.NewRaw(`SELECT id FROM `+result.table+`
				WHERE id IN (?) AND source_sha256 IS NULL ORDER BY id FOR UPDATE`, bun.List(batch)).Exec(ctx); err != nil {
				return fmt.Errorf("lock %s rows for pruning: %w", result.table, err)
			}
			if _, err := artistSearchWrite(tx, result.mutation, `DELETE FROM `+result.table+` AS result
				WHERE result.id IN (?) AND result.source_sha256 IS NULL`+result.references, bun.List(batch)).Exec(ctx); err != nil {
				return fmt.Errorf("delete orphaned %s rows: %w", result.table, err)
			}
		}
	}
	return nil
}

func sourcePruningBatches(ids []uuid.UUID) iter.Seq[[]uuid.UUID] {
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	// Cap the SQL list size without splitting the caller's transaction.
	return slices.Chunk(slices.Compact(ids), 512)
}
