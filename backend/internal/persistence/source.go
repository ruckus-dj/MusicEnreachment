package persistence

import (
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type SourceRoot struct {
	bun.BaseModel `bun:"table:source_root"`

	ID                   uuid.UUID  `bun:"id,pk,type:uuid"`
	ConfiguredPath       string     `bun:"configured_path"`
	DisplayName          string     `bun:"display_name"`
	ProcessingMode       string     `bun:"processing_mode"`
	ScanGeneration       int64      `bun:"scan_generation"`
	InventoryPath        *string    `bun:"inventory_path,nullzero"`
	LastSuccessfulScanAt *time.Time `bun:"last_successful_scan_at,nullzero"`
	ScanAlreadyApplied   bool       `bun:"-"`
	Status               string     `bun:"status"`
	SafeError            *string    `bun:"safe_error,nullzero"`
	CreatedAt            time.Time  `bun:"created_at,nullzero"`
	UpdatedAt            time.Time  `bun:"updated_at,nullzero"`
}

type SourceLocation struct {
	bun.BaseModel `bun:"table:source_location"`
	domain.SourceFile
}

type SourceScanCandidate struct {
	bun.BaseModel `bun:"table:source_scan_candidate"`

	ID           uuid.UUID `bun:"id,pk,type:uuid"`
	OperationID  uuid.UUID `bun:"operation_id,type:uuid"`
	RelativePath string    `bun:"relative_path"`
	SizeBytes    int64     `bun:"size_bytes"`
	Mtime        time.Time `bun:"mtime,nullzero"`
	CreatedAt    time.Time `bun:"created_at,nullzero"`
}
