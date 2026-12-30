package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	mbrepo "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
)

func TestMatchingLocalRecheckContinuationPreservesRunOwnedSearchScores(t *testing.T) {
	member := domain.MediaVariantID{1}
	retrieval := catalog.Candidates{
		SearchKeys: map[domain.MediaVariantID]MatchingSearchKeys{member: {Recording: "recording-search:0:10:query"}},
		CanonicalDependencies: &persistence.MatchingCanonicalDependencies{
			SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
			Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"},
			Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: "00000000-0000-0000-0000-000000000001", ContentRevision: 4}},
			Discographies: []persistence.MatchingCanonicalDiscographyRef{},
		},
		CanonicalScoringDependencies: &persistence.MatchingCanonicalDependencies{
			SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
			Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"},
			Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "recording", MBID: "00000000-0000-0000-0000-000000000002", Absent: true}},
			Discographies: []persistence.MatchingCanonicalDiscographyRef{},
		},
		SearchScores: map[string]map[string]persistence.MatchingSearchScore{
			"recording-search:0:10:query": {
				"recording": {Value: 0, Present: true},
				"missing":   {Present: false},
			},
		},
	}
	encoded, err := json.Marshal(matchingLocalRecheckRetrievalResult(retrieval))
	if err != nil {
		t.Fatal(err)
	}
	var decoded MatchingLocalRecheckRetrievalResult
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.SearchScores, retrieval.SearchScores) {
		t.Fatalf("scores after continuation = %#v, want %#v", decoded.SearchScores, retrieval.SearchScores)
	}
	if !reflect.DeepEqual(decoded.CanonicalDependencies, retrieval.CanonicalDependencies) {
		t.Fatalf("canonical dependencies after continuation = %#v, want %#v", decoded.CanonicalDependencies, retrieval.CanonicalDependencies)
	}
	if !reflect.DeepEqual(decoded.CanonicalScoringDependencies, retrieval.CanonicalScoringDependencies) {
		t.Fatalf("canonical scoring dependencies after continuation = %#v, want %#v", decoded.CanonicalScoringDependencies, retrieval.CanonicalScoringDependencies)
	}
}

func TestLocalCanonicalRefsCompatible(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	ref := persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: "00000000-0000-0000-0000-000000000001", ContentRevision: 1}
	a := &persistence.MatchingCanonicalDependencies{Scope: scope, Entities: []persistence.MatchingCanonicalEntityRef{ref}}
	b := &persistence.MatchingCanonicalDependencies{Scope: scope, Entities: []persistence.MatchingCanonicalEntityRef{ref}}
	if !mbcatalog.Compatible(a, b) {
		t.Fatal("equal references should be compatible")
	}
	b.Entities[0].ContentRevision++
	if mbcatalog.Compatible(a, b) {
		t.Fatal("changed reference should be rejected")
	}
}

func TestLocalRecheckContinuationRequiresItsTargetOwner(t *testing.T) {
	due := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := uuid.New()
	target := &persistence.MatchingLocalRecheckTarget{ID: id, Next: due, Threshold: 0.5, LocalDigest: "digest"}
	witness, err := matchingLocalRecheckWitness(*target)
	if err != nil {
		t.Fatal(err)
	}
	result := MatchingLocalRecheckRetrievalResult{
		NoResult: true,
		Owner:    &MatchingLocalRecheckContinuationOwner{RecheckID: id, Due: due, Target: witness},
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var restored MatchingLocalRecheckRetrievalResult
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if err := validateLocalRecheckContinuationOwner(target, restored.Owner); err != nil {
		t.Fatalf("owned empty result should resume: %v", err)
	}
	if err := validateLocalRecheckContinuationOwner(target, nil); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("missing owner: %v", err)
	}
	target.ID = uuid.New()
	if err := validateLocalRecheckContinuationOwner(target, restored.Owner); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("another target: %v", err)
	}
}

