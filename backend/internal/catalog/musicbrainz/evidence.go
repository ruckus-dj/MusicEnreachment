package catalog

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

const (
	ArtistFitMinimum = 0.70
)

// ErrIncomplete reports accepted MusicBrainz
// retrieval evidence that cannot yet support a layout recheck. It is distinct
// from a definitive no-result and from a provider outage.
var ErrIncomplete = errors.New("matching Local recheck MusicBrainz retrieval is incomplete")

// ErrSourceChanged means the saved MusicBrainz target no
// longer matches the endpoint/configuration captured by the durable retrieval.
// The caller must not continue on another endpoint; the next dispatch captures
// the new configuration.
var ErrSourceChanged = errors.New("matching Local recheck MusicBrainz configuration changed")

// Scope freezes one saved MusicBrainz target for
// every request of a retrieval. The provider is built from this snapshot and
// cache writes revalidate the same configuration identity.
type Scope struct {
	Config settings.MusicBrainzConfig
	Source persistence.ProviderSource
}

// retrieval carries the evidence for the selected route. Only Continuation
// is serialized for a Local recheck. Durable phases retain their own receipts.
type retrieval struct {
	catalog.Candidates
	Snapshot  persistence.ProviderMatchingSnapshot
	Discovery map[string][]byte
}

const (
	ArtistNoResults  = "artist_search_no_results"
	ArtistNotFit     = "artist_not_fit"
	CatalogNoResults = "catalog_no_results"
)

// TargetWitness freezes the mutable comparison inputs that
// are not part of the recheck row's due version. The incumbent snapshot itself
// is write-once for a given row. A settlement whose witness no longer matches
// leaves the obligation due for the next dispatch.
type TargetWitness struct {
	Threshold     string `json:"threshold"`
	LocalDigest   string `json:"local_digest"`
	CaptureDigest string `json:"capture_digest"`
}

// Continuation is the bounded, accepted evidence handed
// from the provider queue to the matching-local-recheck queue. The full provider
// graph is never serialized: canonical lookup keys reconstruct it without HTTP,
// while run-owned search scores preserve discovery inputs for scoring.
type Continuation struct {
	Recovery                     *Recovery                                             `json:"recovery,omitempty"`
	AlbumFirst                   []AlbumReceipt                                        `json:"album_first,omitempty"`
	Owner                        *Owner                                                `json:"owner,omitempty"`
	CanonicalDependencies        *persistence.MatchingCanonicalDependencies            `json:"canonical_dependencies,omitempty"`
	CanonicalScoringDependencies *persistence.MatchingCanonicalDependencies            `json:"canonical_scoring_dependencies,omitempty"`
	Evidence                     []persistence.MatchingProviderLayoutEvidence          `json:"evidence,omitempty"`
	Shortlist                    []string                                              `json:"shortlist,omitempty"`
	CacheKeys                    []string                                              `json:"cache_keys,omitempty"`
	SearchKeys                   map[domain.MediaVariantID]SearchKeys                  `json:"search_keys,omitempty"`
	SearchScores                 map[string]map[string]persistence.MatchingSearchScore `json:"search_scores"`
	NoResult                     bool                                                  `json:"no_result,omitempty"`
	Reason                       string                                                `json:"reason,omitempty"`
}

// Owner binds discovery to the exact target
// whose provider retrieval produced it, including a definitive empty result.
type Owner struct {
	RecheckID uuid.UUID     `json:"recheck_id"`
	Due       time.Time     `json:"due"`
	Target    TargetWitness `json:"target"`
}

func (witness TargetWitness) Matches(target *persistence.MatchingLocalRecheckTarget) bool {
	if target == nil {
		return false
	}
	threshold, err := persistence.CanonicalMatchingLayoutThreshold(target.Threshold)
	return err == nil && witness.Threshold == threshold && witness.LocalDigest == target.LocalDigest &&
		witness.CaptureDigest == target.CaptureDigest
}

// SearchKeys identify the exact cached search responses associated with
// one source file. Scores are never borrowed from another file or candidate.
type SearchKeys = catalog.SearchKeys

type MatchingReleaseHeader = domain.MatchingReleaseHeader
type MatchingRetrievalCandidate = domain.MatchingRetrievalCandidate

func CanonicalMBID(value string) (string, error) {
	parsed, err := domain.ParseUUID(strings.TrimSpace(value))
	if err != nil {
		return "", err
	}
	if parsed == uuid.Nil {
		return "", errors.New("invalid zero MusicBrainz id")
	}
	return parsed.String(), nil
}

func ValidMBID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed != uuid.Nil && strings.EqualFold(value, parsed.String())
}

func Endpoint(config settings.MusicBrainzConfig) string {
	if config.Mode == "self-hosted" {
		return persistence.NormalizeMusicBrainzEndpoint(musicbrainz.APIEndpoint(config.BaseURL))
	}
	return musicbrainz.OfficialEndpoint
}
