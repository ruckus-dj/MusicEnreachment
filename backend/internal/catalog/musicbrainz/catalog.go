package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var ErrCacheMiss = fmt.Errorf("%w: accepted MusicBrainz evidence unavailable", ErrIncomplete)
var ErrInvalidArtistDiscographyEvidence = errors.New("invalid artist discography evidence")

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

// ArtistSelection is an immutable projection, including the accepted
// shortlist or its subset for the recovery tie check.
type ArtistSelection struct {
	Witness    persistence.CurrentArtistInputV1
	ReleaseIDs []string
	Projection persistence.ProviderMatchingSnapshot
}

// Catalog is bound to one captured source for live requests. CacheOnly
// consumes exactly one accepted input: an artist projection, exhausted stages
// or a recheck continuation. It never consults Transport.
type Catalog struct {
	Artist    *ArtistSelection
	Stages    []persistence.CurrentFallbackStageInput
	Scope     *Scope
	Cache     Reader
	Transport Transport
	Initial   *InitialSearch
	Accepted  *Continuation
	force     bool
	refreshed map[string]bool
}

var _ catalog.CatalogProvider = Catalog{}

func (Catalog) Code() string { return "musicbrainz" }
func (Catalog) Name() string { return "MusicBrainz" }

func (c Catalog) Candidates(ctx context.Context, members []domain.CatalogMember, mode domain.CatalogMode) (catalog.Candidates, error) {
	if err := ctx.Err(); err != nil {
		return catalog.Candidates{}, err
	}
	var result retrieval
	var err error
	switch mode {
	case domain.CacheOnly:
		if c.Initial != nil {
			return catalog.Candidates{}, ErrCacheMiss
		}

		if c.Artist != nil {
			if c.Stages != nil || c.Accepted != nil || len(members) == 0 || !c.Artist.Projection.HasMatchingCards() {
				return catalog.Candidates{}, ErrCacheMiss
			}
			if len(c.Artist.ReleaseIDs) == 0 && !c.Artist.Witness.ConfirmedEmpty() {
				return catalog.Candidates{}, ErrCacheMiss
			}
			result.Shortlist = c.Artist.ReleaseIDs
			result.Snapshot = c.Artist.Projection
			result.CanonicalDependencies = result.Snapshot.CanonicalDependencies
			break
		}
		if c.Stages != nil {
			if c.Accepted != nil || len(c.Stages) == 0 || len(members) == 0 {
				return catalog.Candidates{}, ErrCacheMiss
			}
			return acceptedStages(ctx, c.Stages)
		}
		if c.Accepted == nil || c.Cache == nil || c.Scope == nil {
			return catalog.Candidates{}, ErrCacheMiss
		}
		result, err = c.resume(ctx, members, *c.Accepted)
		if err != nil && errors.Is(err, ErrIncomplete) {
			return catalog.Candidates{}, fmt.Errorf("%w: %w", ErrCacheMiss, err)
		}
	case domain.Default, domain.ForceRefresh:
		if len(members) == 0 || c.Accepted != nil || c.Stages != nil || c.Artist != nil || c.Transport == nil || c.Cache == nil || c.Scope == nil {
			return catalog.Candidates{}, ErrIncomplete
		}
		if c.Scope.Config.Identity != c.Scope.Source.ConfigurationIdentity || Endpoint(c.Scope.Config) != c.Scope.Source.Endpoint {
			return catalog.Candidates{}, ErrSourceChanged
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
		return catalog.Candidates{}, fmt.Errorf("unknown catalog mode %d", mode)
	}
	if err != nil {
		return catalog.Candidates{}, err
	}
	result.Layouts = result.Snapshot.Releases
	result.SearchScores = result.Snapshot.SearchScores
	prepared, err := result.Prepare(c, result.Snapshot.Source.ProviderID)
	if errors.Is(err, catalog.ErrIncomplete) {
		if mode == domain.CacheOnly {
			return catalog.Candidates{}, ErrCacheMiss
		}
		return catalog.Candidates{}, ErrIncomplete
	}
	return prepared, err
}

func (c *Catalog) recoverAccepted(ctx context.Context, members []persistence.MatchingAcquisitionCapturedMember) (retrieval, error) {
	var result retrieval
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
		return retrieval{}, err
	}
	if snapshot.CanonicalDependencies == nil {
		return retrieval{}, ErrIncomplete
	}
	merged, err := persistence.MergeMatchingCanonicalDependencies(*deps, *snapshot.CanonicalDependencies)
	if err != nil {
		return retrieval{}, err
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
