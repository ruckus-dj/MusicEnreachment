package persistence

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// MediaProbeResult records one observation. Several observations may share a digest.
type MediaProbeResult struct {
	bun.BaseModel         `bun:"table:media_probe_result"`
	ID                    uuid.UUID       `bun:"id,pk,type:uuid"`
	SizeBytes             int64           `bun:"size_bytes"`
	SourceSHA256          []byte          `bun:"source_sha256,nullzero"`
	AnalysisPolicyVersion *int            `bun:"analysis_policy_version,nullzero"`
	FFProbeVersion        *string         `bun:"ffprobe_version,nullzero"`
	FFProbeJSON           json.RawMessage `bun:"ffprobe_json,type:jsonb,nullzero"`
	ObservedTags          json.RawMessage `bun:"observed_tags,type:jsonb,nullzero"`
	InspectedAt           *time.Time      `bun:"inspected_at,nullzero"`
	AppliedOperationID    *uuid.UUID      `bun:"applied_operation_id,type:uuid,nullzero"`
	AudioStreamCount      *int            `bun:"audio_stream_count,nullzero"`
	CreatedAt             time.Time       `bun:"created_at,nullzero"`
}

// SourceMediaVariant stores the content identity independently of its observations.
type SourceMediaVariant struct {
	bun.BaseModel `bun:"table:media_variant"`

	ID        domain.MediaVariantID `bun:"source_sha256,pk,type:bytea"`
	SizeBytes int64                 `bun:"size_bytes"`

	SHA256CalculatedAt       *time.Time `bun:"sha256_calculated_at,nullzero"`
	SHA256Algorithm          *string    `bun:"sha256_algorithm,nullzero"`
	SHA256AppliedOperationID *uuid.UUID `bun:"sha256_applied_operation_id,type:uuid,nullzero"`
	CreatedAt                time.Time  `bun:"created_at,nullzero"`
}

type SourceFingerprintResult struct {
	bun.BaseModel         `bun:"table:media_fingerprint_result"`
	ID                    uuid.UUID `bun:"id,pk,type:uuid"`
	SourceSHA256          []byte    `bun:"source_sha256,nullzero"`
	WinningResultID       uuid.UUID `bun:"winning_result_id,type:uuid"`
	FPCalcVersion         string    `bun:"fpcalc_version"`
	VersionBanner         string    `bun:"version_banner"`
	AlgorithmNamespace    string    `bun:"algorithm_namespace"`
	AlgorithmID           int16     `bun:"algorithm_id"`
	Fingerprint           string    `bun:"fingerprint"`
	ReportedDuration      float64   `bun:"reported_duration"`
	CalculatedAt          time.Time `bun:"calculated_at"`
	AppliedOperationID    uuid.UUID `bun:"applied_operation_id,type:uuid"`
	ParserContractVersion int       `bun:"parser_contract_version"`
}

// SourceMetadataResult stores one successful metadata capture. Digest-less
// results remain attached to their selected work step until SHA is available;
// digest-bearing rows are the current canonical capture for that file identity.
type SourceMetadataResult struct {
	bun.BaseModel      `bun:"table:media_metadata_result"`
	ID                 uuid.UUID       `bun:"id,pk,type:uuid"`
	SourceSHA256       []byte          `bun:"source_sha256,nullzero"`
	ObservedTags       json.RawMessage `bun:"observed_tags,type:jsonb"`
	Provenance         json.RawMessage `bun:"provenance,type:jsonb"`
	TagEncoding        json.RawMessage `bun:"tag_encoding,type:jsonb,nullzero"`
	CoverObserved      bool            `bun:"cover_observed"`
	CoverError         *string         `bun:"cover_error,nullzero"`
	CoverData          []byte          `bun:"cover_data,nullzero"`
	CoverMIME          *string         `bun:"cover_mime,nullzero"`
	CoverSHA256        []byte          `bun:"cover_sha256,nullzero"`
	CoverSizeBytes     *int64          `bun:"cover_size_bytes,nullzero"`
	Properties         json.RawMessage `bun:"properties,type:jsonb,nullzero"`
	ObservedAt         time.Time       `bun:"observed_at,nullzero"`
	WinningResultID    uuid.UUID       `bun:"winning_result_id,type:uuid"`
	AppliedOperationID uuid.UUID       `bun:"applied_operation_id,type:uuid"`
	CreatedAt          time.Time       `bun:"created_at,nullzero"`
}

type SourceAnalysisWork struct {
	bun.BaseModel         `bun:"table:source_analysis_work"`
	ID                    uuid.UUID  `bun:"id,pk,type:uuid"`
	LocationID            uuid.UUID  `bun:"location_id,type:uuid"`
	CurrentLocationID     *uuid.UUID `bun:"current_location_id,type:uuid,nullzero"`
	InvalidatedAt         *time.Time `bun:"invalidated_at,nullzero"`
	SourceRootID          uuid.UUID  `bun:"source_root_id,type:uuid"`
	ConfiguredPath        string     `bun:"configured_path"`
	InventoryPath         string     `bun:"inventory_path"`
	RelativePath          string     `bun:"relative_path"`
	SizeBytes             int64      `bun:"size_bytes"`
	Mtime                 time.Time  `bun:"mtime"`
	OriginScanOperationID uuid.UUID  `bun:"origin_scan_operation_id,type:uuid"`
	CreatedAt             time.Time  `bun:"created_at,nullzero"`
}

type SourceAnalysisStep struct {
	bun.BaseModel              `bun:"table:source_analysis_step"`
	WorkID                     uuid.UUID              `bun:"work_id,pk,type:uuid"`
	Step                       string                 `bun:"step,pk"`
	State                      string                 `bun:"state"`
	StepAttempt                int                    `bun:"step_attempt"`
	SafeError                  *string                `bun:"safe_error,nullzero"`
	SkipReason                 *string                `bun:"skip_reason,nullzero"`
	UpdatedAt                  time.Time              `bun:"updated_at,nullzero"`
	ExecutionOperationID       *uuid.UUID             `bun:"execution_operation_id,type:uuid,nullzero"`
	ExecutionOperationAttempt  *int                   `bun:"execution_operation_attempt,nullzero"`
	ExecutionJobID             *int64                 `bun:"execution_job_id,nullzero"`
	LastOperationID            *uuid.UUID             `bun:"last_operation_id,type:uuid,nullzero"`
	SuccessSHAVariantID        *domain.MediaVariantID `bun:"success_sha_variant_id,type:bytea"`
	SuccessProbeResultID       *uuid.UUID             `bun:"success_probe_result_id,type:uuid,nullzero"`
	SuccessFingerprintResultID *uuid.UUID             `bun:"success_fingerprint_result_id,type:uuid,nullzero"`
	SuccessMetadataResultID    *uuid.UUID             `bun:"success_metadata_result_id,type:uuid,nullzero"`
	SuccessReuseOrigin         *string                `bun:"success_reuse_origin,nullzero"`
	InputSnapshot              json.RawMessage        `bun:"input_snapshot,type:jsonb,nullzero"`
}
