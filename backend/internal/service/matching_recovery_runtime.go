package service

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

// Only the bounded selection and receipts cross the queue boundary.
type recoveryDiscovery struct {
	Version   int                      `json:"version"`
	Receipts  []policy.RecoveryReceipt `json:"receipts"`
	Shortlist []string                 `json:"shortlist"`
	Truncated bool                     `json:"truncated,omitempty"`
}

func (d *recoveryDiscovery) accept(stage, key string, payload []byte, count int) {
	d.Receipts = append(d.Receipts, policy.RecoveryReceipt{Stage: stage, Key: key, Digest: fmt.Sprintf("%x", sha256.Sum256(payload)), Count: count})
}

func recoveryStages(captures []persistence.IncomingGroupingCapture, tags []map[string][]string) ([]policy.RecoveryStage, error) {
	view, err := incomingFilesFromCaptures(captures)
	if err != nil {
		return nil, err
	}
	sets, err := AssessIncomingCompilations(view.Files)
	if err != nil {
		return nil, err
	}
	compilation := len(sets) == 1 && sets[0].Outcome == IncomingCompilationStrongCandidate
	return policy.PlanRecoverySearch(policy.RecoveryEmpty, tags, compilation), nil
}

// discoverRecovery runs only on a provider worker with a fixed source. Never
// stop on a hit: an edition from a later stage can change the joint ranking.
func (service *ProviderFetchService) discoverRecovery(
	ctx context.Context, scope *matchingLocalRecheckProviderScope,
	captures []persistence.IncomingGroupingCapture, members []persistence.MatchingAcquisitionCapturedMember,
	initialKey string, initial []byte,
) (*recoveryDiscovery, *persistence.MatchingCanonicalDependencies, error) {
	if !policy.EmptyInitialArtistPage(initial) {
		return nil, nil, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return nil, nil, err
	}
	stages, err := recoveryStages(captures, tags)
	if err != nil || len(stages) == 0 {
		return nil, nil, err
	}
	d := &recoveryDiscovery{Version: policy.RecoveryPlanVersion}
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
			data, err := service.cache.ReadRecoveryISRC(ctx, canonical, tags)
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
			return nil, nil, ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
	}
	d.Shortlist, err = RankRecoveryCandidates(members, sources...)
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(d.Shortlist)
	deps, err := persistence.MergeMatchingCanonicalDependencies(dependencies...)
	if err != nil {
		return nil, nil, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	return d, &deps, nil
}

func (service *ProviderFetchService) recoveryPage(
	ctx context.Context, scope *matchingLocalRecheckProviderScope, d *recoveryDiscovery,
	stage policy.RecoveryStage, kind, query string,
) (musicbrainz.SearchResult, error) {
	var page musicbrainz.SearchResult
	var err error
	if strings.TrimSpace(query) == "" {
		return page, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	if kind == "artist" {
		page, err = service.matchingRecheckSearchArtists(ctx, scope, query, 0, stage.Limit)
	} else {
		page, err = service.matchingRecheckFallbackSearch(ctx, scope, "provider_"+kind+"_search", query, 0, stage.Limit)
	}
	if err != nil {
		return page, err
	}
	if page.Offset != 0 || page.Count < len(page.Items) || len(page.Items) > stage.Limit ||
		len(page.Raw) == 0 || len(page.Items) == 0 && page.Count != 0 {
		return page, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	// A full first page is the requested budget, not a failed search.
	if len(page.Items) < min(page.Count, stage.Limit) {
		return page, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	d.accept(stage.Key, fmt.Sprintf("%s-search:0:%d:%s", kind, stage.Limit, query), page.Raw, len(page.Items))
	return page, nil
}
