package catalog

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	shared "github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

// acceptedStages consumes the detached receipt and hydrated projection of
// each durable stage. A later stage cannot repair a missing earlier witness.
func acceptedStages(ctx context.Context, stages []persistence.CurrentFallbackStageInput) (shared.Candidates, error) {
	keys := make([]string, 0)
	releases := make([]catalogdb.MatchingRelease, 0)
	releaseIndex := make(map[string]int)
	firstStage := make(map[string]int)
	for i := range stages {
		stage := &stages[i]
		stageKeys := stage.Fact.Result.ReleaseIDs
		if len(stageKeys) == 0 && !stage.ConfirmedEmpty() {
			return shared.Candidates{}, ErrCacheMiss
		}
		if ranked := stage.Witness.RankedReleaseIDs; ranked != nil && !slices.Equal(ranked, stageKeys) {
			return shared.Candidates{}, ErrCacheMiss
		}
		if !stage.Projection.HasMatchingCards() {
			return shared.Candidates{}, ErrCacheMiss
		}
		expected := make(map[string]bool, len(stageKeys))
		for _, key := range stageKeys {
			if expected[key] {
				return shared.Candidates{}, fmt.Errorf("repeated fallback stage release %q", key)
			}
			expected[key] = true
		}
		for _, release := range stage.Projection.Releases {
			key := release.ProviderKey
			if !expected[key] {
				return shared.Candidates{}, fmt.Errorf("unexpected or repeated hydrated fallback stage release %q", key)
			}
			delete(expected, key)
			if !release.Complete {
				return shared.Candidates{}, ErrCacheMiss
			}
			if index, exists := releaseIndex[key]; exists {
				if release.ID != releases[index].ID {
					return shared.Candidates{}, fmt.Errorf("inconsistent hydrated fallback release identity %q", key)
				}
				firstStage[key] = min(firstStage[key], stage.Index)
				continue
			}
			if release.CatalogID == uuid.Nil {
				release.CatalogID = stage.Projection.Source.ProviderID
			}
			releaseIndex[key] = len(releases)
			firstStage[key] = stage.Index
			keys = append(keys, key)
			releases = append(releases, release)
		}
		if len(expected) != 0 {
			return shared.Candidates{}, ErrCacheMiss
		}
	}
	// Stages are independently frozen. A shared recording key can have
	// different accepted facts in two editions.
	result := shared.Candidates{Shortlist: keys, Layouts: releases, FirstStage: firstStage}
	reader := catalogdb.SnapshotReader{ProviderCode: "musicbrainz"}
	for i := range releases {
		if err := ctx.Err(); err != nil {
			return shared.Candidates{}, err
		}
		graph, err := reader.LoadReleases(uuid.Nil, releases[i:i+1], domain.ReleaseMatching())
		if err != nil {
			return shared.Candidates{}, err
		}
		result.Releases = append(result.Releases, graph[0])
	}
	return result, nil
}

type CanonicalReader interface {
	ReadCanonicalMatchingData(context.Context, persistence.MatchingCanonicalScope, []persistence.MatchingCanonicalKey, []string) (persistence.MatchingCanonicalData, error)
}

