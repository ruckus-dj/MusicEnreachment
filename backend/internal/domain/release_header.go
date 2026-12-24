package domain

// MatchingRetrievalCandidate is the neutral catalog material used before full
// release hydration. It deliberately carries no recording or duration evidence.
type MatchingRetrievalCandidate struct {
	ID             string
	Title          string
	Disambiguation string
	Date           string
	ArtistCredit   string
	ArtistCredits  []string
	CatalogNumbers []string
}

// MatchingReleaseHeader is the complete public release-header evidence shared
// by the Plan 14 shortlist. It deliberately
// contains no tracklist or assignment evidence: callers compare headers
// against frozen group metadata only.
type MatchingReleaseHeader struct {
	MatchingRetrievalCandidate
	// PositionCount is the known number of release positions. Nil means the
	// provider did not expose a count; it is never treated as zero.
	PositionCount *int
}
