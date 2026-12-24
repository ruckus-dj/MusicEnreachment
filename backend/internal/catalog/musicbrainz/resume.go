package catalog

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	shared "github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func ValidateContinuation(result Continuation) error {
	if result.Owner == nil || result.Owner.RecheckID == uuid.Nil || result.Owner.Due.IsZero() {
		return fmt.Errorf("%w: discovery continuation owner is missing", ErrIncomplete)
	}
	if len(result.SearchKeys) != 0 && result.SearchScores == nil {
		return fmt.Errorf("%w: accepted search scores are missing", ErrIncomplete)
	}
	for _, key := range result.CacheKeys {
		if !IsReleaseLookupKey(key) {
			return fmt.Errorf("%w: non-lookup continuation cache key", ErrIncomplete)
		}
	}
	if len(result.AlbumFirst) != 0 {
		if err := ValidateAlbumContinuation(result); err != nil {
			return err
		}
	} else if result.Recovery != nil {
		if err := validateRecoveryContinuation(result); err != nil {
			return err
		}
	} else if err := ValidateArtistWitness(result); err != nil {
		return err
	}
	return nil
}

func (service *Catalog) resume(ctx context.Context, members []persistence.MatchingAcquisitionCapturedMember, result Continuation) (retrieval, error) {
	if err := ValidateContinuation(result); err != nil {
		return retrieval{}, err
	}
	if len(members) == 0 || len(result.Evidence) != 1 || result.Evidence[0].SchemaVersion != persistence.MatchingProviderLayoutEvidenceVersion || result.Evidence[0].AcceptedProjectionRevision == "" {
		return retrieval{}, ErrIncomplete
	}
	switch {
	case len(result.AlbumFirst) != 0:
		if err := ValidateAlbumTarget(members, result.AlbumFirst); err != nil {
			return retrieval{}, err
		}
	case result.Recovery != nil:
		if err := ValidateRecoveryTarget(members, result.Recovery); err != nil {
			return retrieval{}, err
		}
	default:
		query, err := ArtistQuery(members)
		keys := result.Evidence[0].QueryKeys
		if err != nil || query == "" || len(keys) != 1 || keys[0] != artistSearchKey(strings.TrimSpace(query)) {
			return retrieval{}, ErrIncomplete
		}
	}
	scope := service.Scope
	var err error
	evidence := result.Evidence[0]
	if evidence.ProviderSourceID != scope.Source.ID || evidence.ProviderID != scope.Source.ProviderID ||
		evidence.Endpoint != scope.Source.Endpoint || evidence.ConfigurationIdentity != scope.Source.ConfigurationIdentity {
		return retrieval{}, ErrSourceChanged
	}
	if result.Recovery != nil || len(result.AlbumFirst) != 0 {
		if err := service.Cache.CheckRecoveryDependencies(ctx, *result.CanonicalDependencies); err != nil {
			return retrieval{}, fmt.Errorf("%w: canonical dependencies changed: %w", ErrIncomplete, err)
		}
	} else if result.CanonicalDependencies != nil {
		deps := result.CanonicalDependencies
		if deps.Scope.ProviderSourceID != scope.Source.ID || deps.Scope.ConfigurationIdentity != scope.Source.ConfigurationIdentity {
			return retrieval{}, ErrSourceChanged
		}
		keys := make([]persistence.MatchingCanonicalKey, 0, len(deps.Entities))
		for _, ref := range deps.Entities {
			keys = append(keys, persistence.MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID})
		}
		artists := make([]string, 0, len(deps.Discographies))
		for _, ref := range deps.Discographies {
			artists = append(artists, ref.ArtistMBID)
		}
		data, err := service.Cache.ReadCanonicalMatchingData(ctx, deps.Scope, keys, artists)
		if err != nil {
			return retrieval{}, fmt.Errorf("%w: read canonical dependencies: %v", ErrIncomplete, err)
		}
		if result.Reason == CatalogNoResults && (len(data.Discographies) != 1 || len(data.Discographies[0].ReleaseKeys) != 0) {
			return retrieval{}, ErrIncomplete
		}
		if len(data.Missing) != 0 || len(data.MissingDiscographies) != 0 || !reflect.DeepEqual(data.Dependencies, *deps) {
			return retrieval{}, fmt.Errorf("%w: canonical dependencies changed", ErrIncomplete)
		}
	}
	if result.NoResult {
		return retrieval{
			Candidates: shared.Candidates{AlbumFirst: result.AlbumFirst, Recovery: result.Recovery,
				Evidence: result.Evidence, NoResult: true, Reason: result.Reason, CanonicalDependencies: result.CanonicalDependencies,
				CanonicalScoringDependencies: result.CanonicalScoringDependencies},
		}, nil
	}
	if len(result.CacheKeys) == 0 {
		return retrieval{}, fmt.Errorf("%w: accepted cache keys are missing", ErrIncomplete)
	}

	if result.CanonicalScoringDependencies == nil {
		return retrieval{}, ErrIncomplete
	}
	snapshot, err := service.Cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, evidence.Endpoint, evidence.ConfigurationIdentity, evidence.ReleaseKeys, result.CacheKeys)
	if err != nil {
		return retrieval{}, fmt.Errorf("%w: read canonical scoring snapshot: %v", ErrIncomplete, err)
	}
	if err := requireRecordingCards(snapshot); err != nil {
		return retrieval{}, err
	}
	if !reflect.DeepEqual(snapshot.CanonicalDependencies, result.CanonicalScoringDependencies) {
		return retrieval{}, fmt.Errorf("%w: canonical scoring dependencies changed", ErrIncomplete)
	}
	for _, key := range result.CacheKeys {
		response := snapshot.Responses[key]
		if response == nil || len(response.Payload) == 0 {
			return retrieval{}, fmt.Errorf("%w: accepted response %q changed", ErrIncomplete, key)
		}
	}
	if err := validateLocalAlbumFirstDirectLookup(result.AlbumFirst, snapshot); err != nil {
		return retrieval{}, err
	}
	snapshot.SearchScores = result.SearchScores
	if err := validateLocalRecheckShortlist(snapshot, result.Shortlist); err != nil {
		return retrieval{}, err
	}
	revision, err := persistence.MatchingLocalRecheckProviderRevision(snapshot)
	if err != nil {
		return retrieval{}, err
	}
	if revision != evidence.AcceptedProjectionRevision {
		return retrieval{}, fmt.Errorf("%w: accepted projection changed", ErrIncomplete)
	}
	return retrieval{
		Snapshot: snapshot, Candidates: shared.Candidates{AlbumFirst: result.AlbumFirst, Recovery: result.Recovery, Shortlist: result.Shortlist, CacheKeys: result.CacheKeys,
			SearchKeys: result.SearchKeys, Evidence: result.Evidence, Reason: result.Reason, CanonicalDependencies: result.CanonicalDependencies,
			CanonicalScoringDependencies: result.CanonicalScoringDependencies},
	}, nil
}