func TestResumeLocalRecheckRejectsLegacyBeforeCacheAccess(t *testing.T) {
	owner := &MatchingLocalRecheckContinuationOwner{RecheckID: uuid.New(), Due: time.Now()}
	tests := []struct {
		name   string
		result MatchingLocalRecheckRetrievalResult
	}{
		{name: "legacy empty", result: MatchingLocalRecheckRetrievalResult{NoResult: true}},
		{name: "legacy nonempty", result: MatchingLocalRecheckRetrievalResult{CacheKeys: []string{"artist-search:0:1:test"}}},
		{name: "owned legacy discovery key", result: MatchingLocalRecheckRetrievalResult{Owner: owner, CacheKeys: []string{"artist-search:0:1:test"}}},
		{name: "missing owned scores", result: MatchingLocalRecheckRetrievalResult{Owner: owner, SearchKeys: map[domain.MediaVariantID]MatchingSearchKeys{{1}: {Recording: "recording-search:0:1:test"}}}},
		{name: "legacy artistless positive", result: MatchingLocalRecheckRetrievalResult{Owner: owner, SearchKeys: map[domain.MediaVariantID]MatchingSearchKeys{{1}: {Release: "release-search:0:1:test"}}, SearchScores: map[string]map[string]persistence.MatchingSearchScore{}, Evidence: []persistence.MatchingProviderLayoutEvidence{{QueryKeys: []string{"release-search:0:1:test"}}}}},
		{name: "legacy artistless exhausted", result: MatchingLocalRecheckRetrievalResult{Owner: owner, NoResult: true, Reason: "artistless_search_exhausted", Evidence: []persistence.MatchingProviderLayoutEvidence{{QueryKeys: []string{"recording-search:0:1:test"}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A nil service proves rejection occurs before source or cache access.
			var service *ProviderFetchService
			_, err := service.ResumeMatchingLocalRecheckMusicBrainz(context.Background(), persistence.AutomaticFallbackProviderSource{}, []persistence.IncomingGroupingCapture{matchingLayoutRecheckCapture(domain.MediaVariantID{1}, uuid.New(), "One", 1)}, tt.result)
			if !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
				t.Fatalf("got %v, want incomplete", err)
			}
		})
	}
}

type directMissCatalog struct {
	mbcatalog.Reader
	mbcatalog.Transport
	deps      *persistence.MatchingCanonicalDependencies
	calls     int
	lookupErr error
}

func (stub *directMissCatalog) Lookup(_ context.Context, _ *mbcatalog.Scope, kind, id string, fresh bool) ([]byte, error) {
	if kind != "release" || !fresh {
		return nil, fmt.Errorf("unexpected lookup %s %s", kind, id)
	}
	stub.calls++
	return nil, stub.lookupErr
}

func (stub *directMissCatalog) GetCanonicalMusicBrainzMatchingSnapshot(context.Context, string, string, []string, []string) (persistence.ProviderMatchingSnapshot, error) {
	return persistence.ProviderMatchingSnapshot{CanonicalDependencies: stub.deps}, nil
}

func (*directMissCatalog) CheckRecoveryDependencies(context.Context, persistence.MatchingCanonicalDependencies) error {
	return nil
}

func TestLocalArtistlessCanonicalWitness(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	deps := &persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	captures := []persistence.IncomingGroupingCapture{
		matchingLayoutRecheckCapture(domain.MediaVariantID{1}, uuid.New(), "One", 1),
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := mbcatalog.AlbumPlan(members)
	if err != nil || len(plan.Stages) < 2 {
		t.Fatalf("missing stages: %v, %v", plan, err)
	}
	var receipts []mbcatalog.AlbumReceipt
	for _, stage := range plan.Stages {
		_, key, _ := mbcatalog.StageKey(stage)
		receipts = append(receipts, mbcatalog.AlbumReceipt{Key: key, Digest: fmt.Sprintf("%064x", len(receipts)+1)})
	}
	const universeSize = 120
	for i := 1; i <= universeSize; i++ {
		receipts[1].ReleaseIDs = append(receipts[1].ReleaseIDs, fmt.Sprintf("10000000-0000-4000-8000-%012x", i))
	}
	expected := slices.Clone(receipts[1].ReleaseIDs)
	receipts[0].ReleaseIDs = expected[universeSize-2:]
	receipts[1].ReleaseIDs = receipts[1].ReleaseIDs[:universeSize-1]
	stage := mbcatalog.AlbumEvidence(receipts)
	stage.ProviderSourceID, stage.ConfigurationIdentity = scope.ProviderSourceID, scope.ConfigurationIdentity
	positive := MatchingLocalRecheckRetrievalResult{
		AlbumFirst: receipts, Evidence: []persistence.MatchingProviderLayoutEvidence{stage},
		CanonicalDependencies: deps, CanonicalScoringDependencies: deps,
		Shortlist: stage.ReleaseKeys, CacheKeys: stage.HydrationKeys,
	}
	if !slices.Equal(positive.Shortlist, expected) || len(positive.CacheKeys) != universeSize {
		t.Fatalf("unexpected merged universe: %v", positive.Shortlist)
	}
	for i, id := range expected {
		if positive.CacheKeys[i] != "release-lookup:"+id {
			t.Fatalf("hydration key %d = %q, want lookup for %s", i, positive.CacheKeys[i], id)
		}
	}
	if err := mbcatalog.ValidateAlbumContinuation(positive); err != nil {
		t.Fatalf("reject complete candidate universe: %v", err)
	}
	if err := mbcatalog.ValidateAlbumTarget(members, receipts); err != nil {
		t.Fatalf("accept exact planned stage receipts: %v", err)
	}
	if err := mbcatalog.ValidateAlbumTarget(members, receipts[:len(receipts)-1]); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("accept an early-success continuation: %v", err)
	}
	positive.Shortlist = positive.Shortlist[:10]
	if err := mbcatalog.ValidateAlbumContinuation(positive); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("accept an incomplete universe: %v", err)
	}
	positive.Shortlist = stage.ReleaseKeys
	positive.SearchKeys = map[domain.MediaVariantID]MatchingSearchKeys{members[0].MemberID: {Recording: receipts[1].Key}}
	if err := mbcatalog.ValidateAlbumContinuation(positive); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("accept album-first search scores: %v", err)
	}

	t.Run("accepted direct 404 survives cache-only resume", func(t *testing.T) {
		stub := &directMissCatalog{deps: deps, lookupErr: musicbrainz.ErrEntityNotFound}
		source := persistence.ProviderSource{ID: scope.ProviderSourceID, ProviderID: uuid.New(), ConfigurationIdentity: scope.ConfigurationIdentity, Endpoint: musicbrainz.OfficialEndpoint}
		pinned := &mbcatalog.Scope{Source: source}
		pinned.Config.Identity = source.ConfigurationIdentity
		provider := mbcatalog.Catalog{Scope: pinned, Cache: stub, Transport: stub}
		group := slices.Clone(members)
		group[0].Tags = json.RawMessage(`{"RELEASEMBID":["10000000-0000-4000-8000-000000000001"]}`)
		if _, err := provider.Candidates(t.Context(), group, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) || stub.calls != 0 {
			t.Fatalf("unowned lookup: %v", err)
		}
		result, err := provider.Candidates(t.Context(), group, domain.ForceRefresh)
		if err != nil || !result.NoResult || len(result.AlbumFirst) != 1 || stub.calls != 1 {
			t.Fatalf("direct miss: %+v %v", result, err)
		}
		accepted := matchingLocalRecheckRetrievalResult(result)
		accepted.Owner = &mbcatalog.Owner{RecheckID: uuid.New(), Due: time.Now()}
		stub.lookupErr = musicbrainz.ErrTemporarilyUnavailable
		failed, err := provider.Candidates(t.Context(), group, domain.ForceRefresh)
		if !errors.Is(err, stub.lookupErr) || stub.calls != 2 || failed.NoResult || len(failed.AlbumFirst) != 0 {
			t.Fatalf("failed refresh produced a negative receipt or reused the previous response: %+v, %v", failed, err)
		}
		provider.Accepted = &accepted
		resumed, err := provider.Candidates(t.Context(), group, domain.CacheOnly)
		if err != nil || !resumed.NoResult || stub.calls != 2 {
			t.Fatalf("resume: %+v %v", resumed, err)
		}
		accepted.AlbumFirst[0].Digest = fmt.Sprintf("%064x", 1)
		if _, err := provider.Candidates(t.Context(), group, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) || stub.calls != 2 {
			t.Fatalf("unproved 404: %v", err)
		}
	})

	t.Run("no usable query cannot produce an accepted empty handoff", func(t *testing.T) {
		captures := []persistence.IncomingGroupingCapture{
			matchingLayoutRecheckCapture(domain.MediaVariantID{1}, uuid.New(), "One", 1),
		}
		captures[0].Tags = json.RawMessage(`{"TRACKNUMBER":["1"]}`)
		members, err := MatchingLayoutRetrievalMembers(captures)
		if err != nil {
			t.Fatal(err)
		}
		service := &ProviderFetchService{}
		result, err := service.musicBrainzCatalog(&mbcatalog.Scope{Source: persistence.ProviderSource{Endpoint: musicbrainz.OfficialEndpoint}}).Candidates(t.Context(), members, domain.Default)
		if !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) || result.NoResult {
			t.Fatalf("missing query must fail without claiming an empty provider response: %+v, %v", result, err)
		}
	})

	t.Run("apply preferred catalog after global ranking", func(t *testing.T) {
		root, first, second := uuid.New(), domain.MediaVariantID{1}, domain.MediaVariantID{2}
		localFirst, localSecond := uuid.New(), uuid.New()
		input := MatchingLayoutRecheckInput{
			AuthorityMode: "automatic",
			Captures: []persistence.IncomingGroupingCapture{
				matchingLayoutRecheckCapture(first, root, "One", 1),
				matchingLayoutRecheckCapture(second, root, "Two", 2),
			},
			CurrentLocal: matchingLayoutRecheckRelease("local", localFirst, localSecond, "One", "Two"),
			CurrentLocalAssignments: []MatchingLayoutAssignment{
				{FileMemberID: first, ProviderTrackID: localFirst},
				{FileMemberID: second, ProviderTrackID: localSecond},
			},
			Threshold: 0.70,
		}
		addEdition := func(id, title1, title2 string) {
			input.MusicBrainz.Shortlist = append(input.MusicBrainz.Shortlist, id)
			input.MusicBrainz.Layouts = append(input.MusicBrainz.Layouts,
				matchingLayoutRecheckRelease(id, uuid.New(), uuid.New(), title1, title2))
			var err error
			input.MusicBrainz, err = input.MusicBrainz.Prepare(mbcatalog.Catalog{}, uuid.Nil)
			if err != nil {
				t.Fatal(err)
			}
		}
		for i := range 11 {
			addEdition(fmt.Sprintf("a-%02d", i), "Wrong One", "Wrong Two")
		}
		addEdition("late-winner", "One", "Two")
		result, err := RecheckMatchingLayout(t.Context(), input)
		if err != nil || result.Status != MatchingLayoutRecheckMusicBrainz ||
			result.MusicBrainz.Decision.ReleaseID != "late-winner" {
			t.Fatalf("preferred edition must win despite equal incumbent titles: %+v, %v", result, err)
		}
		input.CurrentLocal = matchingLayoutRecheckRelease("local", localFirst, localSecond, "Wrong One", "Wrong Two")
		result, err = RecheckMatchingLayout(t.Context(), input)
		if err != nil || result.Status != MatchingLayoutRecheckMusicBrainz {
			t.Fatalf("preferred edition must win: %+v, %v", result, err)
		}
		input.MusicBrainz.Recovery = &catalog.Recovery{}
		addEdition("tied-late-edition", "One", "Two")
		result, err = RecheckMatchingLayout(t.Context(), input)
		if err != nil || result.Status != MatchingLayoutRecheckMusicBrainz ||
			!result.MusicBrainz.Decision.tied || result.MusicBrainz.Decision.ReleaseID != "late-winner" {
			t.Fatalf("stable winner must still beat Local: %+v, %v", result, err)
		}

		input.CurrentLocal = matchingLayoutRecheckRelease("local", localFirst, localSecond, "One", "Two")
		third, localThird := domain.MediaVariantID{3}, uuid.New()
		input.Captures = append(input.Captures, matchingLayoutRecheckCapture(third, root, "Completely unrelated", 3))
		track := input.CurrentLocal.Tracks[1]
		track.ID, track.Position, track.DisplayedNumber = localThird, 2, "3"
		track.RecordingTitle = "Completely unrelated"
		input.CurrentLocal.Tracks = append(input.CurrentLocal.Tracks, track)
		input.CurrentLocalAssignments = append(input.CurrentLocalAssignments,
			MatchingLayoutAssignment{FileMemberID: third, ProviderTrackID: localThird})
		split := &input.MusicBrainz.Layouts[11]
		split.ProviderKey = "10000000-0000-4000-8000-000000000001"
		split.Fields = json.RawMessage(`{"release-group":{"primary-type":"Album"}}`)
		input.MusicBrainz.Layouts = []catalogdb.MatchingRelease{*split}
		input.MusicBrainz.Shortlist = []string{split.ProviderKey}
		input.MusicBrainz, err = input.MusicBrainz.Prepare(mbcatalog.Catalog{}, uuid.Nil)
		if err != nil {
			t.Fatal(err)
		}
		input.Threshold = .9
		result, err = RecheckMatchingLayout(t.Context(), input)
		if err != nil || result.Status != MatchingLayoutRecheckMusicBrainz || len(result.MusicBrainz.Assignments) != 2 {
			t.Fatalf("a partial candidate must reach locked coverage validation: %+v, %v", result, err)
		}
		// Album-first and Artist share the locked transfer. Exercise the
		// fallback handoff before CURRENT with the same three Local pairs.
		fallback := input.MusicBrainz
		fallback.Recovery = nil
		files, err := MatchingLayoutRetrievalMembers(input.Captures)
		if err != nil {
			t.Fatal(err)
		}
		queries, err := mbcatalog.AlbumPlan(files)
		if err != nil || len(queries.Stages) == 0 {
			t.Fatalf("fallback plan: %+v, %v", queries, err)
		}
		for i, query := range queries.Stages {
			_, key, _ := mbcatalog.StageKey(query)
			fallback.AlbumFirst = append(fallback.AlbumFirst, mbcatalog.AlbumReceipt{Key: key, Digest: fmt.Sprintf("%064x", i+1)})
		}
		fallback.AlbumFirst[0].ReleaseIDs = fallback.Shortlist
		if err := mbcatalog.ValidateAlbumTarget(files, fallback.AlbumFirst); err != nil {
			t.Fatal(err)
		}
		evidence := mbcatalog.AlbumEvidence(fallback.AlbumFirst)
		evidence.ProviderSourceID, evidence.ConfigurationIdentity = scope.ProviderSourceID, scope.ConfigurationIdentity
		fallback.Evidence = []persistence.MatchingProviderLayoutEvidence{evidence}
		fallback.CacheKeys = evidence.HydrationKeys
		fallback.CanonicalDependencies, fallback.CanonicalScoringDependencies = deps, deps
		if err := mbcatalog.ValidateAlbumContinuation(matchingLocalRecheckRetrievalResult(fallback)); err != nil {
			t.Fatal(err)
		}
		target := persistence.MatchingLocalRecheckTarget{
			ID: uuid.New(), MusicBrainzPreferred: true, Local: input.CurrentLocal, Captures: input.Captures,
			Assignments: input.CurrentLocalAssignments, Threshold: input.Threshold,
		}
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		interrupted := &localContinuationRepository{target: target, beforeCompare: cancel}
		if err := NewMatchingLocalRecheckService(interrupted, nil).settle(parent, &target, fallback); err != persistence.ErrEditionInterrupted ||
			interrupted.comparisons != 1 || interrupted.applied != nil || interrupted.retained || interrupted.postponed {
			t.Fatalf("direct parent interruption: %+v, %v", interrupted, err)
		}
		// Incomplete evidence must not consume the one comparison for these
		// inputs. A failure once comparison begins survives a new delivery.
		probe := &localContinuationRepository{target: target}
		incomplete := fallback
		incomplete.Releases = nil
		if err := NewMatchingLocalRecheckService(probe, nil).settle(t.Context(), &target, incomplete); err != nil ||
			!probe.postponed || probe.comparisons != 0 {
			t.Fatalf("admitted missing scoring inputs: %+v, %v", probe, err)
		}
		probe.postponed = false
		broken := fallback
		broken.Layouts = slices.Clone(fallback.Layouts)
		broken.Layouts[0].Tracks = slices.Clone(broken.Layouts[0].Tracks)
		// The graph can be scored, but its winning positions cannot be
		// projected to a unique pair of provider track identities.
		broken.Layouts[0].Tracks[1].ID = broken.Layouts[0].Tracks[0].ID
		broken, err = broken.Prepare(mbcatalog.Catalog{}, uuid.Nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := NewMatchingLocalRecheckService(probe, nil).settle(t.Context(), &target, broken); err == nil ||
			probe.comparisons != 1 || probe.postponed || probe.applied != nil || probe.retained {
			t.Fatalf("comparison error rescheduled or settled: %+v, %v", probe, err)
		}
		next := target
		next.Next, next.HandoffID = time.Now(), uuid.New()
		next.CaptureDigest = "reobserved"
		next.Captures = slices.Clone(next.Captures)
		next.Captures[0].MetadataObservedAt = &next.Next
		broken.Layouts[0].FetchOrder++
		broken.Layouts[0].Tracks[0].Authority++
		// A fresh Recording length cannot reopen a failure while the
		// release supplies the track length. Rebuild the graph as on resume.
		broken.Layouts[0].Tracks[0].RecordingLengthMS = new(int64(220000))
		broken, err = broken.Prepare(mbcatalog.Catalog{}, uuid.Nil)
		if err != nil {
			t.Fatal(err)
		}
		next.HasFailedComparisons = true
		witness, err := matchingLocalRecheckWitness(next)
		if err != nil {
			t.Fatal(err)
		}
		saved := matchingLocalRecheckRetrievalResult(broken)
		saved.Owner = &MatchingLocalRecheckContinuationOwner{RecheckID: next.ID, Due: next.Next, Target: witness}
		data, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		probe.target = next
		probe.handoff = persistence.MatchingLocalRecheckHandoff{ID: next.HandoffID, Retrieval: data}
		cache := &localContinuationRetriever{accepted: &broken}
		restarted := NewMatchingLocalRecheckService(probe, cache).WithPublicationAdmission(nil, reconcileRiverStub{})
		if err := restarted.dispatch(t.Context(), &next); err != nil || cache.resumes != 1 ||
			probe.comparisons != 1 || probe.postponed || probe.applied != nil || probe.retained {
			t.Fatalf("replayed failed comparison: %+v, %v", probe, err)
		}
		key := func(in MatchingLayoutRecheckInput) string {
			t.Helper()
			in.MusicBrainz, err = in.MusicBrainz.Prepare(mbcatalog.Catalog{}, uuid.Nil)
			if err != nil {
				t.Fatal(err)
			}
			value, err := localComparisonKey(in)
			if err != nil || value == "" {
				t.Fatalf("missing comparison key: %v", err)
			}
			return value
		}
		variant := input
		variant.MusicBrainz = broken
		variant.CurrentLocal.ID = uuid.New()
		variant.CurrentLocalAssignments = slices.Clone(input.CurrentLocalAssignments)
		slices.Reverse(variant.CurrentLocalAssignments)
		position := &variant.MusicBrainz.Layouts[0].Tracks[0]
		signal := MatchingAcoustIDKey{FileID: domain.MediaVariantID{99}, RecordingID: position.RecordingProviderKey}
		variant.MusicBrainzAcoustIDScores = map[MatchingAcoustIDKey]float64{signal: 1}
		if key(variant) != probe.failedKey {
			t.Fatal("Local eligibility or unrelated acoustics reopened scoring")
		}
		signal.FileID = first
		variant.MusicBrainzAcoustIDScores[signal] = 0
		if key(variant) == probe.failedKey {
			t.Fatal("measured zero treated as missing acoustic evidence")
		}
		variant.MusicBrainzAcoustIDScores = nil
		position.ReleaseLengthMS, position.TrackLengthMS = nil, new(int64(200000))
		if key(variant) != probe.failedKey {
			t.Fatal("equivalent track length reopened scoring")
		}
		position.TrackLengthMS = nil
		recordingKey := key(variant)
		position.RecordingLengthMS = new(int64(200000))
		if recordingKey == probe.failedKey || key(variant) != probe.failedKey {
			t.Fatal("recording fallback must key on the effective length")
		}
		position.RecordingLengthMS = nil
		if key(variant) == probe.failedKey {
			t.Fatal("lost duration did not change the comparison")
		}
		position.ReleaseLengthMS = new(int64(0))
		zero := key(variant)
		position.RecordingLengthMS = new(int64(200000))
		if zero == probe.failedKey || key(variant) != zero {
			t.Fatal("explicit zero must not fall back to the recording")
		}
		if err := NewMatchingLocalRecheckService(probe, nil).settle(t.Context(), &next, fallback); err != nil ||
			probe.comparisons != 2 || probe.applied == nil {
			t.Fatalf("lost corrected MusicBrainz inputs: %+v, %v", probe, err)
		}
		for _, conflict := range []error{persistence.ErrIncomingMatchConflict, persistence.ErrMatchingManualProtection} {
			blocked := &localContinuationRepository{target: target, applyErr: conflict}
			if err := NewMatchingLocalRecheckService(blocked, nil).settle(t.Context(), &target, fallback); err != nil ||
				!blocked.postponed || blocked.retained || blocked.applied == nil {
				t.Fatalf("expected postponement on %v: %+v, %v", conflict, blocked, err)
			}
		}
		retry := &localContinuationRepository{target: target, epoch: uuid.New()}
		if err := NewMatchingLocalRecheckService(retry, nil).settle(t.Context(), &target, fallback); err != nil ||
			retry.postponed || retry.retained || retry.applied == nil || retry.appliedEpoch != retry.epoch ||
			retry.applied.ProviderReleaseID == nil || *retry.applied.ProviderReleaseID != split.ID ||
			!slices.Equal(retry.applied.Assignments, result.MusicBrainz.Assignments) {
			t.Fatalf("fallback must submit only the two MB pairs after release: %+v, %v", retry, err)
		}

		target.Published = true
		input.MusicBrainz.Evidence = []persistence.MatchingProviderLayoutEvidence{{ProviderSourceID: uuid.New()}}
		for _, tied := range []bool{false, true} {
			if tied {
				addEdition("tied-partial", "One", "Two")
				ranked, err := RecheckMatchingLayout(t.Context(), input)
				if err != nil || !ranked.MusicBrainz.Decision.tied {
					t.Fatalf("expected tied partial editions: %+v, %v", ranked, err)
				}
			}
			repo := &localContinuationRepository{target: target, applyErr: persistence.ErrMatchingAlbumReview}
			if err := NewMatchingLocalRecheckService(repo, nil).settle(t.Context(), &repo.target, input.MusicBrainz); err != nil {
				t.Fatal(err)
			}
			if repo.applied == nil || !repo.retained || repo.postponed || repo.candidate == nil ||
				repo.candidate.ProviderReleaseID == nil || *repo.candidate.ProviderReleaseID != split.ID ||
				!slices.Equal(repo.candidate.Assignments, result.MusicBrainz.Assignments) {
				t.Fatalf("lost partial winner or its pairs (tied=%t): %+v", tied, repo.candidate)
			}
		}
	})
}

