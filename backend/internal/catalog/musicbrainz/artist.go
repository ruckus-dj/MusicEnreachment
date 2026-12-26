package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	shared "github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

func (service *Catalog) retrieve(
	ctx context.Context,
	members []persistence.MatchingAcquisitionCapturedMember,
	scope *Scope,
) (retrieval, error) {
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return retrieval{}, err
	}
	plan, query := Plan(tags, members)
	if query == "" {
		return service.album(ctx, members, plan, scope)
	}
	result, err := service.retrieveMatchingArtistCatalog(ctx, members, query, scope)
	if err != nil {
		return retrieval{}, err
	}
	if result.NoResult && result.Reason == ArtistNoResults {
		if err := service.recoverLocalSearch(ctx, scope, members, &result); err != nil {
			return retrieval{}, err
		}
	}
	if err := sealLocalRecheckProviderRevision(&result); err != nil {
		return retrieval{}, err
	}
	return result, nil
}

func sealLocalRecheckProviderRevision(result *retrieval) error {
	if len(result.Evidence) != 1 {
		return ErrIncomplete
	}
	revision, err := persistence.MatchingLocalRecheckProviderRevision(result.Snapshot)
	if err != nil {
		return err
	}
	result.Evidence[0].AcceptedProjectionRevision = revision
	return nil
}

func (service *Catalog) retrieveMatchingArtistCatalog(ctx context.Context, members []persistence.MatchingAcquisitionCapturedMember, query string, scope *Scope) (retrieval, error) {
	discovery, err := service.discoverArtist(ctx, members, query, scope)
	if err != nil {
		return retrieval{}, err
	}
	result, err := service.finishLocalRecheckRetrieval(ctx, discovery.Shortlist, discovery.Discovery, discovery.Reason, scope)
	if err != nil {
		return retrieval{}, err
	}
	if len(discovery.Shortlist) != 0 {
		if !Compatible(discovery.CanonicalDependencies, result.Snapshot.CanonicalDependencies) {
			return retrieval{}, fmt.Errorf("%w: canonical shortlist changed during scoring snapshot", ErrIncomplete)
		}
		result.CanonicalScoringDependencies = result.Snapshot.CanonicalDependencies
	}
	result.CanonicalDependencies = discovery.CanonicalDependencies
	return result, nil
}

// DiscoverArtistCatalog contributes the original artist shortlist to a larger
// search. Hydration belongs to the caller, after collecting all editions.
func (service *Catalog) DiscoverArtistCatalog(ctx context.Context, members []domain.CatalogMember, query string) (AlbumReceipt, error) {
	result, err := service.discoverArtist(ctx, members, query, service.Scope)
	if err != nil {
		return AlbumReceipt{}, err
	}
	key := artistSearchKey(strings.TrimSpace(query))
	payload := result.Discovery[key]
	if result.Reason == ArtistNoResults {
		result.Recovery, result.CanonicalDependencies, err = service.discoverRecovery(ctx, service.Scope, members, key, payload)
		if err != nil {
			return AlbumReceipt{}, err
		}
		if result.Recovery != nil {
			if result.Recovery.Truncated {
				return AlbumReceipt{}, ErrIncomplete
			}
			result.Shortlist = result.Recovery.Shortlist
		}
	}
	ids := append([]string{}, result.Shortlist...)
	slices.Sort(ids)
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	return AlbumReceipt{Key: key, Digest: digest, ReleaseIDs: ids, Artist: &policy.ArtistCatalogEvidence{
		Key: key, Digest: digest, Reason: result.Reason, Dependencies: result.CanonicalDependencies, Recovery: result.Recovery,
	}}, nil
}