// ValidateArtistWitness binds each outcome to the observations available
// at that step. Only a proved empty artist search has no canonical card.
func ValidateArtistWitness(result Continuation) error {
	if len(result.Evidence) != 1 || len(result.SearchKeys) != 0 || len(result.SearchScores) != 0 {
		return ErrIncomplete
	}
	stage := result.Evidence[0]
	if len(stage.QueryKeys) != 1 || !isArtistSearchKey(stage.QueryKeys[0]) || stage.ReleaseLookupKey != "" || len(stage.PageKeys) != 0 ||
		!slices.Equal(result.Shortlist, stage.ReleaseKeys) || !slices.Equal(result.CacheKeys, stage.HydrationKeys) ||
		len(result.Shortlist) != len(result.CacheKeys) || result.NoResult != (len(result.Shortlist) == 0) ||
		result.NoResult != (result.CanonicalScoringDependencies == nil) {
		return ErrIncomplete
	}
	deps := result.CanonicalDependencies
	if result.NoResult && result.Reason == ArtistNoResults && deps == nil {
		return nil
	}
	if deps == nil || deps.Scope.ProviderSourceID != stage.ProviderSourceID || deps.Scope.ConfigurationIdentity != stage.ConfigurationIdentity ||
		len(deps.Entities) == 0 || deps.Entities[0].Kind != "artist" || deps.Entities[0].Absent {
		return ErrIncomplete
	}
	if _, err := persistence.MergeMatchingCanonicalDependencies(*deps); err != nil {
		return ErrIncomplete
	}
	if result.NoResult && result.Reason == ArtistNotFit && len(deps.Entities) == 1 && len(deps.Discographies) == 0 {
		return nil
	}
	if len(deps.Discographies) != 1 || deps.Discographies[0].ArtistMBID != deps.Entities[0].MBID {
		return ErrIncomplete
	}
	if result.NoResult {
		if result.Reason != CatalogNoResults || len(deps.Entities) != 1 {
			return ErrIncomplete
		}
		return nil
	}
	if result.Reason != "" || len(result.Shortlist) != min(len(deps.Entities)-1, persistence.MatchingReleaseShortlistLimit) || !Compatible(deps, result.CanonicalScoringDependencies) {
		return ErrIncomplete
	}
	releases := make(map[string]bool, len(deps.Entities)-1)
	for _, ref := range deps.Entities[1:] {
		if ref.Kind != "release" {
			return ErrIncomplete
		}
		releases[ref.MBID] = true
	}
	for i, id := range result.Shortlist {
		if !releases[id] || result.CacheKeys[i] != LookupKey("release", id) || i > 0 && result.Shortlist[i-1] >= id {
			return ErrIncomplete
		}
	}
	return nil
}
