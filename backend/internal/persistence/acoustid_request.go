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
	"github.com/uptrace/bun"
)

// AcoustIDLookupRequestIdentity is the exact request identity persisted by
// durable lookup admission. Keep its JSON field names/order stable.
type AcoustIDLookupRequestIdentity struct {
	WorkID                  uuid.UUID `json:"work_id"`
	FingerprintRowID        uuid.UUID `json:"fingerprint_row_id"`
	WinningResultID         uuid.UUID `json:"winning_result_id"`
	WinnerFingerprint       string    `json:"winner_fingerprint"`
	AlgorithmNamespace      string    `json:"algorithm_namespace"`
	AlgorithmID             int       `json:"algorithm_id"`
	FPCalcVersion           string    `json:"fpcalc_version"`
	ParserContractVersion   int       `json:"parser_contract_version"`
	SavedReportedDuration   float64   `json:"saved_reported_duration"`
	SHA256                  string    `json:"sha256,omitempty"`
	ImmutableMemberIdentity string    `json:"immutable_member_identity,omitempty"`
}

func AcoustIDRequestCacheKey(identity AcoustIDLookupRequestIdentity) (string, error) {
	if identity.WorkID == uuid.Nil || identity.FingerprintRowID == uuid.Nil || identity.WinningResultID == uuid.Nil || identity.WinnerFingerprint == "" || identity.AlgorithmNamespace == "" || identity.AlgorithmID < 0 || identity.FPCalcVersion == "" || identity.ParserContractVersion < 1 || identity.SavedReportedDuration <= 0 {
		return "", fmt.Errorf("AcoustID request identity is incomplete")
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encode AcoustID request identity: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return "acoustid-lookup-v1:" + hex.EncodeToString(digest[:]), nil
}

func readAcoustIDLookupIdentity(ctx context.Context, tx bun.Tx, workID uuid.UUID) (AcoustIDLookupRequestIdentity, error) {
	identity := AcoustIDLookupRequestIdentity{WorkID: workID, ImmutableMemberIdentity: workID.String()}
	var digest []byte
	err := tx.NewRaw(`SELECT f.id, f.winning_result_id, f.fingerprint, f.algorithm_namespace, f.algorithm_id,
			f.fpcalc_version, f.parser_contract_version, f.reported_duration, COALESCE(NULLIF(f.source_sha256, ''::bytea), v.source_sha256)
			FROM source_analysis_work w
			JOIN source_root r ON r.id=w.source_root_id AND r.inventory_path=r.configured_path
			JOIN source_location l ON l.id=w.current_location_id AND l.id=w.location_id AND l.source_root_id=r.id
			JOIN source_analysis_step s ON s.work_id=w.id AND s.step='fingerprint' AND s.state='succeeded'
			JOIN media_fingerprint_result f ON f.id=s.success_fingerprint_result_id
			LEFT JOIN source_analysis_step sha ON sha.work_id=w.id AND sha.step='sha256' AND sha.state='succeeded'
			LEFT JOIN media_variant v ON v.id=sha.success_sha_variant_id
			WHERE w.id=? AND w.invalidated_at IS NULL AND w.configured_path=r.configured_path AND w.inventory_path=r.inventory_path
			AND w.relative_path=l.relative_path AND w.size_bytes=l.size_bytes AND w.mtime=l.mtime`,
		workID).Scan(ctx, &identity.FingerprintRowID, &identity.WinningResultID,
		&identity.WinnerFingerprint, &identity.AlgorithmNamespace, &identity.AlgorithmID, &identity.FPCalcVersion,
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
func (repository *ProviderCacheRepository) ReadCurrentAcoustIDLookup(ctx context.Context, workID, sourceID uuid.UUID, fence ProviderDeliveryFence) (AcoustIDLookupExecution, error) {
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
		if err := tx.NewRaw(`SELECT config.setting_value FROM app_setting config
			JOIN provider_source p ON p.id=? AND p.configuration_identity=?
			WHERE config.setting_name='internal_acoustid_config_identity' AND config.setting_value <> ''`,
			sourceID, acoustIDSourceIdentity).Scan(ctx, &execution.Revision); err != nil {
			return fmt.Errorf("read current AcoustID configuration: %w", err)
		}
		result, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET provider_cache_key=?, provider_configuration_identity=?
			WHERE id=? AND kind='provider_acoustid_lookup' AND state='running' AND attempt=? AND river_job_id=?
			AND provider_execution_epoch=? AND provider_source_id=? AND input_snapshot->>'work_id'=?`),
			execution.CacheKey, execution.Revision, fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, sourceID, workID.String())
		if err != nil {
			return err
		}
		if updated, err := result.RowsAffected(); err != nil || updated != 1 {
			return fmt.Errorf("bind current AcoustID lookup input: delivery is no longer current")
		}
		return tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_response_cache WHERE provider_source_id=? AND cache_key=? AND payload IS NOT NULL)`,
			sourceID, execution.CacheKey).Scan(ctx, &execution.Cached)
	})
	return execution, err
}

