package domain

import (
	"context"

	"github.com/google/uuid"
)

type CatalogMode uint8

const (
	Default CatalogMode = iota
	ForceRefresh
	CacheOnly
)

// CatalogProvider prepares hydrated candidates for a frozen group (one member
// for a single file). CacheOnly must never initiate network requests.
type CatalogProvider[Member, Release, Evidence any] interface {
	Candidates(context.Context, []Member, CatalogMode) (CatalogCandidates[Release, Evidence], error)
}

// Shortlist holds ranked provider keys. Evidence binds the hydrated releases
// to the provider-specific observations needed when applying a decision.
type CatalogCandidates[Release, Evidence any] struct {
	Shortlist []string
	Releases  []Release
	Evidence  Evidence
}

// LocalSelectionEvidence identifies the exact Local snapshot for apply validation.
type LocalSelectionEvidence struct {
	HeaderDigest string
	ReleaseIDs   []uuid.UUID
	LayoutDigest string
}
