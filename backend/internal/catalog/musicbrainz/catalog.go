package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

var ErrCacheMiss = fmt.Errorf("%w: accepted MusicBrainz evidence unavailable", ErrIncomplete)
var ErrInvalidArtistDiscographyEvidence = errors.New("invalid artist discography evidence")

type Ranker func([]persistence.MatchingAcquisitionCapturedMember, []MatchingReleaseHeader) ([]string, error)

type Reader interface {
	GetCurrentCachedResponse(context.Context, uuid.UUID, string, string) (*persistence.ProviderCachedResponse, error)
	CanonicalReader
	ReadRecoveryISRC(context.Context, persistence.MatchingCanonicalScope, []map[string][]string) (persistence.RecoveryISRCData, error)
	CheckRecoveryDependencies(context.Context, persistence.MatchingCanonicalDependencies) error
	GetMusicBrainzMatchingSnapshot(context.Context, string, string, []string, []string) (persistence.ProviderMatchingSnapshot, error)
	GetCanonicalMusicBrainzMatchingSnapshot(context.Context, string, string, []string, []string) (persistence.ProviderMatchingSnapshot, error)
}

type Transport interface {
	SearchArtists(context.Context, *Scope, string, int, int) (musicbrainz.SearchResult, error)
	Search(context.Context, *Scope, string, string, int, int) (musicbrainz.SearchResult, error)
	Lookup(context.Context, *Scope, string, string, bool) ([]byte, error)
	Discography(context.Context, persistence.ArtistDiscographyKey, bool) (*persistence.ArtistDiscographySnapshot, error)
}

// InitialSearch belongs to a durable artist request. Recovery must not
// repeat that request or consult a shared search response.
type InitialSearch struct {
	Key     string
	Payload []byte
}

// Catalog is bound to one captured source for live requests. CacheOnly
// consumes exactly one accepted input: artist receipts, exhausted stages
// or a recheck continuation. It never consults Transport.
type Catalog struct {
	Artist    *ArtistHydration
	Stages    []persistence.CurrentFallbackStageInput
	Scope     *Scope
	Cache     Reader
	Transport Transport
	Rank      Ranker
	Initial   *InitialSearch
	Accepted  *Continuation
	force     bool
	refreshed map[string]bool
}

type Candidates = domain.CatalogCandidates[catalogdb.MatchingRelease, Retrieval]
type Provider = domain.CatalogProvider[persistence.MatchingAcquisitionCapturedMember, catalogdb.MatchingRelease, Retrieval]

func (c Catalog) Candidates(ctx context.Context, members []persistence.MatchingAcquisitionCapturedMember, mode domain.CatalogMode) (Candidates, error) {
	if err := ctx.Err(); err != nil {
		return Candidates{}, err
	}
	var result Retrieval
	var err error
	switch mode {
	case domain.CacheOnly:
		if c.Initial != nil {
			return Candidates{}, ErrCacheMiss
		}
		if c.Artist != nil {
			if c.Accepted != nil || c.Stages != nil {
				return Candidates{}, ErrCacheMiss
			}
			return c.Artist.candidates(ctx)
		}
		if c.Stages != nil {
			if c.Accepted != nil || len(c.Stages) == 0 || len(members) == 0 {
				return Candidates{}, ErrCacheMiss
			}
			return acceptedStages(c.Stages)
		}
		if c.Accepted == nil || c.Cache == nil || c.Scope == nil {
			return Candidates{}, ErrCacheMiss
		}
		result, err = c.resume(ctx, members, *c.Accepted)
		if err != nil && errors.Is(err, ErrIncomplete) {
			return Candidates{}, fmt.Errorf("%w: %w", ErrCacheMiss, err)
		}
	case domain.Default, domain.ForceRefresh:
		if len(members) == 0 || c.Accepted != nil || c.Stages != nil || c.Artist != nil || c.Transport == nil || c.Cache == nil || c.Rank == nil || c.Scope == nil {
			return Candidates{}, ErrIncomplete
		}
		if c.Scope.Config.Identity != c.Scope.Source.ConfigurationIdentity || Endpoint(c.Scope.Config) != c.Scope.Source.Endpoint {
			return Candidates{}, ErrSourceChanged
		}
		c.force = mode == domain.ForceRefresh
		if c.force {
			c.refreshed = make(map[string]bool)
		}
		if c.Initial != nil {
			result, err = c.recoverAccepted(ctx, members)
		} else {
			result, err = c.retrieve(ctx, members, c.Scope)
		}
	default:
		return Candidates{}, fmt.Errorf("unknown catalog mode %d", mode)
	}
	if err != nil {
		return Candidates{}, err
	}
	candidates := Candidates{Shortlist: result.Shortlist, Releases: result.Snapshot.Releases}
	result.Shortlist, result.Snapshot.Releases = nil, nil
	candidates.Evidence = result
	return candidates, nil
}

func (c *Catalog) recoverAccepted(ctx context.Context, members []persistence.MatchingAcquisitionCapturedMember) (Retrieval, error) {
	var result Retrieval
	d, deps, err := c.discoverRecovery(ctx, c.Scope, members, c.Initial.Key, c.Initial.Payload)
	if err != nil || d == nil {
		return result, err
	}
	result.Recovery, result.CanonicalDependencies = d, deps
	if d.Truncated || len(d.Shortlist) == 0 {
		result.NoResult = true
		return result, nil
	}
	snapshot, err := c.HydrateShortlist(ctx, c.Scope, d.Shortlist)
	if err != nil {
		return Retrieval{}, err
	}
	if snapshot.CanonicalDependencies == nil {
		return Retrieval{}, ErrIncomplete
	}
	merged, err := persistence.MergeMatchingCanonicalDependencies(*deps, *snapshot.CanonicalDependencies)
	if err != nil {
		return Retrieval{}, err
	}
	result.CanonicalDependencies = &merged
	result.Shortlist, result.Snapshot = d.Shortlist, snapshot
	return result, nil
}

func (c *Catalog) lookupRelease(ctx context.Context, scope *Scope, id string, fresh bool) ([]byte, error) {
	payload, err := c.Transport.Lookup(ctx, scope, "release", id, c.force || fresh)
	if err == nil && c.force {
		c.refreshed[id] = true
	}
	return payload, err
}
