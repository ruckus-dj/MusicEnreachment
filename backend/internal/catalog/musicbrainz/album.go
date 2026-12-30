package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

const AlbumNoCandidates = "album_first_no_candidates"

// Keep discovery run-owned. Shared search responses can be refreshed without
// changing the accepted candidate universe or contributing to its pair scores.
type AlbumReceipt = catalog.AlbumReceipt

func (service *Catalog) album(
	ctx context.Context,
	members []persistence.MatchingAcquisitionCapturedMember,
	plan policy.TypedFallbackQueryPlan, scope *Scope,
) (retrieval, error) {
	var result retrieval
	var err error
	if len(plan.Stages) == 0 {
		// Missing query evidence is not a successful empty provider response.
		// Keep the Local veto and store a retryable failure, not a continuation.
		return result, fmt.Errorf("%w: no usable album-first query", ErrIncomplete)
	}

	for _, stage := range plan.Stages {
		var receipt AlbumReceipt
		if stage.Kind == policy.ArtistCatalogStage {
			receipt, err = service.DiscoverArtistCatalog(ctx, members, stage.Query)
		} else {
			receipt, err = service.retrieveLocalAlbumFirstStage(ctx, scope, stage)
		}
		if err != nil {
			return retrieval{}, err
		}
		result.AlbumFirst = append(result.AlbumFirst, receipt)
	}
	evidence := AlbumEvidence(result.AlbumFirst)
	evidence.SchemaVersion = persistence.MatchingProviderLayoutEvidenceVersion
	evidence.ProviderSourceID, evidence.ProviderID = scope.Source.ID, scope.Source.ProviderID
	evidence.Namespace, evidence.Endpoint = scope.Source.Namespace, scope.Source.Endpoint
	evidence.ConfigurationIdentity = scope.Source.ConfigurationIdentity
	result.Evidence = []persistence.MatchingProviderLayoutEvidence{evidence}
	result.Shortlist, result.CacheKeys = evidence.ReleaseKeys, evidence.HydrationKeys
	if len(result.Shortlist) == 0 {
		result.NoResult, result.Reason = true, AlbumNoCandidates
		result.Snapshot, err = service.Cache.GetCanonicalMusicBrainzMatchingSnapshot(
			ctx, scope.Source.Endpoint, scope.Source.ConfigurationIdentity, nil, nil,
		)
	} else {
		result.Snapshot, err = service.hydrateRecoveryUniverse(ctx, scope, result.Shortlist)
	}
	if err != nil {
		return retrieval{}, fmt.Errorf("hydrate Local recheck release universe: %w", err)
	}
	if result.Snapshot.CanonicalDependencies == nil {
		return retrieval{}, ErrIncomplete
	}
	if err := validateLocalAlbumFirstDirectLookup(result.AlbumFirst, result.Snapshot); err != nil {
		return retrieval{}, err
	}
	result.Snapshot.SearchScores = nil
	result.CanonicalScoringDependencies = result.Snapshot.CanonicalDependencies
	result.CanonicalDependencies, err = albumDependencies(result.AlbumFirst, result.CanonicalScoringDependencies)
	if err != nil {
		return retrieval{}, err
	}
	if err := sealLocalRecheckProviderRevision(&result); err != nil {
		return retrieval{}, err
	}
	return result, nil
}

func albumDependencies(receipts []AlbumReceipt, scoring *persistence.MatchingCanonicalDependencies) (*persistence.MatchingCanonicalDependencies, error) {
	if scoring == nil {
		return nil, ErrIncomplete
	}
	if len(receipts) != 0 {
		if a := receipts[len(receipts)-1].Artist; a != nil && a.Dependencies != nil {
			merged, err := persistence.MergeMatchingCanonicalDependencies(*a.Dependencies, *scoring)
			if err != nil {
				return nil, ErrIncomplete
			}
			return &merged, nil
		}
	}
	return scoring, nil
}

func AlbumPlan(members []persistence.MatchingAcquisitionCapturedMember) (policy.TypedFallbackQueryPlan, error) {
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return policy.TypedFallbackQueryPlan{}, err
	}
	plan, artist := Plan(tags, members)
	if artist != "" {
		return policy.TypedFallbackQueryPlan{}, ErrIncomplete
	}
	return plan, nil
}

