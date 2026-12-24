package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// LookupSourceProbe returns original immutable provenance without accessing tools.
func (repository *SourceInventoryRepository) LookupSourceProbe(ctx context.Context, digest domain.MediaVariantID, version string, policy int) (*MediaProbeResult, bool, error) {
	var cachedVersion string
	err := repository.db.NewRaw(`SELECT ffprobe_version FROM media_probe_cache
		WHERE source_sha256=? AND ffprobe_version_sha256=sha256(convert_to(?, 'UTF8')) AND analysis_policy_version=?`, digest[:], version, policy).Scan(ctx, &cachedVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lookup source probe cache banner: %w", err)
	}
	if cachedVersion != version {
		return nil, false, fmt.Errorf("lookup source probe cache: ffprobe version banner digest collision")
	}

	result := new(MediaProbeResult)
	err = repository.db.NewRaw(`SELECT result.* FROM media_probe_cache cache
		JOIN media_probe_result result ON result.id=cache.result_id AND result.source_sha256=cache.source_sha256
			AND result.ffprobe_version=cache.ffprobe_version AND result.analysis_policy_version=cache.analysis_policy_version
		WHERE cache.source_sha256=? AND cache.ffprobe_version_sha256=sha256(convert_to(?, 'UTF8')) AND cache.ffprobe_version=? AND cache.analysis_policy_version=?
		AND result.ffprobe_json IS NOT NULL AND result.inspected_at IS NOT NULL`, digest[:], version, version, policy).Scan(ctx, result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lookup source probe cache: %w", err)
	}
	return result, true, nil
}

// LookupSourceFingerprint returns the current successful result for a content digest.
func (repository *SourceInventoryRepository) LookupSourceFingerprint(ctx context.Context, digest domain.MediaVariantID) (*SourceFingerprintResult, bool, error) {
	result := new(SourceFingerprintResult)
	err := repository.db.NewRaw(`SELECT * FROM media_fingerprint_result WHERE source_sha256=?`, digest[:]).Scan(ctx, result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lookup source fingerprint cache: %w", err)
	}
	return result, true, nil
}