func ArtistSnapshot(ctx context.Context, reader CanonicalReader, catalog *persistence.ArtistDiscographySnapshot, artistRef persistence.MatchingCanonicalEntityRef) (persistence.MatchingCanonicalData, error) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: catalog.Key.ProviderSourceID, ConfigurationIdentity: catalog.Key.ConfigurationIdentity}
	keys := make([]persistence.MatchingCanonicalKey, 0, len(catalog.ReleaseKeys)+1)
	keys = append(keys, persistence.MatchingCanonicalKey{Kind: "artist", MBID: catalog.Key.ArtistMBID})
	for _, id := range catalog.ReleaseKeys {
		keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
	}
	data, err := reader.ReadCanonicalMatchingData(ctx, scope, keys, []string{catalog.Key.ArtistMBID})
	if err != nil {
		return data, err
	}
	if data.Dependencies.Scope != scope || data.Dependencies.SchemaVersion != persistence.MatchingCanonicalDependenciesSchemaVersion ||
		len(data.MissingDiscographies) != 0 || len(data.Discographies) != 1 || len(data.Dependencies.Discographies) != 1 {
		return data, fmt.Errorf("canonical artist discography is unavailable")
	}
	current := data.Discographies[0]
	expectedRef := persistence.MatchingCanonicalDiscographyRef{ArtistMBID: catalog.Key.ArtistMBID, ContentRevision: catalog.ContentRevision}
	if current.Key != catalog.Key || current.ContentRevision != catalog.ContentRevision || current.LastVerifiedAt.IsZero() ||
		data.Dependencies.Discographies[0] != expectedRef {
		return data, fmt.Errorf("canonical artist discography changed")
	}
	left, right := slices.Clone(current.ReleaseKeys), slices.Clone(catalog.ReleaseKeys)
	sort.Strings(left)
	sort.Strings(right)
	if !slices.Equal(left, right) {
		return data, fmt.Errorf("canonical artist discography membership changed")
	}
	foundArtist := false
	for _, entity := range data.Entities {
		if entity.Ref.Kind == "artist" {
			if entity.Ref != artistRef || foundArtist {
				return data, fmt.Errorf("canonical artist changed")
			}
			foundArtist = true
		}
	}
	if !foundArtist {
		return data, fmt.Errorf("canonical artist is unavailable")
	}
	if len(data.Dependencies.Entities) != len(data.Entities) {
		return data, fmt.Errorf("canonical entity references are incomplete")
	}
	refs := make(map[persistence.MatchingCanonicalEntityRef]bool, len(data.Dependencies.Entities))
	for _, ref := range data.Dependencies.Entities {
		if ref.Absent || ref.ContentRevision <= 0 || refs[ref] {
			return data, fmt.Errorf("canonical entity reference is invalid")
		}
		refs[ref] = true
	}
	for _, entity := range data.Entities {
		if !refs[entity.Ref] {
			return data, fmt.Errorf("canonical entity reference differs from snapshot")
		}
		delete(refs, entity.Ref)
	}
	return data, nil
}

func RankDiscography(members []persistence.MatchingAcquisitionCapturedMember, ids []string, entities []persistence.MatchingCanonicalEntity) ([]string, error) {
	releases := make([]persistence.MatchingCanonicalEntity, 0, len(ids))
	for _, entity := range entities {
		if entity.Ref.Kind == "release" {
			releases = append(releases, entity)
		}
	}
	headers, err := CanonicalHeaders(releases)
	if err != nil {
		return nil, err
	}
	if err := ValidateHeaderKeys(ids, headers); err != nil {
		return nil, err
	}
	return shared.RankMatchingReleaseShortlist(members, headers)
}

// Plan selects the same route for initial admission and Local rechecks.
func Plan(tags []map[string][]string, members []domain.CatalogMember) (policy.TypedFallbackQueryPlan, string) {
	stages, artist := policy.PlanIdentifiedQueries(tags, members)
	if artist {
		return stages, policy.PlanArtistQuery(tags)
	}
	return stages, ""
}

type OperationPreparer interface {
	PrepareOperation(context.Context, string, string, int, int, bool) (*persistence.Operation, error)
}

// PrepareStage describes durable work only. The provider worker owns HTTP.
func PrepareStage(ctx context.Context, preparer OperationPreparer, stage policy.TypedFallbackQueryStage) (*persistence.Operation, error) {
	kind, key, ok := StageKey(stage)
	if !ok {
		return nil, fmt.Errorf("unsupported fallback query stage %q", stage.Kind)
	}
	op, err := preparer.PrepareOperation(ctx, strings.TrimPrefix(kind, "provider_"), stage.Query, stage.Offset, stage.Limit, false)
	if err != nil {
		return nil, err
	}
	if op == nil || op.ID == uuid.Nil || op.ProviderCacheKey == nil || *op.ProviderCacheKey != key {
		return nil, fmt.Errorf("prepared fallback stage has an invalid cache scope")
	}
	return op, nil
}

// PrepareHydration preserves the acquisition order and uses the same lookup
// identities for album-first, selected discography releases and recordings.
func PrepareHydration(ctx context.Context, preparer OperationPreparer, releases, recordings []string) ([]*persistence.Operation, error) {
	var operations []*persistence.Operation
	for _, lookup := range []struct {
		kind string
		ids  []string
	}{{"release", releases}, {"recording", recordings}} {
		for _, id := range lookup.ids {
			op, err := preparer.PrepareOperation(ctx, lookup.kind+"_lookup", id, 0, 0, false)
			if err != nil {
				return nil, err
			}
			if op == nil || op.ID == uuid.Nil || op.ProviderCacheKey == nil || *op.ProviderCacheKey != lookup.kind+"-lookup:"+id {
				return nil, fmt.Errorf("prepared %s lookup has an invalid cache scope", lookup.kind)
			}
			operations = append(operations, op)
		}
	}
	return operations, nil
}
