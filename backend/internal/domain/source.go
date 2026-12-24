package domain

import (
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// MediaVariantID identifies source bytes. Absence is represented by nil,
// since every 32-byte value, including all zeroes, is a possible digest.
type MediaVariantID [sha256.Size]byte

func (id MediaVariantID) String() string { return hex.EncodeToString(id[:]) }

func (id MediaVariantID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *MediaVariantID) UnmarshalText(text []byte) error {
	var parsed MediaVariantID
	if len(text) != hex.EncodedLen(len(parsed)) {
		return fmt.Errorf("invalid media digest length %d", len(text))
	}
	if _, err := hex.Decode(parsed[:], text); err != nil || parsed.String() != string(text) {
		return fmt.Errorf("expected a lowercase hexadecimal media digest")
	}
	*id = parsed
	return nil
}

func (id *MediaVariantID) Scan(value any) error {
	raw, ok := value.([]byte)
	if !ok || len(raw) != len(id) {
		return fmt.Errorf("expected a 32-byte media digest")
	}
	*id = MediaVariantID(raw)
	return nil
}

func (id MediaVariantID) Value() (driver.Value, error) { return id[:], nil }

func (id *MediaVariantID) Bytes() []byte {
	if id == nil {
		return nil
	}
	return id[:]
}

func (id *MediaVariantID) Equal(other *MediaVariantID) bool {
	return id == other || (id != nil && other != nil && *id == *other)
}

type MediaVariant struct {
	ID          MediaVariantID
	SizeBytes   int64
	Fingerprint *Fingerprint
}

type Fingerprint struct {
	Value                 string
	ReportedDuration      float64
	AlgorithmNamespace    string
	AlgorithmID           int16
	FPCalcVersion         string
	ParserContractVersion int
}

type SourceFile struct {
	ID                     uuid.UUID `bun:"id,pk,type:uuid"`
	SourceRootID           uuid.UUID `bun:"source_root_id,type:uuid"`
	RelativePath           string    `bun:"relative_path"`
	SizeBytes              int64     `bun:"size_bytes"`
	Mtime                  time.Time `bun:"mtime,nullzero"`
	LastSeenScanGeneration int64     `bun:"last_seen_scan_generation"`
	ProbeStatus            string    `bun:"probe_status"`
	SafeError              *string   `bun:"safe_error,nullzero"`
	// MediaVariantID is the nullable storage reference for this file version.
	MediaVariantID *MediaVariantID `bun:"media_variant_id,type:bytea"`
	CreatedAt      time.Time       `bun:"created_at,nullzero"`
	UpdatedAt      time.Time       `bun:"updated_at,nullzero"`
}

type IncomingGroup struct {
	ID             uuid.UUID
	Revision       string
	Manual         bool
	Members        []IncomingMemberID
	UnreadyMembers []IncomingMemberID
	Diagnostics    []IncomingGroupingDiagnostic
}

type IncomingGroupingDiagnostic struct {
	VariantID IncomingMemberID
	Code      string
	Values    []string
}