type localContinuationRepository struct {
	matchingLocalRecheckRepository
	beforeCompare func()
	comparisons   int
	failedKey     string
	target        persistence.MatchingLocalRecheckTarget
	handoff       persistence.MatchingLocalRecheckHandoff
	epoch         uuid.UUID
	appliedEpoch  uuid.UUID
	applyErr      error
	applied       *persistence.MatchingLayoutDecision
	postponed     bool
	retained      bool
	candidate     *persistence.MatchingLayoutDecision
}

func (repo *localContinuationRepository) CompareMatchingLocalRecheck(_ context.Context, _ persistence.MatchingLocalRecheckTarget, _ []persistence.MatchingProviderLayoutEvidence, key string, compare func() error) (bool, error) {
	if key == repo.failedKey {
		return false, nil
	}
	repo.comparisons++
	if repo.beforeCompare != nil {
		repo.beforeCompare()
	}
	err := compare()
	if err != nil && err != persistence.ErrEditionInterrupted {
		repo.failedKey = key
	}
	return true, err
}

func (repo *localContinuationRepository) ReadMatchingLocalRecheckPublicationCandidates(context.Context, persistence.MatchingLocalRecheckTarget, persistence.MatchingLayoutDecision, uuid.UUID) (persistence.MatchingLocalRecheckPublicationPreflight, error) {
	return persistence.MatchingLocalRecheckPublicationPreflight{Observation: persistence.MatchingRecheckObservation{Epoch: repo.epoch}}, nil
}

