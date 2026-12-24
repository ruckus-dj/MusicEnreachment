package domain

import "github.com/google/uuid"

// FileID is the experiment's TrialSource.ID. WorkID selects current M07
// evidence and never participates in response identity.
type IdentificationFile struct {
	FileID    string
	VariantID MediaVariantID
	WorkID    uuid.UUID
}

type IdentificationState string

const (
	IdentificationPending   IdentificationState = "pending"
	IdentificationReady     IdentificationState = "ready"
	IdentificationSkipped   IdentificationState = "skipped"
	IdentificationFailed    IdentificationState = "failed"
	IdentificationCancelled IdentificationState = "cancelled"
)

type IdentificationResult struct {
	FileID           string
	VariantID        MediaVariantID
	ProviderSourceID uuid.UUID
	Code             string
	State            IdentificationState
	// CacheKey binds a continuation to its exact fingerprint inputs.
	CacheKey string
	// OperationID tracks a pending delivery across calls, independently of the cache.
	OperationID uuid.UUID
	Candidates  []IdentificationCandidate
}

type IdentificationCandidate struct {
	RecordingIDs []ExternalID
	ReleaseIDs   []ExternalID
	Score        *float64
}

type ExternalID struct {
	Namespace string
	ID        string
}