func AcoustIDRequestIdentityForCapture(capture IncomingGroupingCapture) (AcoustIDLookupRequestIdentity, error) {
	if capture.FingerprintResultID == nil || capture.FingerprintWinner == nil || capture.Fingerprint == nil || capture.FingerprintAlgorithmNamespace == nil || capture.FingerprintAlgorithmID == nil || capture.FingerprintVersion == nil || capture.FingerprintParserVersion == nil || capture.FingerprintDuration == nil {
		return AcoustIDLookupRequestIdentity{}, fmt.Errorf("captured AcoustID fingerprint provenance is incomplete")
	}
	identity := AcoustIDLookupRequestIdentity{
		WorkID: capture.WorkID, FingerprintRowID: *capture.FingerprintResultID,
		WinningResultID: *capture.FingerprintWinner, WinnerFingerprint: *capture.Fingerprint,
		AlgorithmNamespace: *capture.FingerprintAlgorithmNamespace, AlgorithmID: int(*capture.FingerprintAlgorithmID),
		FPCalcVersion: *capture.FingerprintVersion, ParserContractVersion: *capture.FingerprintParserVersion,
		SavedReportedDuration: *capture.FingerprintDuration, ImmutableMemberIdentity: capture.WorkID.String(),
	}
	if len(capture.SourceSHA256) != 0 {
		identity.SHA256 = hex.EncodeToString(capture.SourceSHA256)
	}
	return identity, nil
}

func acoustIDRequestCacheKey(capture IncomingGroupingCapture) (string, error) {
	identity, err := AcoustIDRequestIdentityForCapture(capture)
	if err != nil {
		return "", err
	}
	return AcoustIDRequestCacheKey(identity)
}

func AcoustIDRequestCacheKeyForCapture(capture IncomingGroupingCapture) (string, error) {
	return acoustIDRequestCacheKey(capture)
}

func sameAcoustIDFingerprintIdentity(left, right IncomingGroupingCapture) bool {
	return left.FingerprintResultID != nil && right.FingerprintResultID != nil && *left.FingerprintResultID == *right.FingerprintResultID &&
		left.FingerprintWinner != nil && right.FingerprintWinner != nil && *left.FingerprintWinner == *right.FingerprintWinner &&
		left.Fingerprint != nil && right.Fingerprint != nil && *left.Fingerprint == *right.Fingerprint &&
		left.FingerprintDuration != nil && right.FingerprintDuration != nil && *left.FingerprintDuration == *right.FingerprintDuration &&
		left.FingerprintVersion != nil && right.FingerprintVersion != nil && *left.FingerprintVersion == *right.FingerprintVersion &&
		left.FingerprintAlgorithmNamespace != nil && right.FingerprintAlgorithmNamespace != nil && *left.FingerprintAlgorithmNamespace == *right.FingerprintAlgorithmNamespace &&
		left.FingerprintAlgorithmID != nil && right.FingerprintAlgorithmID != nil && *left.FingerprintAlgorithmID == *right.FingerprintAlgorithmID &&
		left.FingerprintParserVersion != nil && right.FingerprintParserVersion != nil && *left.FingerprintParserVersion == *right.FingerprintParserVersion &&
		string(left.SourceSHA256) == string(right.SourceSHA256)
}

func SameAcoustIDFingerprintIdentity(left, right IncomingGroupingCapture) bool {
	return sameAcoustIDFingerprintIdentity(left, right)
}
