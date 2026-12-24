package persistence

import (
	"context"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// readLibrarySourceLocations loads the linked locations of variantIDs from the
// caller's read-only snapshot. Only variants in observationVariantIDs receive
// the fresh successful-probe observation of the current analysis work item that
// binds the exact inventory location; every other location keeps an empty
// Observation. Ordering is stable (root, path, location) so callers pick the
// same copy first and a new run can never reorder an existing result.
//
// The observation join deliberately does not require an available root: an
// offline root keeps its stored analysis. A canonical identity variant is not a
// substitute for success_probe_result_id, and a publication is never used.
func readLibrarySourceLocations(ctx context.Context, tx bun.IDB, variantIDs, observationVariantIDs []domain.MediaVariantID) (map[domain.MediaVariantID][]LibrarySourceLocationDetail, error) {
	result := make(map[domain.MediaVariantID][]LibrarySourceLocationDetail)
	if len(variantIDs) == 0 {
		return result, nil
	}
	var locations []struct {
		MediaVariantID domain.MediaVariantID `bun:"media_variant_id"`
		LibrarySourceLocationDetail
	}
	if err := tx.NewRaw(`SELECT location.media_variant_id,root.id AS root_id,location.id AS location_id,
		location.relative_path,location.size_bytes,location.mtime,location.probe_status,root.status AS root_status,
		root.configured_path AS root_configured_path,root.inventory_path AS root_inventory_path,
		observation.ffprobe_json AS observation_json
		FROM source_location location JOIN source_root root ON root.id=location.source_root_id
		JOIN media_variant variant ON variant.source_sha256=location.media_variant_id
		LEFT JOIN source_analysis_work work ON work.current_location_id=location.id
			AND work.location_id=location.id AND work.invalidated_at IS NULL
			AND work.source_root_id=location.source_root_id
			AND work.relative_path=location.relative_path
			AND work.size_bytes=location.size_bytes AND work.mtime=location.mtime
			AND work.configured_path=root.configured_path AND work.inventory_path=root.inventory_path
			AND root.inventory_path=root.configured_path
			AND location.probe_status='audio'
			AND location.media_variant_id IN (?)
		LEFT JOIN source_analysis_step probe ON probe.work_id=work.id AND probe.step='probe'
			AND probe.state='succeeded' AND probe.success_probe_result_id IS NOT NULL
		LEFT JOIN media_probe_result observation ON observation.id=probe.success_probe_result_id
			AND observation.source_sha256 IS NOT DISTINCT FROM variant.source_sha256
			AND observation.size_bytes=work.size_bytes
			AND observation.analysis_policy_version IS NOT NULL
			AND observation.ffprobe_version IS NOT NULL
			AND observation.inspected_at IS NOT NULL
			AND observation.audio_stream_count IS NOT NULL
		WHERE location.media_variant_id IN (?)
		ORDER BY location.media_variant_id,root.id,location.relative_path,location.id`,
		bun.List(observationVariantIDs), bun.List(variantIDs)).Scan(ctx, &locations); err != nil {
		return nil, fmt.Errorf("read library source locations: %w", err)
	}
	for _, location := range locations {
		result[location.MediaVariantID] = append(result[location.MediaVariantID], location.LibrarySourceLocationDetail)
	}
	return result, nil
}