func (repo *localContinuationRepository) ApplyMatchingLocalRecheck(_ context.Context, _ persistence.MatchingLocalRecheckTarget, _ []persistence.MatchingProviderLayoutEvidence, decision persistence.MatchingLayoutDecision, plan persistence.MatchingRecheckPublicationPlan, _ persistence.RiverInserter) error {
	repo.applied = &decision
	repo.appliedEpoch = plan.Observation.Epoch
	return repo.applyErr
}

func (repo *localContinuationRepository) RetainMatchingLocalAssignment(_ context.Context, expected persistence.MatchingLocalRecheckTarget, evidence []persistence.MatchingProviderLayoutEvidence, _ string) error {
	if expected.ID != repo.target.ID || !expected.Next.Equal(repo.target.Next) || len(evidence) == 0 {
		return errors.New("retention did not use exact target and evidence")
	}
	repo.retained = true
	repo.candidate = expected.ReviewCandidate
	return nil
}

func TestLocalEmptyProofsContinueToRetain(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	deps := &persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	receipts := []mbcatalog.AlbumReceipt{{Key: "release-search:0:10:test", Digest: fmt.Sprintf("%064x", 1)}}
	stage := mbcatalog.AlbumEvidence(receipts)
	stage.ProviderSourceID, stage.ConfigurationIdentity = scope.ProviderSourceID, scope.ConfigurationIdentity
	for _, tt := range []struct {
		name   string
		reason string
		stage  persistence.MatchingProviderLayoutEvidence
		album  bool
	}{
		{"empty artist search", mbcatalog.ArtistNoResults, persistence.MatchingProviderLayoutEvidence{QueryKeys: []string{"artist-search:0:1:test"}}, false},
		{"empty canonical stage", mbcatalog.AlbumNoCandidates, stage, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			retrieval := MatchingLocalRecheckRetrievalResult{NoResult: true, Reason: tt.reason, Evidence: []persistence.MatchingProviderLayoutEvidence{tt.stage}}
			validate := mbcatalog.ValidateArtistWitness
			if tt.album {
				retrieval.AlbumFirst = receipts
				retrieval.CanonicalDependencies, retrieval.CanonicalScoringDependencies = deps, deps
				validate = mbcatalog.ValidateAlbumContinuation
			}
			if err := validate(retrieval); err != nil {
				t.Fatal(err)
			}
			target := persistence.MatchingLocalRecheckTarget{ID: uuid.New(), Next: time.Now()}
			repo := &localContinuationRepository{target: target}
			service := NewMatchingLocalRecheckService(repo, &ProviderFetchService{})
			if err := service.settle(context.Background(), &target, catalog.Candidates{NoResult: true, Evidence: retrieval.Evidence}); err != nil || !repo.retained {
				t.Fatalf("retain: err=%v retained=%v", err, repo.retained)
			}
		})
	}
}