func (service *Catalog) retrieveLocalAlbumFirstStage(
	ctx context.Context,
	scope *Scope,
	stage policy.TypedFallbackQueryStage,
) (AlbumReceipt, error) {
	kind, key, ok := StageKey(stage)
	if !ok {
		return AlbumReceipt{}, ErrIncomplete
	}
	var (
		payload []byte
		ids     []string
		err     error
	)
	if kind == "provider_release_lookup" {
		lookup, acceptMiss := persistence.WithPublishedReleaseLookup(ctx)
		payload, err = service.lookupRelease(lookup, scope, stage.Query, true)
		if errors.Is(err, musicbrainz.ErrEntityNotFound) {
			payload, err = persistence.MatchingFallbackReleaseLookupMiss(stage.Query), nil
			acceptMiss()
		}
		if err != nil {
			return AlbumReceipt{}, err
		}
		ids, err = persistence.MatchingFallbackReleaseLookupIDs(stage.Query, payload)
	} else {
		page, fetchErr := service.Transport.Search(ctx, scope, kind, stage.Query, stage.Offset, stage.Limit)
		if fetchErr != nil {
			return AlbumReceipt{}, fetchErr
		}
		payload = page.Raw
		ids, err = persistence.FallbackSearchReleaseIDs(kind, payload)
	}
	if err != nil {
		return AlbumReceipt{}, fmt.Errorf("%w: invalid stage %q: %w",
			ErrIncomplete, stage.Kind, err)
	}
	digest, err := localAlbumFirstPayloadDigest(payload)
	if err != nil {
		return AlbumReceipt{}, err
	}
	return AlbumReceipt{Key: key, Digest: digest, ReleaseIDs: ids}, nil
}

