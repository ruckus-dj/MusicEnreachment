package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func (service *Catalog) recoverLocalSearch(
	ctx context.Context, scope *Scope,
	members []persistence.MatchingAcquisitionCapturedMember,
	result *Retrieval,
) error {
	if len(result.Evidence) != 1 || len(result.Evidence[0].QueryKeys) != 1 {
		return ErrIncomplete
	}
	evidence := &result.Evidence[0]
	key := evidence.QueryKeys[0]
	discovery, deps, err := service.discoverRecovery(ctx, scope, members, key, result.Discovery[key])
	if err != nil || discovery == nil {
		return err
	}
	result.Recovery = discovery
	result.CacheKeys = nil
	result.SearchKeys = nil
	result.Snapshot.SearchScores = nil
	result.CanonicalDependencies = deps
	evidence.QueryKeys = discovery.queryKeys()
	if discovery.Truncated || len(discovery.Shortlist) == 0 {
		// Incomplete discovery is not evidence for replacing an existing
		// Local assignment. Preserve the reason, not a fictional empty page.
		result.Reason = "recovery_no_candidates"
		if discovery.Truncated {
			result.Reason = "recovery_truncated"
		}
		return nil
	}
	snapshot, err := service.hydrateRecoveryUniverse(ctx, scope, discovery.Shortlist)
	if err != nil {
		return err
	}
	if !Compatible(deps, snapshot.CanonicalDependencies) {
		return ErrIncomplete
	}
	result.NoResult, result.Reason = false, ""
	result.Shortlist = discovery.Shortlist
	result.Snapshot = snapshot
	result.CanonicalScoringDependencies = snapshot.CanonicalDependencies
	for _, id := range discovery.Shortlist {
		result.CacheKeys = append(result.CacheKeys, "release-lookup:"+id)
	}
	evidence.ReleaseKeys = result.Shortlist
	evidence.HydrationKeys = result.CacheKeys
	return nil
}