func (repo *localContinuationRepository) ReadMatchingLocalRecheckHandoffTarget(_ context.Context, id uuid.UUID, due time.Time, _ persistence.AutomaticFallbackProviderSource) (*persistence.MatchingLocalRecheckTarget, *persistence.MatchingLocalRecheckHandoff, error) {
	if id != repo.target.ID || !due.Equal(repo.target.Next) {
		return nil, nil, nil
	}
	target := repo.target
	return &target, &repo.handoff, nil
}

type localContinuationRetriever struct {
	ProviderFetchService
	accepted *catalog.Candidates
	resumes  int
}

func (retriever *localContinuationRetriever) ResumeMatchingLocalRecheckMusicBrainz(ctx context.Context, source persistence.AutomaticFallbackProviderSource, captures []persistence.IncomingGroupingCapture, result MatchingLocalRecheckRetrievalResult) (catalog.Candidates, error) {
	if retriever.accepted == nil {
		return retriever.ProviderFetchService.ResumeMatchingLocalRecheckMusicBrainz(ctx, source, captures, result)
	}
	retriever.resumes++
	return *retriever.accepted, nil
}

func (*localContinuationRetriever) ResolveCurrentMusicBrainzSource(context.Context) (persistence.AutomaticFallbackProviderSource, error) {
	return persistence.AutomaticFallbackProviderSource{ID: uuid.New()}, nil
}

