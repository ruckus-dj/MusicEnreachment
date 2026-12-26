package domain

import (
	"encoding/json"

	"github.com/google/uuid"
)

type CatalogMode uint8

const (
	Default CatalogMode = iota
	ForceRefresh
	CacheOnly
)

type Provider interface {
	Code() string
	Name() string
}

// LocalSelectionEvidence identifies the exact Local snapshot for apply validation.
type LocalSelectionEvidence struct {
	HeaderDigest string
	ReleaseIDs   []uuid.UUID
	LayoutDigest string
}

// CatalogMember freezes one file in the incoming group.
type CatalogMember struct {
	Identification      MusicBrainzIDs  `json:"-"`
	MemberID            MediaVariantID  `json:"member_id"`
	WorkID              uuid.UUID       `json:"work_id"`
	CaptureAnalysisID   *uuid.UUID      `json:"capture_analysis_id,omitempty"`
	AnalysisInputSHA256 string          `json:"analysis_input_sha256,omitempty"`
	Tags                json.RawMessage `json:"tags"`
	TagEncoding         json.RawMessage `json:"tag_encoding,omitempty"`
}

// MusicBrainzIDs keeps search hints separate from per-recording confidence.
type MusicBrainzIDs struct {
	Recordings []string
	Releases   []string
}
