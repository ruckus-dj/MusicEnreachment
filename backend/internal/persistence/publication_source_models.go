package persistence

import (
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// PublicationSourceHold pins one inventory snapshot while a publication
// operation borrows its source. It is live ownership state, not history.
type PublicationSourceHold struct {
	bun.BaseModel      `bun:"table:publication_source_hold"`
	OperationID        uuid.UUID             `bun:"operation_id,pk,type:uuid"`
	ApplicationAttempt int                   `bun:"application_attempt"`
	RiverJobID         int64                 `bun:"river_job_id"`
	Epoch              uuid.UUID             `bun:"epoch,type:uuid"`
	HoldUUID           uuid.UUID             `bun:"hold_uuid,type:uuid"`
	SourceRootID       uuid.UUID             `bun:"source_root_id,type:uuid"`
	SourceLocationID   uuid.UUID             `bun:"source_location_id,type:uuid"`
	WorkID             uuid.UUID             `bun:"work_id,type:uuid"`
	MediaVariantID     domain.MediaVariantID `bun:"media_variant_id,type:bytea"`
	ConfiguredPath     string                `bun:"configured_path"`
	InventoryPath      string                `bun:"inventory_path"`
	RelativePath       string                `bun:"relative_path"`
	SizeBytes          int64                 `bun:"size_bytes"`
	Mtime              time.Time             `bun:"mtime"`
	// ReceiptTrackSourceID and ReceiptTrackID are the optional durable pin of
	// the exact compatible track_source association a receipt-scoped audio
	// upgrade was admitted from. Ordinary holds leave both NULL.
	ReceiptTrackSourceID *uuid.UUID `bun:"receipt_track_source_id,type:uuid,nullzero"`
	ReceiptTrackID       *uuid.UUID `bun:"receipt_track_id,type:uuid,nullzero"`
}