func (repo *localContinuationRepository) PostponeMatchingLocalRecheck(_ context.Context, expected persistence.MatchingLocalRecheckTarget, next time.Time) error {
	if expected.ID != repo.target.ID || expected.HandoffID != repo.handoff.ID || !expected.Next.Equal(repo.target.Next) || !next.After(expected.Next) {
		return errors.New("postponement did not use exact target")
	}
	repo.postponed = true
	return nil
}

func TestLegacyArtistlessSettlementPostponesExactTarget(t *testing.T) {
	due := time.Now().UTC().Add(-time.Hour)
	for _, positive := range []bool{false, true} {
		t.Run(fmt.Sprintf("positive=%v", positive), func(t *testing.T) {
			target := persistence.MatchingLocalRecheckTarget{ID: uuid.New(), Next: due, Threshold: 0.5, LocalDigest: "digest", MusicBrainzPreferred: true}
			witness, err := matchingLocalRecheckWitness(target)
			if err != nil {
				t.Fatal(err)
			}
			result := MatchingLocalRecheckRetrievalResult{
				Owner:    &MatchingLocalRecheckContinuationOwner{RecheckID: target.ID, Due: due, Target: witness},
				NoResult: !positive, Reason: "artistless_search_exhausted",
				Evidence: []persistence.MatchingProviderLayoutEvidence{{QueryKeys: []string{"release-search:0:10:album"}}},
			}
			if positive {
				result.Reason = ""
				result.SearchKeys = map[domain.MediaVariantID]MatchingSearchKeys{{1}: {Release: "release-search:0:10:album"}}
				result.SearchScores = map[string]map[string]persistence.MatchingSearchScore{}
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			repo := &localContinuationRepository{target: target, handoff: persistence.MatchingLocalRecheckHandoff{ID: uuid.New(), Retrieval: data}}
			service := NewMatchingLocalRecheckService(repo, &localContinuationRetriever{})
			err = service.ExecuteMatchingLocalRecheckSettlement(context.Background(), persistence.MatchingLocalRecheckSettlementArgs{
				RecheckID: target.ID, Due: due, HandoffID: repo.handoff.ID,
			})
			if !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) || !repo.postponed {
				t.Fatalf("legacy result: err=%v postponed=%v", err, repo.postponed)
			}
			repo.postponed = false
			err = service.ExecuteMatchingLocalRecheckSettlement(context.Background(), persistence.MatchingLocalRecheckSettlementArgs{
				RecheckID: target.ID, Due: due.Add(-time.Second), HandoffID: repo.handoff.ID,
			})
			if err != nil || repo.postponed {
				t.Fatalf("stale delivery: err=%v postponed=%v", err, repo.postponed)
			}
			err = service.ExecuteMatchingLocalRecheckSettlement(context.Background(), persistence.MatchingLocalRecheckSettlementArgs{
				RecheckID: target.ID, Due: due, HandoffID: uuid.New(),
			})
			if err != nil || repo.postponed {
				t.Fatalf("wrong handoff owner: err=%v postponed=%v", err, repo.postponed)
			}
		})
	}
}

type coldDiscography struct {
	mbcatalog.Reader
	mbcatalog.Transport
	searches                   []string
	source                     persistence.ProviderSource
	artist, release, recording string
	calls                      int
}

func (c *coldDiscography) SearchArtists(context.Context, *mbcatalog.Scope, string, int, int) (musicbrainz.SearchResult, error) {
	if c.artist == "" {
		return musicbrainz.SearchResult{Raw: []byte(`{"artists":[],"count":0,"offset":0}`)}, nil
	}
	return musicbrainz.SearchResult{Raw: []byte(fmt.Sprintf(`{"artists":[{"id":%q}]}`, c.artist))}, nil
}

func (c *coldDiscography) Search(_ context.Context, _ *mbcatalog.Scope, kind, query string, _, _ int) (musicbrainz.SearchResult, error) {
	c.searches = append(c.searches, kind+":"+query)
	if kind == "provider_recording_search" {
		return musicbrainz.SearchResult{Raw: []byte(`{"recordings":[],"count":0,"offset":0}`)}, nil
	}
	return musicbrainz.SearchResult{Raw: []byte(`{"releases":[],"count":0,"offset":0}`)}, nil
}

func (*coldDiscography) CheckRecoveryDependencies(context.Context, persistence.MatchingCanonicalDependencies) error {
	return nil
}

func (c *coldDiscography) Discography(_ context.Context, key persistence.ArtistDiscographyKey, _ bool) (*persistence.ArtistDiscographySnapshot, error) {
	return &persistence.ArtistDiscographySnapshot{Key: key, ContentRevision: 1, ReleaseKeys: []string{c.release}}, nil
}

