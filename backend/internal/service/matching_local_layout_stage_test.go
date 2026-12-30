package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	localcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/local"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type matchingLocalLayoutStageRepository struct {
	headers      catalogdb.MatchingLocalSelectionCatalog
	layouts      map[uuid.UUID]catalogdb.MatchingRelease
	digest       string
	hydrated     []uuid.UUID
	hydrateCalls int
}

func (repository *matchingLocalLayoutStageRepository) ReadMatchingLocalSelection(
	_ context.Context, selectReleases func([]catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error),
) (catalogdb.MatchingLocalSelection, error) {
	releaseIDs, err := selectReleases(repository.headers.Headers)
	if err != nil {
		return catalogdb.MatchingLocalSelection{}, err
	}
	result := catalogdb.MatchingLocalSelection{HeaderDigest: repository.headers.Digest}
	if len(releaseIDs) == 0 {
		return result, nil
	}
	repository.hydrateCalls++
	repository.hydrated = append([]uuid.UUID(nil), releaseIDs...)
	releases := make([]catalogdb.MatchingRelease, 0, len(releaseIDs))
	for _, releaseID := range releaseIDs {
		release, ok := repository.layouts[releaseID]
		if !ok {
			return catalogdb.MatchingLocalSelection{}, fmt.Errorf("unexpected Local hydration of %s", releaseID)
		}
		releases = append(releases, release)
	}
	result.Layouts = catalogdb.MatchingLocalSelectionSnapshot{Releases: releases, Digest: repository.digest}
	return result, nil
}

