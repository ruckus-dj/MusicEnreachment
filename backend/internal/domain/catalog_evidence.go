package domain

import "github.com/google/uuid"

const MatchingReleaseShortlistLimit = 10

type MatchingCanonicalScope struct {
	ProviderSourceID      uuid.UUID `json:"provider_source_id"`
	ConfigurationIdentity string    `json:"configuration_identity"`
}

// Absent represents an optional artist or recording without a versioned direct
// lookup. Mandatory entities must instead be reported missing by the reader.
// Reverse dependency indexes must store a NULL revision for absent references.
type MatchingCanonicalEntityRef struct {
	Kind            string `json:"kind"`
	MBID            string `json:"mbid"`
	ContentRevision int64  `json:"content_revision"`
	Absent          bool   `json:"absent,omitempty"`
}

type MatchingCanonicalDiscographyRef struct {
	ArtistMBID      string `json:"artist_mbid"`
	ContentRevision int64  `json:"content_revision"`
}

type MatchingCanonicalDependencies struct {
	SchemaVersion int                               `json:"schema_version"`
	Scope         MatchingCanonicalScope            `json:"scope"`
	Entities      []MatchingCanonicalEntityRef      `json:"entities"`
	Discographies []MatchingCanonicalDiscographyRef `json:"discographies"`
}

// MatchingSearchScore is scoped to one exact cached query key and candidate.
// Present=false is distinct from a valid numeric score of zero.
type MatchingSearchScore struct {
	Value   float64
	Present bool
}

// MatchingProviderLayoutEvidence freezes the accepted MusicBrainz evidence a
// layout stage used. QueryKeys and PageKeys identify owner-held discovery
// evidence; their payloads are validated by the owning path, not the shared
// cache. ReleaseLookupKey identifies a direct edition query (including a
// possible miss). HydrationKeys identify the accepted canonical release lookups.
//
// AcceptedProjectionRevision is the direct digest of accepted response payloads
// and provider projections (including accepted cache revisions); it deliberately
// excludes reservation generation and fetch order. A refresh reservation for a
// key that was never accepted has neither payload nor revision, and the snapshot
// seeds absent keys identically, so both contribute the same nil revision and
// empty payload digest. The revision is therefore not proof of acceptance:
// validation separately requires payload for every lookup key and treats a nil
// or empty payload as ErrIncomingMatchConflict. A new stage must seal only keys
// that already have accepted payloads, never a reservation or an absent key
// merely because the stage requested it. Freshness alone does not prove that
// the resulting layouts are complete or authorize a selected decision.
type MatchingProviderLayoutEvidence struct {
	CanonicalDependencies        *MatchingCanonicalDependencies `json:"canonical_dependencies,omitempty"`
	CanonicalScoringDependencies *MatchingCanonicalDependencies `json:"canonical_scoring_dependencies,omitempty"`
	SchemaVersion                int                            `json:"schema_version"`
	ProviderSourceID             uuid.UUID                      `json:"provider_source_id"`
	ProviderID                   uuid.UUID                      `json:"provider_id"`
	Namespace                    string                         `json:"namespace"`
	Endpoint                     string                         `json:"endpoint"`
	ConfigurationIdentity        string                         `json:"configuration_identity"`
	ReleaseKeys                  []string                       `json:"release_keys"`
	QueryKeys                    []string                       `json:"query_keys"`
	PageKeys                     []string                       `json:"page_keys"`
	ReleaseLookupKey             string                         `json:"release_lookup_key,omitempty"`
	HydrationKeys                []string                       `json:"hydration_keys"`
	AcceptedProjectionRevision   string                         `json:"accepted_projection_revision"`
}