func (c *coldDiscography) ReadCanonicalMatchingData(ctx context.Context, scope persistence.MatchingCanonicalScope, keys []persistence.MatchingCanonicalKey, artists []string) (persistence.MatchingCanonicalData, error) {
	data := persistence.MatchingCanonicalData{Dependencies: persistence.MatchingCanonicalDependencies{Scope: scope, SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Discographies: []persistence.MatchingCanonicalDiscographyRef{}}}
	for _, key := range keys {
		if key.Kind == "recording" && c.calls == 0 {
			data.Missing = append(data.Missing, key)
			continue
		}
		entity := canonicalShortlistEntity(key.Kind, key.MBID, `{"name":"Artist","title":"Album"}`)
		data.Entities = append(data.Entities, entity)
		data.Dependencies.Entities = append(data.Dependencies.Entities, entity.Ref)
	}
	if len(artists) > 0 {
		disc, _ := c.Discography(ctx, persistence.ArtistDiscographyKey{ArtistMBID: c.artist, ProviderSourceID: scope.ProviderSourceID, ConfigurationIdentity: scope.ConfigurationIdentity}, false)
		data.Discographies = []persistence.ArtistDiscographySnapshot{*disc}
		data.Dependencies.Discographies = []persistence.MatchingCanonicalDiscographyRef{{ArtistMBID: c.artist, ContentRevision: 1}}
	}
	return data, nil
}

func (c *coldDiscography) GetCurrentCachedResponse(context.Context, uuid.UUID, string, string) (*persistence.ProviderCachedResponse, error) {
	return &persistence.ProviderCachedResponse{Payload: []byte(fmt.Sprintf(`{"id":%q,"title":"Album","media":[]}`, c.release))}, nil
}

func (c *coldDiscography) GetMusicBrainzMatchingSnapshot(context.Context, string, string, []string, []string) (persistence.ProviderMatchingSnapshot, error) {
	fields := fmt.Sprintf(`{"artist-credit":[],"normalized_artist_credits":[],"media":[{"position":4}],"normalized_tracks":[
 {"medium":0,"position":0,"recording":{"id":%[1]q},"recording_provider_key":%[1]q,"musicbrainz_position":0},
 {"medium":0,"position":1,"recording":{"id":%[1]q},"recording_provider_key":%[1]q},
 {"medium":0,"position":2,"recording":{"id":%[1]q},"recording_provider_key":%[1]q,"musicbrainz_position":7}]}`, c.recording)
	release := catalogdb.MatchingRelease{Name: "Album", ProviderKey: c.release, Complete: true, Fields: json.RawMessage(fields)}
	for i, label := range []string{"0", "2", "B7"} {
		release.Tracks = append(release.Tracks, catalogdb.MatchingReleaseTrack{
			Position: i, DisplayedNumber: label, RecordingProviderKey: c.recording, RecordingTitle: "Song",
		})
	}
	return persistence.ProviderMatchingSnapshot{Source: c.source, Releases: []catalogdb.MatchingRelease{release}}, nil
}

func (c *coldDiscography) Lookup(_ context.Context, _ *mbcatalog.Scope, kind, id string, fresh bool) ([]byte, error) {
	if kind != "recording" || id != c.recording || fresh {
		return nil, fmt.Errorf("unexpected lookup %s %s", kind, id)
	}
	c.calls++
	return nil, nil
}

func (c *coldDiscography) GetCanonicalMusicBrainzMatchingSnapshot(ctx context.Context, endpoint, identity string, ids, keys []string) (persistence.ProviderMatchingSnapshot, error) {
	snapshot, _ := c.GetMusicBrainzMatchingSnapshot(ctx, endpoint, identity, ids, keys)
	cached, _ := c.GetCurrentCachedResponse(ctx, c.source.ID, keys[0], identity)
	snapshot.Responses = map[string]*persistence.ProviderCachedResponse{keys[0]: cached}
	data, _ := c.ReadCanonicalMatchingData(ctx, persistence.MatchingCanonicalScope{ProviderSourceID: c.source.ID, ConfigurationIdentity: identity}, []persistence.MatchingCanonicalKey{{Kind: "recording", MBID: c.recording}, {Kind: "release", MBID: c.release}}, nil)
	snapshot.CanonicalDependencies = &data.Dependencies
	return snapshot, nil
}

