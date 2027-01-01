package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// AcoustIDLookupRequestIdentity contains only stable inputs. The provider
// source scopes the cache separately. Work and result IDs fence execution.
type AcoustIDLookupRequestIdentity struct {
	WinnerFingerprint     string  `json:"winner_fingerprint"`
	AlgorithmNamespace    string  `json:"algorithm_namespace"`
	AlgorithmID           int     `json:"algorithm_id"`
	FPCalcVersion         string  `json:"fpcalc_version"`
	ParserContractVersion int     `json:"parser_contract_version"`
	SavedReportedDuration float64 `json:"saved_reported_duration"`
	SHA256                string  `json:"sha256,omitempty"`
}

func AcoustIDRequestCacheKey(identity AcoustIDLookupRequestIdentity) (string, error) {
	if identity.WinnerFingerprint == "" || identity.AlgorithmNamespace == "" || identity.AlgorithmID < 0 || identity.FPCalcVersion == "" || identity.ParserContractVersion < 1 || identity.SavedReportedDuration <= 0 {
		return "", fmt.Errorf("AcoustID request identity is incomplete")
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encode AcoustID request identity: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return "acoustid-lookup:" + hex.EncodeToString(digest[:]), nil
}

func readAcoustIDLookupIdentity(ctx context.Context, tx bun.Tx, workID uuid.UUID) (AcoustIDLookupRequestIdentity, error) {
	var identity AcoustIDLookupRequestIdentity
	var digest []byte
	err := tx.NewRaw(`SELECT f.fingerprint, f.algorithm_namespace, f.algorithm_id,
			f.fpcalc_version, f.parser_contract_version, f.reported_duration, COALESCE(NULLIF(f.source_sha256, ''::bytea), sha.success_sha_variant_id)
			FROM source_analysis_work w
			JOIN source_root r ON r.id=w.source_root_id AND r.inventory_path=r.configured_path
			JOIN source_location l ON l.id=w.current_location_id AND l.id=w.location_id AND l.source_root_id=r.id
			JOIN source_analysis_step s ON s.work_id=w.id AND s.step='fingerprint' AND s.state='succeeded'
			JOIN media_fingerprint_result f ON f.id=s.success_fingerprint_result_id
			LEFT JOIN source_analysis_step sha ON sha.work_id=w.id AND sha.step='sha256' AND sha.state='succeeded'
			WHERE w.id=? AND w.invalidated_at IS NULL AND w.configured_path=r.configured_path AND w.inventory_path=r.inventory_path
			AND w.relative_path=l.relative_path AND w.size_bytes=l.size_bytes AND w.mtime=l.mtime`,
		workID).Scan(ctx, &identity.WinnerFingerprint, &identity.AlgorithmNamespace, &identity.AlgorithmID, &identity.FPCalcVersion,
		&identity.ParserContractVersion, &identity.SavedReportedDuration, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return AcoustIDLookupRequestIdentity{}, ErrSourceAnalysisStale
	}
	if err != nil {
		return AcoustIDLookupRequestIdentity{}, fmt.Errorf("read current AcoustID lookup input: %w", err)
	}
	identity.SHA256 = hex.EncodeToString(digest)
	return identity, nil
}

type AcoustIDLookupExecution struct {
	Fingerprint      string
	ReportedDuration float64
	CacheKey         string
	Revision         string
	Cached           bool
}

// ReadCurrentAcoustIDLookup resolves the work command against one snapshot of
// the inventory, selected fingerprint, provider configuration, and cache.
// The operation's cache key is a fence for this execution, not retry input.
func (repository *ProviderCacheRepository) ReadCurrentAcoustIDLookup(ctx context.Context, workID, sourceID uuid.UUID, admittedKey string, fence ProviderDeliveryFence) (AcoustIDLookupExecution, error) {
	var execution AcoustIDLookupExecution
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		identity, err := readAcoustIDLookupIdentity(ctx, tx, workID)
		if err != nil {
			return err
		}
		execution.Fingerprint, execution.ReportedDuration = identity.WinnerFingerprint, identity.SavedReportedDuration
		execution.CacheKey, err = AcoustIDRequestCacheKey(identity)
		if err != nil {
			return err
		}
		// Every attempt is pinned when it is enqueued, including retries.
		if execution.CacheKey != admittedKey {
			return ErrSourceAnalysisStale
		}
		// Recovery can reuse an accepted payload after key deletion. The
		// revision alone never authorizes a refresh or a response write.
		if err := tx.NewRaw(`SELECT config.setting_value FROM app_setting config
			JOIN provider_source p ON p.id=? AND p.configuration_identity=?
			WHERE config.setting_name='internal_acoustid_config_identity' AND config.setting_value <> ''`,
			sourceID, acoustIDSourceIdentity).Scan(ctx, &execution.Revision); err != nil {
			return fmt.Errorf("read current AcoustID configuration: %w", err)
		}
		result, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET provider_configuration_identity=?
			WHERE id=? AND kind='provider_acoustid_lookup' AND state='running' AND attempt=? AND river_job_id=?
			AND provider_execution_epoch=? AND provider_source_id=? AND provider_cache_key=? AND input_snapshot->>'work_id'=?`),
			execution.Revision, fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, sourceID, admittedKey, workID.String())
		if err != nil {
			return err
		}
		if updated, err := result.RowsAffected(); err != nil || updated != 1 {
			return fmt.Errorf("bind current AcoustID lookup input: delivery is no longer current")
		}
		execution.Cached, err = hasAcoustIDResponse(ctx, tx, sourceID, admittedKey)
		return err
	})
	return execution, err
}

// Admission and retry hold the configuration lock. An ordinary delivery can
// still reuse an accepted answer after either credential has been removed.
func acoustIDDeliveryRevision(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, key string, refresh bool) (string, error) {
	configured, revision, err := readAcoustIDReadiness(ctx, tx)
	if err != nil {
		return "", err
	}
	if configured {
		return revision, nil
	}
	if !refresh && revision != "" {
		cached, err := hasAcoustIDResponse(ctx, tx, sourceID, key)
		if err != nil {
			return "", err
		}
		if cached {
			return revision, nil
		}
	}
	return "", errors.New("AcoustID delivery unavailable")
}

func hasAcoustIDResponse(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, key string) (bool, error) {
	var cached bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_response_cache WHERE provider_source_id=? AND cache_key=? AND payload IS NOT NULL)`,
		sourceID, key).Scan(ctx, &cached)
	return cached, err
}