func (service *Catalog) discoverArtist(ctx context.Context, members []domain.CatalogMember, query string, scope *Scope) (retrieval, error) {
	searchKey := artistSearchKey(strings.TrimSpace(query))
	response, err := service.Transport.SearchArtists(ctx, scope, query, 0, 1)
	if err != nil {
		return retrieval{}, fmt.Errorf("search MusicBrainz artist: %w", err)
	}
	expected := map[string][]byte{searchKey: response.Raw}
	artistID, err := TopArtist(response.Raw)
	if err != nil {
		return retrieval{}, err
	}
	if artistID == "" {
		return retrieval{Discovery: expected, Candidates: shared.Candidates{Reason: ArtistNoResults}}, nil
	}
	artistData, fits, err := service.matchingCatalogArtistFit(ctx, scope, members, artistID)
	if err != nil {
		return retrieval{}, err
	}
	if !fits {
		return retrieval{Discovery: expected, Candidates: shared.Candidates{Reason: ArtistNotFit, CanonicalDependencies: &artistData.Dependencies}}, nil
	}

	key := persistence.ArtistDiscographyKey{
		ProviderSourceID: scope.Source.ID, ConfigurationIdentity: scope.Source.ConfigurationIdentity, ArtistMBID: artistID,
	}
	catalog, err := service.Transport.Discography(ctx, key, service.force)
	if err != nil {
		if errors.Is(err, persistence.ErrArtistDiscographyBusy) || errors.Is(err, ErrInvalidArtistDiscographyEvidence) {
			return retrieval{}, fmt.Errorf("%w: %w", ErrIncomplete, err)
		}
		return retrieval{}, fmt.Errorf("ensure MusicBrainz artist catalog: %w", err)
	}
	if catalog == nil || catalog.Key != key {
		return retrieval{}, fmt.Errorf("%w: artist catalog source changed", ErrIncomplete)
	}
	canonicalScope := artistData.Dependencies.Scope
	artistKey := persistence.MatchingCanonicalKey{Kind: "artist", MBID: artistID}
	keys := []persistence.MatchingCanonicalKey{artistKey}
	for _, id := range catalog.ReleaseKeys {
		keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
	}
	data, err := service.Cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, []string{artistID})
	if err != nil {
		return retrieval{}, err
	}
	missingHeaders := data.Missing
	if service.force {
		missingHeaders = keys[1:]
	}
	for _, missing := range missingHeaders {
		if missing.Kind != "release" {
			return retrieval{}, ErrIncomplete
		}
		if _, err := service.lookupRelease(ctx, scope, missing.MBID, false); err != nil {
			return retrieval{}, fmt.Errorf("look up MusicBrainz release %s: %w", missing.MBID, err)
		}
	}
	data, err = service.Cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, []string{artistID})
	if err != nil {
		return retrieval{}, err
	}
	if len(data.Missing) != 0 || len(data.MissingDiscographies) != 0 || len(data.Discographies) != 1 ||
		data.Discographies[0].Key != catalog.Key || data.Discographies[0].ContentRevision != catalog.ContentRevision ||
		!slices.Equal(catalog.ReleaseKeys, data.Discographies[0].ReleaseKeys) ||
		len(data.Dependencies.Entities) == 0 || len(artistData.Dependencies.Entities) != 1 || data.Dependencies.Entities[0] != artistData.Dependencies.Entities[0] {
		return retrieval{}, ErrIncomplete
	}
	if len(catalog.ReleaseKeys) == 0 {
		return retrieval{Discovery: expected, Candidates: shared.Candidates{Reason: CatalogNoResults, CanonicalDependencies: &data.Dependencies}}, nil
	}
	shortlist, err := RankDiscography(members, catalog.ReleaseKeys, data.Entities)
	if err != nil {
		return retrieval{}, fmt.Errorf("rank MusicBrainz release shortlist: %w", err)
	}
	return retrieval{Discovery: expected, Candidates: shared.Candidates{Shortlist: shortlist, CanonicalDependencies: &data.Dependencies}}, nil
}

func Compatible(a, b *persistence.MatchingCanonicalDependencies) bool {
	if a == nil || b == nil || a.Scope != b.Scope {
		return false
	}
	refs := make(map[persistence.MatchingCanonicalKey]persistence.MatchingCanonicalEntityRef, len(a.Entities))
	for _, ref := range a.Entities {
		refs[persistence.MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}] = ref
	}
	for _, ref := range b.Entities {
		if previous, ok := refs[persistence.MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}]; ok && previous != ref {
			return false
		}
	}
	return true
}

func DiscographyHeaders(catalog *persistence.ArtistDiscographySnapshot) ([]MatchingReleaseHeader, error) {
	headers := make([]MatchingReleaseHeader, 0, len(catalog.ReleaseHints))
	for _, hint := range catalog.ReleaseHints {
		id, err := CanonicalMBID(hint.ReleaseID)
		if err != nil || hint.TrackCount != nil && *hint.TrackCount < 0 {
			return nil, fmt.Errorf("%w: invalid artist catalog release hint", ErrIncomplete)
		}
		headers = append(headers, MatchingReleaseHeader{
			MatchingRetrievalCandidate: MatchingRetrievalCandidate{
				ID: id, Title: domain.ReleaseTitle(hint.Title, hint.Disambiguation), Disambiguation: hint.Disambiguation, Date: hint.Date,
				ArtistCredit: hint.ArtistCredit, ArtistCredits: hint.ArtistCredits, CatalogNumbers: hint.CatalogNumbers,
			},
			PositionCount: hint.TrackCount,
		})
	}
	if err := ValidateHeaderKeys(catalog.ReleaseKeys, headers); err != nil {
		return nil, fmt.Errorf("%w: artist catalog release hints do not match membership", ErrIncomplete)
	}
	return headers, nil
}

