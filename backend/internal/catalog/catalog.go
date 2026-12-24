package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

type CatalogProvider interface {
	domain.Provider
	Candidates(context.Context, []domain.CatalogMember, domain.CatalogMode) (Candidates, error)
}

// Candidates carries the scoring graph and its immutable apply evidence.
// Layouts retain position identities and release fields for assignment and commit.
type Candidates struct {
	Releases                     []domain.Release
	Local                        domain.LocalSelectionEvidence
	FirstStage                   map[string]int
	Recovery                     *Recovery
	AlbumFirst                   []AlbumReceipt
	CanonicalDependencies        *domain.MatchingCanonicalDependencies
	CanonicalScoringDependencies *domain.MatchingCanonicalDependencies
	Layouts                      []catalogdb.MatchingRelease
	SearchScores                 map[string]map[string]domain.MatchingSearchScore
	Shortlist                    []string
	CacheKeys                    []string
	SearchKeys                   map[domain.MediaVariantID]SearchKeys
	Evidence                     []domain.MatchingProviderLayoutEvidence
	NoResult                     bool
	Reason                       string
}

type AlbumReceipt struct {
	Key        string   `json:"key"`
	Digest     string   `json:"digest"`
	ReleaseIDs []string `json:"release_ids"`
}

type Recovery struct {
	Version   int                      `json:"version"`
	Receipts  []policy.RecoveryReceipt `json:"receipts"`
	Shortlist []string                 `json:"shortlist"`
	Truncated bool                     `json:"truncated,omitempty"`
}

type SearchKeys struct {
	Release   string `json:"release"`
	Recording string `json:"recording"`
}

var ErrIncomplete = errors.New("incomplete catalog selection")

// Prepare binds the accepted rows to the graph used for scoring. The
// shortlist is ranked, while rows may be stored in a different order.
func (c Candidates) Prepare(provider domain.Provider, providerID uuid.UUID) (Candidates, error) {
	expected := make(map[string]bool, len(c.Shortlist))
	for _, key := range c.Shortlist {
		if key == "" || expected[key] {
			return Candidates{}, fmt.Errorf("%s: %w", provider.Name(), ErrIncomplete)
		}
		expected[key] = true
	}
	for _, row := range c.Layouts {
		if !row.Complete || !expected[row.ProviderKey] {
			return Candidates{}, fmt.Errorf("%s: %w", provider.Name(), ErrIncomplete)
		}
		delete(expected, row.ProviderKey)
	}
	if len(expected) != 0 {
		return Candidates{}, fmt.Errorf("%s: %w", provider.Name(), ErrIncomplete)
	}
	return c.Restore(providerID, catalogdb.SnapshotReader{ProviderCode: provider.Code()})
}

// Restore materializes previously accepted evidence without provider access.
// Historical review and publication may include partial projections.
func (c Candidates) Restore(providerID uuid.UUID, reader catalogdb.ReleaseReader) (Candidates, error) {
	if reader == nil {
		reader = catalogdb.SnapshotReader{}
	}
	var err error
	c.Releases, err = reader.LoadReleases(providerID, c.Layouts, domain.ReleaseMatching())
	if err != nil {
		return Candidates{}, err
	}
	return c, nil
}