func AcoustIDRequestIdentityForCapture(capture IncomingGroupingCapture) (AcoustIDLookupRequestIdentity, error) {
	variant := capture.Variant()
	var fingerprint *domain.Fingerprint
	if variant != nil {
		fingerprint = variant.Fingerprint
	} else {
		fingerprint = capture.selectedFingerprint()
	}
	if capture.FingerprintResultID == nil || capture.FingerprintWinner == nil || fingerprint == nil {
		return AcoustIDLookupRequestIdentity{}, fmt.Errorf("captured AcoustID fingerprint provenance is incomplete")
	}
	identity := AcoustIDLookupRequestIdentity{
		WinnerFingerprint: fingerprint.Value, AlgorithmNamespace: fingerprint.AlgorithmNamespace,
		AlgorithmID: int(fingerprint.AlgorithmID), FPCalcVersion: fingerprint.FPCalcVersion,
		ParserContractVersion: fingerprint.ParserContractVersion, SavedReportedDuration: fingerprint.ReportedDuration,
	}
	if variant != nil {
		identity.SHA256 = variant.ID.String()
	}
	return identity, nil
}

func AcoustIDRequestCacheKeyForCapture(capture IncomingGroupingCapture) (string, error) {
	identity, err := AcoustIDRequestIdentityForCapture(capture)
	if err != nil {
		return "", err
	}
	return AcoustIDRequestCacheKey(identity)
}

func SameAcoustIDFingerprintIdentity(left, right IncomingGroupingCapture) bool {
	a, err := AcoustIDRequestIdentityForCapture(left)
	if err != nil {
		return false
	}
	b, err := AcoustIDRequestIdentityForCapture(right)
	return err == nil && a == b
}