func (d *Recovery) queryKeys() []string {
	keys := make([]string, 0, len(d.Receipts))
	for _, receipt := range d.Receipts {
		keys = append(keys, receipt.Key)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

func validateRecoveryContinuation(result Continuation) error {
	d := result.Recovery
	if d.Version != policy.RecoveryPlanVersion || len(d.Receipts) < 2 || !strings.HasPrefix(d.Receipts[0].Key, "artist-search:0:1:") || len(result.Evidence) != 1 ||
		result.CanonicalDependencies == nil || len(result.SearchKeys) != 0 || len(result.SearchScores) != 0 ||
		!slices.IsSorted(d.Shortlist) {
		return ErrIncomplete
	}
	evidence := result.Evidence[0]
	scope := result.CanonicalDependencies.Scope
	if !slices.Equal(evidence.QueryKeys, d.queryKeys()) || scope.ProviderSourceID != evidence.ProviderSourceID ||
		scope.ConfigurationIdentity != evidence.ConfigurationIdentity || !slices.Equal(result.CacheKeys, evidence.HydrationKeys) ||
		!slices.Equal(result.Shortlist, evidence.ReleaseKeys) {
		return ErrIncomplete
	}
	for i, receipt := range d.Receipts {
		if !receipt.Valid(i == 0) {
			return ErrIncomplete
		}
	}
	if result.NoResult {
		validReason := d.Truncated && result.Reason == "recovery_truncated" ||
			!d.Truncated && len(d.Shortlist) == 0 && result.Reason == "recovery_no_candidates"
		if len(result.Shortlist) != 0 || len(result.CacheKeys) != 0 || !validReason {
			return ErrIncomplete
		}
		return nil
	}
	if d.Truncated || len(d.Shortlist) == 0 || !slices.Equal(d.Shortlist, result.Shortlist) ||
		len(result.CacheKeys) != len(d.Shortlist) || !Compatible(result.CanonicalDependencies, result.CanonicalScoringDependencies) {
		return ErrIncomplete
	}
	for i, id := range d.Shortlist {
		if result.CacheKeys[i] != "release-lookup:"+id || i > 0 && id == d.Shortlist[i-1] {
			return ErrIncomplete
		}
	}
	return nil
}

// Only the bounded selection and receipts cross the queue boundary.
type Recovery struct {
	Version   int                      `json:"version"`
	Receipts  []policy.RecoveryReceipt `json:"receipts"`
	Shortlist []string                 `json:"shortlist"`
	Truncated bool                     `json:"truncated,omitempty"`
}

func (d *Recovery) accept(stage, key string, payload []byte, count int) {
	d.Receipts = append(d.Receipts, policy.RecoveryReceipt{Stage: stage, Key: key, Digest: fmt.Sprintf("%x", sha256.Sum256(payload)), Count: count})
}

// discoverRecovery runs only on a provider worker with a fixed source. Never
// stop on a hit: an edition from a later stage can change the joint ranking.
func (service *Catalog) discoverRecovery(
	ctx context.Context, scope *Scope,
	members []persistence.MatchingAcquisitionCapturedMember,
	initialKey string, initial []byte,
) (*Recovery, *persistence.MatchingCanonicalDependencies, error) {
	if !policy.EmptyInitialArtistPage(initial) {
		return nil, nil, ErrIncomplete
	}
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return nil, nil, err
	}
	stages := policy.PlanRecoverySearch(policy.RecoveryEmpty, tags)
	if len(stages) == 0 {
		return nil, nil, nil
	}
	d := &Recovery{Version: policy.RecoveryPlanVersion}
	d.accept("initial", initialKey, initial, 0)
	canonical := persistence.MatchingCanonicalScope{ProviderSourceID: scope.Source.ID, ConfigurationIdentity: scope.Source.ConfigurationIdentity}
	dependencies := []persistence.MatchingCanonicalDependencies{{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
		Scope:         canonical, Entities: []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}}
	var sources [][]MatchingReleaseHeader
	for _, stage := range stages {
		switch stage.Kind {
		case "isrc":
			data, err := service.Cache.ReadRecoveryISRC(ctx, canonical, tags)
			if err != nil {
				return nil, nil, err
			}
			plan := policy.PlanISRCRecovery(tags, data.Positions)
			// Freeze the observed local membership, including an empty set.
			// Newly cached editions belong to a future search, not its resume.
			observed, err := json.Marshal(data.Dependencies)
			if err != nil {
				return nil, nil, err
			}
			d.accept(stage.Key, "local-isrc:"+stage.Key, observed, len(plan.Candidates))
			d.Receipts[len(d.Receipts)-1].MissingISRC = plan.MissingCodes[:len(plan.MissingCodes)-plan.OmittedCodes]
			dependencies = append(dependencies, data.Dependencies)
			var headers []MatchingReleaseHeader
			for _, candidate := range plan.Candidates {
				header, err := RecoveryLocalHeader(candidate.ReleaseID, data.ReleaseFields[candidate.ReleaseID])
				if err != nil {
					return nil, nil, err
				}
				headers = append(headers, header)
			}
			sources = append(sources, headers)
			if search := plan.RecordingSearch; search != nil {
				d.Truncated = d.Truncated || plan.OmittedCodes != 0
				page, err := service.recoveryPage(ctx, scope, d, stage, "recording", search.Query)
				if err != nil {
					return nil, nil, err
				}
				found, err := RecoveryRecordingHeaders(page)
				if err != nil {
					return nil, nil, err
				}
				sources = append(sources, found)
			}
		case "participants":
			page, err := service.recoveryPage(ctx, scope, d, stage, "artist", policy.RecoveryParticipantQuery(stage.Inputs))
			if err != nil {
				return nil, nil, err
			}
			if len(page.Items) != 0 {
				headers, deps, err := service.recoveryParticipantCatalog(ctx, scope, members, page.Items[0].ID)
				if err != nil {
					return nil, nil, err
				}
				dependencies = append(dependencies, *deps)
				sources = append(sources, headers)
			}
		case "album":
			for _, outcome := range []policy.RecoveryOutcome{"", policy.RecoveryEmpty} {
				query := policy.RecoveryAlbumQuery(stage.Inputs, outcome)
				if query == "" {
					break
				}
				page, err := service.recoveryPage(ctx, scope, d, stage, "release", query)
				if err != nil {
					return nil, nil, err
				}
				if len(page.Items) != 0 {
					headers, err := RecoveryReleaseHeaders(page.Items)
					if err != nil {
						return nil, nil, err
					}
					sources = append(sources, headers)
					break
				}
			}
		default:
			return nil, nil, ErrIncomplete
		}
	}
	d.Shortlist, err = RankRecoveryCandidates(service.Rank, members, sources...)
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(d.Shortlist)
	deps, err := persistence.MergeMatchingCanonicalDependencies(dependencies...)
	if err != nil {
		return nil, nil, ErrIncomplete
	}
	return d, &deps, nil
}

func (service *Catalog) recoveryPage(
	ctx context.Context, scope *Scope, d *Recovery,
	stage policy.RecoveryStage, kind, query string,
) (musicbrainz.SearchResult, error) {
	var page musicbrainz.SearchResult
	var err error
	if strings.TrimSpace(query) == "" {
		return page, ErrIncomplete
	}
	if kind == "artist" {
		page, err = service.Transport.SearchArtists(ctx, scope, query, 0, stage.Limit)
	} else {
		page, err = service.Transport.Search(ctx, scope, "provider_"+kind+"_search", query, 0, stage.Limit)
	}
	if err != nil {
		return page, err
	}
	if page.Offset != 0 || page.Count < len(page.Items) || len(page.Items) > stage.Limit ||
		len(page.Raw) == 0 || len(page.Items) == 0 && page.Count != 0 {
		return page, ErrIncomplete
	}
	// A full first page is the requested budget, not a failed search.
	if len(page.Items) < min(page.Count, stage.Limit) {
		return page, ErrIncomplete
	}
	d.accept(stage.Key, fmt.Sprintf("%s-search:0:%d:%s", kind, stage.Limit, query), page.Raw, len(page.Items))
	return page, nil
}

func ValidateRecoveryTarget(members []persistence.MatchingAcquisitionCapturedMember, d *Recovery) error {
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return ErrIncomplete
	}
	query := strings.TrimSpace(policy.PlanArtistQuery(tags))
	if query == "" || len(d.Receipts) < 2 || d.Receipts[0].Key != "artist-search:0:1:"+query {
		return ErrIncomplete
	}
	stages := policy.PlanRecoverySearch(policy.RecoveryEmpty, tags)
	if !policy.MatchRecoveryReceipts(stages, d.Receipts[1:]) {
		return ErrIncomplete
	}
	return nil
}
