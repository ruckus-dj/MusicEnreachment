package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

const analysisSourceOperationKind = "analyze_source"

// SourceAnalysisPolicyVersion keys persisted probe results. Version 2
// distinguishes ID3-prefixed FLAC from MP3 when probing a file descriptor.
const SourceAnalysisPolicyVersion = 2

var (
	// ErrSourceLocationNotFound reports a location read that names a location
	// the root does not own, or no location at all. Root ownership and existence
	// are one answer: a caller asking for a location of another root must not be
	// able to tell it apart from a location that does not exist.
	ErrSourceLocationNotFound = errors.New("source location not found")
	// ErrMediaVariantNotFound reports a variant read that names no stored result.
	ErrMediaVariantNotFound = errors.New("media variant not found")
	// ErrSourceAnalysisStale reports normalized analysis work refused because its
	// source root, location, or execution fence no longer matches persisted state.
	ErrSourceAnalysisStale = errors.New("source analysis snapshot is stale")
)

// GetSourceLocation reads one location of a root. A location of another root is
// reported as ErrSourceLocationNotFound, so a caller can never address a file
// through a root it does not belong to.
func (repository *SourceInventoryRepository) GetSourceLocation(ctx context.Context, rootID, locationID uuid.UUID) (*SourceLocation, error) {
	location := new(SourceLocation)
	if err := repository.db.NewSelect().Model(location).
		Where("id = ?", locationID).Where("source_root_id = ?", rootID).Scan(ctx); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("get source location: %w", ErrSourceLocationNotFound)
		}
		return nil, fmt.Errorf("get source location: %w", err)
	}
	return location, nil
}

// GetMediaVariant reads the saved technical result of one analysis.
func (repository *SourceInventoryRepository) GetMediaVariant(ctx context.Context, id uuid.UUID) (*MediaVariant, error) {
	variant := new(MediaVariant)
	if err := repository.db.NewSelect().Model(variant).Where("id = ?", id).Where("ffprobe_version IS NOT NULL").Scan(ctx); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("get media variant: %w", ErrMediaVariantNotFound)
		}
		return nil, fmt.Errorf("get media variant: %w", err)
	}
	return variant, nil
}

// GetSourceMediaVariant reads the nullable full result shape, preserving the
// distinction between SHA-only and a successful ffprobe result.
func (repository *SourceInventoryRepository) GetSourceMediaVariant(ctx context.Context, id uuid.UUID) (*SourceMediaVariant, error) {
	variant := new(SourceMediaVariant)
	if err := repository.db.NewSelect().Model(variant).Where("id = ?", id).Scan(ctx); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("get source media variant: %w", ErrMediaVariantNotFound)
		}
		return nil, fmt.Errorf("get source media variant: %w", err)
	}
	return variant, nil
}

// sameOptionalUUID compares two nullable identifiers, treating nil as a value
// that must match nil.
func sameOptionalUUID(left, right *uuid.UUID) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// sourceAnalysisMtime is the mtime at the precision the inventory stores it.
// PostgreSQL keeps microseconds, so the snapshot identity is compared at that
// precision instead of the nanosecond reading of a filesystem.
func sourceAnalysisMtime(value time.Time) time.Time {
	return value.Truncate(time.Microsecond)
}