func TestLocalDiscographyColdRecording(t *testing.T) {
	cache := &coldDiscography{artist: uuid.NewString(), release: uuid.NewString(), recording: uuid.NewString(), source: persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Endpoint: musicbrainz.OfficialEndpoint, ConfigurationIdentity: "config"}}
	scope := &mbcatalog.Scope{Source: cache.source}
	scope.Config.Identity = cache.source.ConfigurationIdentity
	provider := mbcatalog.Catalog{Scope: scope, Cache: cache, Transport: cache}
	members := []persistence.MatchingAcquisitionCapturedMember{{MemberID: domain.MediaVariantID{10}, Tags: json.RawMessage(`{"ARTIST":["Artist"]}`)}}
	result, err := provider.Candidates(t.Context(), members, domain.Default)
	if err != nil || cache.calls != 1 || len(result.Layouts) != 1 {
		t.Fatalf("cold recording calls=%d err=%v", cache.calls, err)
	}
	checkMusicBrainzPositions(t, "live", cache.source.ProviderID, result, new(0), nil, new(7))
	t.Run("identification preserves artist discovery", func(t *testing.T) {
		identified := slices.Clone(members)
		identified[0].Identification.Recordings = []string{cache.recording}
		combined, err := provider.Candidates(t.Context(), identified, domain.Default)
		if err != nil || !slices.Equal(combined.Shortlist, result.Shortlist) || len(combined.AlbumFirst) != 3 || combined.AlbumFirst[2].Artist == nil {
			t.Fatalf("empty rid and text searches lost discography: %v, %v", combined.Shortlist, err)
		}
		accepted := matchingLocalRecheckRetrievalResult(combined)
		accepted.Owner = &mbcatalog.Owner{RecheckID: uuid.New(), Due: time.Now()}
		resume := mbcatalog.Catalog{Scope: scope, Cache: cache, Accepted: &accepted}
		if got, err := resume.Candidates(t.Context(), identified, domain.CacheOnly); err != nil || !slices.Equal(got.Shortlist, result.Shortlist) {
			t.Fatalf("combined resume: %v, %v", got.Shortlist, err)
		}
		accepted.AlbumFirst[2].ReleaseIDs = []string{}
		if _, err := resume.Candidates(t.Context(), identified, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
			t.Fatalf("accepted omitted discography: %v", err)
		}
		empty := *cache
		empty.artist = ""
		discovery := mbcatalog.Catalog{Scope: scope, Cache: &empty, Transport: &empty}
		identified[0].Tags = json.RawMessage(`{"ARTIST":["Artist"],"ARTISTS":["Guest"]}`)
		plan, err := mbcatalog.AlbumPlan(identified)
		if err != nil || len(plan.Stages) != 3 {
			t.Fatalf("missing artist recovery plan: %v, %v", plan, err)
		}
		receipt, err := discovery.DiscoverArtistCatalog(t.Context(), identified, plan.Stages[2].Query)
		if err != nil || receipt.Artist == nil || receipt.Artist.Recovery == nil ||
			!persistence.ValidArtistCatalogEvidence(receipt.Artist, receipt.ReleaseIDs) || mbcatalog.ValidateRecoveryTarget(identified, receipt.Artist.Recovery) != nil {
			t.Fatalf("empty artist search lost participant recovery: %+v, %v", receipt, err)
		}
	})
	edges, err := reviewCatalog(t.Context(), []persistence.IncomingGroupingCapture{matchingLayoutIncomingCapture(members[0].MemberID, uuid.New(), 3)}, result, matchingScoringOptions{threshold: .7})
	if err != nil || len(edges) != 3 {
		t.Fatalf("score positions: pairs=%d, err=%v", len(edges), err)
	}
	input := edges[2].AssignmentInput
	if input.CandidateTrack == nil || *input.CandidateTrack != 7 || input.CandidateDisc == nil || *input.CandidateDisc != 4 ||
		edges[1].AssignmentInput.CandidateTrack != nil || edges[0].AssignmentInput.CandidateTrack == nil || *edges[0].AssignmentInput.CandidateTrack != 0 {
		t.Error("scoring must preserve provider numbers, including missing and pregap")
	}
	for _, route := range []string{"Artist", "Stages"} {
		t.Run(route, func(t *testing.T) {
			projection := persistence.ProviderMatchingSnapshot{Source: cache.source, Releases: slices.Clone(result.Layouts)}
			projection.Releases[0].Tracks = slices.Clone(result.Layouts[0].Tracks)
			track := &projection.Releases[0].Tracks[0]
			projection.ProjectionEntities = []persistence.MatchingProjectionEntity{directRecording(*track)}
			cached := mbcatalog.Catalog{Transport: struct{ mbcatalog.Transport }{}}
			if route == "Artist" {
				cached.Artist = &mbcatalog.ArtistSelection{ReleaseIDs: result.Shortlist, Projection: projection}
			} else {
				cached.Stages = []persistence.CurrentFallbackStageInput{{Projection: projection}}
				cached.Stages[0].Fact.Result.ReleaseIDs = result.Shortlist
			}
			got, err := cached.Candidates(t.Context(), members, domain.CacheOnly)
			if err != nil {
				t.Fatal(err)
			}
			checkMusicBrainzPositions(t, route, cache.source.ProviderID, got, new(0), nil, new(7))
			row := &projection.Releases[0]
			tracks := row.Tracks
			row.Tracks = tracks[:2]
			if _, err := cached.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
				t.Errorf("missing position: %v", err)
			}
			row.Tracks = tracks
			last := tracks[2]
			tracks[2] = tracks[1]
			if _, err := cached.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
				t.Errorf("repeated position: %v", err)
			}
			tracks[2] = last
			entity := &projection.ProjectionEntities[0]
			entity.FieldEvidence = nil
			if _, err := cached.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
				t.Errorf("missing direct evidence: %v", err)
			}
			*entity = directRecording(*track)
			track.RecordingProviderKey, track.RecordingTitle = "", ""
			if _, err := cached.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
				t.Errorf("missing recording on complete release: %v", err)
			}
		})
	}
	accepted := matchingLocalRecheckRetrievalResult(result)
	accepted.Owner = &mbcatalog.Owner{RecheckID: uuid.New(), Due: time.Now()}
	provider.Accepted = &accepted
	// Keep transport available so even a conditional network fallback fails.
	provider.Transport = struct{ mbcatalog.Transport }{}
	resumed, err := provider.Candidates(t.Context(), members, domain.CacheOnly)
	if err != nil {
		t.Fatal(err)
	}
	checkCatalogGraph(t, provider, resumed, "musicbrainz", "MusicBrainz")
	if !slices.Equal(resumed.Shortlist, result.Shortlist) || !reflect.DeepEqual(resumed.Evidence, result.Evidence) {
		t.Fatal("cache-only resume changed candidates or receipts")
	}
	cache.calls = 0
	if _, err := provider.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
		t.Fatalf("resumed without a direct recording: %v", err)
	}
	empty := accepted.Evidence[0]
	empty.ReleaseKeys, empty.HydrationKeys = nil, nil
	accepted = mbcatalog.Continuation{Owner: accepted.Owner, NoResult: true, Evidence: []persistence.MatchingProviderLayoutEvidence{empty}}
	for _, reason := range []string{"", "unknown", mbcatalog.ArtistNotFit, mbcatalog.CatalogNoResults} {
		accepted.Reason = reason
		if _, err := provider.Candidates(t.Context(), members, domain.CacheOnly); !errors.Is(err, mbcatalog.ErrCacheMiss) {
			t.Fatalf("accepted unproved artist outcome %q: %v", reason, err)
		}
	}
}

func checkMusicBrainzPositions(t *testing.T, route string, providerID uuid.UUID, result catalog.Candidates, numbers ...*int) {
	t.Helper()
	reference, err := (mbrepo.ReleaseRepository{}).LoadReleases(providerID, result.Layouts, domain.ReleaseMatching())
	if err != nil || len(reference) != 1 || len(result.Releases) != 1 {
		t.Fatalf("%s: expected one release, got %d: %v", route, len(result.Releases), err)
	}
	want, err := reference[0].Tracks()
	if err != nil {
		t.Fatal(err)
	}
	got, err := result.Releases[0].Tracks()
	if err != nil || len(got) != len(want) || len(got) != len(numbers) {
		t.Fatalf("%s: tracks=%d, want %d: %v", route, len(got), len(want), err)
	}
	for i, track := range got {
		pos := track.Position()
		if !reflect.DeepEqual(pos, want[i].Position()) || pos.DiscNumber == nil || *pos.DiscNumber != 4 || !reflect.DeepEqual(pos.Number, numbers[i]) {
			actual, _ := json.Marshal(track.Position())
			expected, _ := json.Marshal(want[i].Position())
			t.Errorf("%s track %d: %s, want %s", route, i, actual, expected)
		}
	}
}