func (service *Catalog) finishLocalRecheckRetrieval(ctx context.Context, shortlist []string, expected map[string][]byte, noResult string, scope *Scope) (retrieval, error) {
	shortlist = append([]string(nil), shortlist...)
	sort.Strings(shortlist)
	evidence := persistence.MatchingProviderLayoutEvidence{SchemaVersion: persistence.MatchingProviderLayoutEvidenceVersion}
	for key := range expected {
		evidence.QueryKeys = append(evidence.QueryKeys, key)
	}
	sort.Strings(evidence.QueryKeys)
	var snapshot persistence.ProviderMatchingSnapshot
	var err error
	if noResult == "" {
		// Both modes need direct recording cards. Keep the final checked snapshot
		// so later reads cannot silently substitute a different set of recordings.
		snapshot, err = service.HydrateShortlist(ctx, scope, shortlist)
	} else {
		snapshot, err = service.Cache.GetMusicBrainzMatchingSnapshot(ctx, scope.Source.Endpoint, scope.Config.Identity, nil, nil)
	}
	if err != nil {
		return retrieval{}, err
	}
	if snapshot.Source.ID != scope.Source.ID || snapshot.Source.ProviderID != scope.Source.ProviderID {
		return retrieval{}, ErrSourceChanged
	}
	for _, id := range shortlist {
		evidence.HydrationKeys = append(evidence.HydrationKeys, LookupKey("release", id))
	}
	evidence.ProviderSourceID, evidence.ProviderID = snapshot.Source.ID, snapshot.Source.ProviderID
	evidence.Namespace, evidence.Endpoint = snapshot.Source.Namespace, snapshot.Source.Endpoint
	evidence.ConfigurationIdentity, evidence.AcceptedProjectionRevision = scope.Config.Identity, snapshot.AcceptedProjectionRevision
	evidence.ReleaseKeys = shortlist
	return retrieval{
		Snapshot: snapshot, Discovery: expected, Candidates: shared.Candidates{Shortlist: shortlist, CacheKeys: evidence.HydrationKeys, NoResult: noResult != "",
			Reason: noResult, Evidence: []persistence.MatchingProviderLayoutEvidence{evidence}},
	}, nil
}

func validateLocalRecheckShortlist(snapshot persistence.ProviderMatchingSnapshot, shortlist []string) error {
	if len(snapshot.Releases) != len(shortlist) {
		return fmt.Errorf("%w: shortlisted releases have no complete hydrated tracklist", ErrIncomplete)
	}
	hydrated := make(map[string]struct{}, len(snapshot.Releases))
	for _, release := range snapshot.Releases {
		if !release.Complete {
			return fmt.Errorf("%w: shortlisted release %q is incomplete", ErrIncomplete, release.ProviderKey)
		}
		hydrated[release.ProviderKey] = struct{}{}
	}
	for _, releaseID := range shortlist {
		if _, ok := hydrated[releaseID]; !ok {
			return fmt.Errorf("%w: shortlisted release %q is missing", ErrIncomplete, releaseID)
		}
	}
	return nil
}

func ArtistQuery(members []persistence.MatchingAcquisitionCapturedMember) (string, error) {
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return "", fmt.Errorf("project Local recheck capture tags: %w", err)
	}
	_, query := Plan(tags, members)
	return query, nil
}

// TopArtist returns an empty identity only for a proved empty first page.
func TopArtist(payload []byte) (string, error) {
	var page struct {
		Artists *[]json.RawMessage `json:"artists"`
	}
	if json.Unmarshal(payload, &page) != nil || page.Artists == nil {
		return "", fmt.Errorf("%w: accepted artist search is malformed", ErrIncomplete)
	}
	if len(*page.Artists) == 0 {
		if !policy.EmptyInitialArtistPage(payload) {
			return "", fmt.Errorf("%w: inconsistent empty artist search page", ErrIncomplete)
		}
		return "", nil
	}
	var top struct {
		ID string `json:"id"`
	}
	if json.Unmarshal((*page.Artists)[0], &top) != nil {
		return "", ErrIncomplete
	}
	id, err := CanonicalMBID(top.ID)
	if err != nil || !ValidMBID(id) {
		return "", fmt.Errorf("%w: invalid top artist", ErrIncomplete)
	}
	return id, nil
}