func checkCatalogGraph(t *testing.T, provider catalog.CatalogProvider, result catalog.Candidates, code, name string) {
	t.Helper()
	if provider.Code() != code || provider.Name() != name || len(result.Releases) == 0 || len(result.Releases) != len(result.Shortlist) {
		t.Fatalf("invalid %s catalog selection", code)
	}
	for i, release := range result.Releases {
		if release.Key().Key != result.Layouts[i].ProviderKey {
			t.Fatal("release detached from its evidence")
		}
		if _, err := release.ArtistCredits(); err != nil {
			t.Fatal(err)
		}
		tracks, err := release.Tracks()
		if err != nil || len(tracks) == 0 {
			t.Fatalf("missing tracks: %v", err)
		}
		for _, track := range tracks {
			recording, err := track.Recording()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := recording.ArtistCredits(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestMatchingLocalCatalogSnapshotServiceCalculateLayoutHydratesOnlyShortlist(t *testing.T) {
	t.Parallel()
	root := uuid.New()
	firstFile, secondFile := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	captures := []persistence.IncomingGroupingCapture{
		matchingLayoutRecheckCapture(firstFile, root, "One", 1),
		matchingLayoutRecheckCapture(secondFile, root, "Two", 2),
	}
	providerKey := func(index int) string {
		return fmt.Sprintf("00000000-0000-4000-8000-%012d", index)
	}
	header := func(key string, releaseID uuid.UUID, title string) catalogdb.MatchingLocalSelectionHeader {
		return catalogdb.MatchingLocalSelectionHeader{
			ProviderID: uuid.New(), ReleaseID: releaseID, ProviderKey: key, Title: title,
			Credits:       []catalogdb.MatchingReleaseCredit{{Position: 0, Name: "Artist"}},
			PositionCount: 2,
		}
	}

	firstTrack, secondTrack := uuid.New(), uuid.New()
	rankedReleaseIDs := make([]uuid.UUID, 10)
	layouts := make(map[uuid.UUID]catalogdb.MatchingRelease, 10)
	headers := make([]catalogdb.MatchingLocalSelectionHeader, 0, 12)
	for index := 10; index >= 1; index-- {
		rankedReleaseIDs[index-1] = uuid.New()
		headers = append(headers, header(providerKey(index), rankedReleaseIDs[index-1], "Album"))
		first, second := uuid.New(), uuid.New()
		firstTitle, secondTitle := "Banana", "Apricot"
		if index == 1 {
			first, second = firstTrack, secondTrack
			firstTitle, secondTitle = "One", "Two"
		}
		release := matchingLayoutRecheckRelease(providerKey(index), first, second, firstTitle, secondTitle)
		release.ID = rankedReleaseIDs[index-1]
		layouts[release.ID] = release
	}
	// These two headers rank below every populated edition because their album
	// text does not match the frozen captures.
	for index := 11; index <= 12; index++ {
		headers = append(headers, header(providerKey(index), uuid.New(), "Elsewhere"))
	}

	repository := &matchingLocalLayoutStageRepository{
		headers: catalogdb.MatchingLocalSelectionCatalog{
			Headers: headers,
			Digest:  "local-header-digest",
		},
		layouts: layouts,
		digest:  "local-layout-digest",
	}
	provider := localcatalog.Catalog{Repository: repository}
	service := NewMatchingLocalCatalogSnapshotService(provider)
	store := &reconcileOutageFallbackStub{}
	attempt := &localComparison{store: store, group: uuid.New(), generation: 1}
	stage, err := service.CalculateLayout(t.Context(), captures, 0.99, attempt)
	if err != nil {
		t.Fatal(err)
	}
	if store.comparisons != 1 {
		t.Fatal("ordinary shortlist bypassed comparison admission")
	}
	if repository.hydrateCalls != 1 {
		t.Fatalf("hydration calls = %d, want 1", repository.hydrateCalls)
	}
	if !slices.Equal(repository.hydrated, rankedReleaseIDs) {
		t.Fatalf("hydrated release IDs = %v, want the ten ranked headers %v", repository.hydrated, rankedReleaseIDs)
	}
	if !slices.Equal(stage.ReleaseIDs, rankedReleaseIDs) {
		t.Fatalf("stage release IDs = %v, want %v", stage.ReleaseIDs, rankedReleaseIDs)
	}
	if stage.HeaderDigest != "local-header-digest" || stage.LayoutDigest != "local-layout-digest" {
		t.Fatalf("stage digests = %q / %q", stage.HeaderDigest, stage.LayoutDigest)
	}
	if stage.Stage.Decision.Status != MatchingLayoutSelectionSelected ||
		stage.Stage.ProviderReleaseID == nil || *stage.Stage.ProviderReleaseID != rankedReleaseIDs[0] {
		t.Fatalf("selected layout = %+v, want complete release %s", stage.Stage.Decision, rankedReleaseIDs[0])
	}
	expectedTracks := map[domain.MediaVariantID]uuid.UUID{firstFile: firstTrack, secondFile: secondTrack}
	if len(stage.Stage.Assignments) != len(expectedTracks) {
		t.Fatalf("selected layout has %d assignments, want %d", len(stage.Stage.Assignments), len(expectedTracks))
	}
	gotTracks := make(map[domain.MediaVariantID]uuid.UUID, len(stage.Stage.Assignments))
	for _, assignment := range stage.Stage.Assignments {
		gotTracks[assignment.FileMemberID] = assignment.ProviderTrackID
	}
	if !maps.Equal(gotTracks, expectedTracks) {
		t.Fatalf("selected provider track IDs = %v, want %v", gotTracks, expectedTracks)
	}
	sealed, err := stage.Stage.DurableDecision()
	if err != nil {
		t.Fatal(err)
	}
	ready := []domain.MediaVariantID{firstFile, secondFile}
	projection := []catalogdb.MatchingRelease{layouts[rankedReleaseIDs[0]]}
	if err := sealed.Validate(0.99, ready, projection); err != nil {
		t.Fatalf("validate exact selected layout: %v", err)
	}
	sealed.Assignments = sealed.Assignments[:1]
	if err := sealed.Validate(0.99, ready, projection); err != nil {
		t.Fatalf("validate partial layout: %v", err)
	}
	sealed.Assignments = nil
	if err := sealed.Validate(0.99, ready, projection); err == nil {
		t.Fatal("selected edition without a pair accepted")
	}

	members, err := MatchingLayoutRetrievalMembers(captures[:1])
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []domain.CatalogMode{domain.ForceRefresh, domain.CacheOnly} {
		candidates, err := provider.Candidates(t.Context(), members, mode)
		if err != nil {
			t.Fatal(err)
		}
		checkCatalogGraph(t, provider, candidates, "local", "Local")
		if !slices.Equal(candidates.Local.ReleaseIDs, rankedReleaseIDs) || len(candidates.Releases) != 10 || len(candidates.Shortlist) != 10 {
			t.Fatalf("mode %d: unexpected shortlist %v", mode, candidates.Shortlist)
		}
		for i, key := range candidates.Shortlist {
			if key != providerKey(i+1) || candidates.Releases[i].ID() != rankedReleaseIDs[i] {
				t.Fatalf("mode %d: unexpected release for %q", mode, key)
			}
		}
	}
	// The same malformed winner must stay blocked when the shortlist
	// reaches the changed-edition comparison under a new generation.
	layouts[rankedReleaseIDs[0]].Tracks[0].ID = uuid.Nil
	if _, err := service.CalculateLayout(t.Context(), captures, .99, attempt); err != errLocalScoreFailed {
		t.Fatalf("ordinary comparison failure: %v", err)
	}
	rows := make([]catalogdb.MatchingRelease, 0, len(rankedReleaseIDs))
	for _, id := range rankedReleaseIDs {
		rows = append(rows, layouts[id])
	}
	slices.Reverse(rows)
	next := &localComparison{store: store, group: attempt.group, generation: 2}
	target := persistence.MatchingLayoutTarget{Captures: captures, Threshold: .99}
	if _, err := scoreLocalEditions(t.Context(), target, rows, next); err != errLocalScoreFailed || store.comparisons != 2 {
		t.Fatalf("role change repeated scoring: %v, calls=%d", err, store.comparisons)
	}
	layouts[rankedReleaseIDs[0]].Tracks[0].ID = firstTrack
	if _, err := scoreLocalEditions(t.Context(), target, rows, next); err != nil || store.comparisons != 3 {
		t.Fatalf("lost corrected projection: %v, calls=%d", err, store.comparisons)
	}
	duplicate := captures[0]
	duplicate.WorkID, duplicate.LocationID = uuid.New(), uuid.New()
	duplicate.RelativePath, duplicate.Fingerprint = "duplicate.flac", new("different")
	target.Captures = append(slices.Clone(captures), duplicate)
	conflict, err := scoreLocalEditions(t.Context(), target, rows, next)
	if err != nil || conflict.Stage.Decision.Status != MatchingLayoutSelectionIndeterminate || store.comparisons != 3 {
		t.Fatalf("conflicting fingerprints reached scoring: %+v, %v", conflict, err)
	}
	disabled := provider
	disabled.CheckEnabled = func(context.Context) error { return persistence.ErrCatalogDisabled }
	beforeDisabled := repository.hydrateCalls
	for _, mode := range []domain.CatalogMode{domain.Default, domain.ForceRefresh} {
		if _, err := disabled.Candidates(t.Context(), members, mode); !errors.Is(err, persistence.ErrCatalogDisabled) || repository.hydrateCalls != beforeDisabled {
			t.Fatalf("disabled Local search mode %d: %v", mode, err)
		}
	}
	if _, err := disabled.Candidates(t.Context(), members, domain.CacheOnly); err != nil {
		t.Fatal(err)
	}
	delete(layouts, rankedReleaseIDs[1])
	partial, err := provider.Candidates(t.Context(), members, domain.CacheOnly)
	if err == nil {
		t.Fatal("missing Local hydration returned success")
	}
	if len(partial.Shortlist) != 0 || len(partial.Releases) != 0 || len(partial.Local.ReleaseIDs) != 0 ||
		partial.Local.HeaderDigest != "" || partial.Local.LayoutDigest != "" {
		t.Fatal("failed Local hydration leaked candidates or apply evidence")
	}

	repository.headers.Headers = []catalogdb.MatchingLocalSelectionHeader{header(providerKey(1), uuid.Nil, "Album")}
	calls := repository.hydrateCalls
	if _, err := provider.Candidates(t.Context(), members, domain.Default); err == nil || repository.hydrateCalls != calls {
		t.Fatal("Local shortlist must reject missing release identity before hydration")
	}

	t.Run("empty catalogue hydrates nothing", func(t *testing.T) {
		before := store.comparisons
		empty := &matchingLocalLayoutStageRepository{
			headers: catalogdb.MatchingLocalSelectionCatalog{Digest: "empty-header-digest"},
			layouts: map[uuid.UUID]catalogdb.MatchingRelease{},
		}
		provider.Repository = empty
		stage, err := NewMatchingLocalCatalogSnapshotService(provider).CalculateLayout(t.Context(), captures, 0.99, attempt)
		if err != nil {
			t.Fatal(err)
		}
		if store.comparisons != before || empty.hydrateCalls != 0 || len(stage.ReleaseIDs) != 0 || stage.HeaderDigest != empty.headers.Digest ||
			stage.LayoutDigest != "" || stage.Stage.Decision.Status != MatchingLayoutSelectionNone {
			t.Fatalf("empty catalogue = %+v (hydrated %v)", stage, empty.hydrated)
		}
	})
}