func localAlbumFirstPayloadDigest(payload []byte) (string, error) {
	data, err := CanonicalJSON(payload)
	if err != nil {
		return "", fmt.Errorf("%w: invalid album-first discovery payload: %w", ErrIncomplete, err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func AlbumEvidence(receipts []AlbumReceipt) persistence.MatchingProviderLayoutEvidence {
	var evidence persistence.MatchingProviderLayoutEvidence
	ids := make(map[string]struct{})
	for _, receipt := range receipts {
		if receipt.Artist != nil && receipt.Artist.Recovery != nil {
			evidence.QueryKeys = append(evidence.QueryKeys, queryKeys(receipt.Artist.Recovery)...)
		}
		if IsReleaseLookupKey(receipt.Key) {
			// A direct lookup gets its own receipt. The persistence shape
			// exposes it as a separate field only when it was the sole query.
			if len(receipts) == 1 {
				evidence.ReleaseLookupKey = receipt.Key
			}
		} else {
			evidence.QueryKeys = append(evidence.QueryKeys, receipt.Key)
		}
		for _, id := range receipt.ReleaseIDs {
			ids[id] = struct{}{}
		}
	}
	evidence.ReleaseKeys = slices.Sorted(maps.Keys(ids))
	if len(receipts) > 1 && len(evidence.ReleaseKeys) == 0 && len(evidence.QueryKeys) == 0 {
		// Multiple direct misses have no hydration keys. Their negative
		// receipts still prove that discovery completed.
		for _, receipt := range receipts {
			evidence.QueryKeys = append(evidence.QueryKeys, receipt.Key)
		}
	}
	for _, id := range evidence.ReleaseKeys {
		evidence.HydrationKeys = append(evidence.HydrationKeys, LookupKey("release", id))
	}
	slices.Sort(evidence.QueryKeys)
	evidence.QueryKeys = slices.Compact(evidence.QueryKeys)
	return evidence
}

func ValidateAlbumContinuation(result Continuation) error {
	if result.Recovery != nil || len(result.Evidence) != 1 || len(result.SearchKeys) != 0 || len(result.SearchScores) != 0 {
		return ErrIncomplete
	}
	for i, receipt := range result.AlbumFirst {
		digest, err := hex.DecodeString(receipt.Digest)
		if err != nil || len(digest) != sha256.Size {
			return ErrIncomplete
		}
		for j, id := range receipt.ReleaseIDs {
			canonical, err := CanonicalMBID(id)
			if err != nil || canonical != id || (j > 0 && receipt.ReleaseIDs[j-1] >= id) {
				return ErrIncomplete
			}
		}
		if a := receipt.Artist; a != nil {
			if i == 0 || i != len(result.AlbumFirst)-1 || !isArtistSearchKey(receipt.Key) || a.Key != receipt.Key ||
				a.Digest != receipt.Digest || !persistence.ValidArtistCatalogEvidence(a, receipt.ReleaseIDs) {
				return ErrIncomplete
			}
		} else if kind, id, direct := CutLookupKey(receipt.Key); direct && kind == "release" {
			canonical, err := CanonicalMBID(id)
			if err != nil || !ValidMBID(id) || canonical != id || len(receipt.ReleaseIDs) > 1 ||
				i > 0 && (!IsReleaseLookupKey(result.AlbumFirst[i-1].Key) || result.AlbumFirst[i-1].Key >= receipt.Key) ||
				(len(receipt.ReleaseIDs) == 1 && receipt.ReleaseIDs[0] != id) {
				return ErrIncomplete
			}
			if len(receipt.ReleaseIDs) == 0 {
				// A direct miss is a specific accepted 404, never an absent cache entry.
				expected, err := localAlbumFirstPayloadDigest(persistence.MatchingFallbackReleaseLookupMiss(id))
				if err != nil || expected != receipt.Digest {
					return ErrIncomplete
				}
			}
		} else if !isAlbumSearchKey(receipt.Key) {
			return ErrIncomplete
		}
	}
	expected := AlbumEvidence(result.AlbumFirst)
	evidence := result.Evidence[0]
	if !slices.Equal(expected.QueryKeys, evidence.QueryKeys) || expected.ReleaseLookupKey != evidence.ReleaseLookupKey ||
		!slices.Equal(expected.ReleaseKeys, evidence.ReleaseKeys) || !slices.Equal(expected.ReleaseKeys, result.Shortlist) ||
		!slices.Equal(expected.HydrationKeys, evidence.HydrationKeys) || !slices.Equal(expected.HydrationKeys, result.CacheKeys) ||
		len(evidence.PageKeys) != 0 || result.NoResult != (len(result.Shortlist) == 0) ||
		(result.NoResult && result.Reason != AlbumNoCandidates) || (!result.NoResult && result.Reason != "") {
		return ErrIncomplete
	}
	deps, err := albumDependencies(result.AlbumFirst, result.CanonicalScoringDependencies)
	if err != nil || !reflect.DeepEqual(result.CanonicalDependencies, deps) ||
		result.CanonicalDependencies.Scope.ProviderSourceID != evidence.ProviderSourceID ||
		result.CanonicalDependencies.Scope.ConfigurationIdentity != evidence.ConfigurationIdentity {
		return ErrIncomplete
	}
	return nil
}

func validateLocalAlbumFirstDirectLookup(receipts []AlbumReceipt, snapshot persistence.ProviderMatchingSnapshot) error {
	for _, direct := range receipts {
		if !IsReleaseLookupKey(direct.Key) || len(direct.ReleaseIDs) == 0 {
			continue
		}
		response := snapshot.Responses[direct.Key]
		if response == nil {
			return ErrIncomplete
		}
		digest, err := localAlbumFirstPayloadDigest(response.Payload)
		if err != nil || digest != direct.Digest {
			return fmt.Errorf("%w: accepted direct release lookup changed", ErrIncomplete)
		}
	}
	return nil
}

func ValidateAlbumTarget(
	members []persistence.MatchingAcquisitionCapturedMember, receipts []AlbumReceipt,
) error {
	plan, err := AlbumPlan(members)
	if err != nil || len(plan.Stages) != len(receipts) {
		return ErrIncomplete
	}
	for i, stage := range plan.Stages {
		if stage.Kind == policy.ArtistCatalogStage {
			a := receipts[i].Artist
			if a == nil || receipts[i].Key != artistSearchKey(stage.Query) {
				return ErrIncomplete
			}
			if a.Recovery != nil {
				return ValidateRecoveryTarget(members, a.Recovery)
			}
			if a.Reason == ArtistNoResults {
				tags, err := persistence.MatchingCapturedTagSets(members)
				if err != nil || len(policy.PlanRecoverySearch(policy.RecoveryEmpty, tags)) != 0 {
					return ErrIncomplete
				}
			}
			continue
		}
		_, key, ok := StageKey(stage)
		if !ok || key != receipts[i].Key {
			return ErrIncomplete
		}
	}
	return nil
}
