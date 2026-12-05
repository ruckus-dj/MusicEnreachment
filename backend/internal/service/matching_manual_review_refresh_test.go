package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type manualRefreshTestStore struct {
	artistMatchingReviewRefreshStore
	snapshot  persistence.ManualMatchingRunSnapshot
	loads     int
	publishes int
}

func (s *manualRefreshTestStore) LoadCanonicalManualMatchingReviewRefresh(context.Context, persistence.MatchingCanonicalReviewDrift) (persistence.ManualMatchingRunSnapshot, bool, error) {
	s.loads++
	return s.snapshot, true, nil
}

func (s *manualRefreshTestStore) PublishCanonicalManualMatchingReviewRefresh(context.Context, persistence.MatchingCanonicalReviewDrift, persistence.ManualMatchingRunSnapshot, persistence.IncomingMatchEvaluation) (bool, error) {
	s.publishes++
	return true, nil
}

type manualRefreshTestProvider struct {
	staticMatchingProvider
	releases, keys []string
	graph          persistence.ProviderMatchingSnapshot
	err            error
}

type failingManualEvaluationStore struct {
	matchingEvaluationStore
	err error
}

func (s failingManualEvaluationStore) Get(context.Context, uuid.UUID) (*persistence.IncomingMatchEvaluationHeader, []persistence.IncomingMatchCandidate, error) {
	return nil, nil, s.err
}

func (p *manualRefreshTestProvider) GetCanonicalMusicBrainzMatchingSnapshot(_ context.Context, _, _ string, releases, keys []string) (persistence.ProviderMatchingSnapshot, error) {
	p.releases, p.keys = releases, keys
	return p.graph, p.err
}

func TestCanonicalManualRefreshRequiresCompleteGraph(t *testing.T) {
	group, release, source := uuid.New(), uuid.New(), uuid.New()
	store := &manualRefreshTestStore{snapshot: persistence.ManualMatchingRunSnapshot{
		GroupID: group, RequestID: uuid.New(), RunID: uuid.New(), LookupOperationID: uuid.New(),
		SelectedReleaseMBID: release, CacheKey: "release-lookup:" + release.String(),
		AcceptedProviderSourceID: source, AcceptedConfigurationID: "config",
		AcceptedPayloadSHA256: strings.Repeat("a", 64), AcceptedProjectionSHA256: strings.Repeat("b", 64),
	}}
	provider := &manualRefreshTestProvider{}
	detector := &ArtistMatchingReviewRefreshDetector{candidates: store, evaluator: &MatchingEvaluationService{
		provider: provider, config: staticMatchingConfig{config: settings.MusicBrainzConfig{Identity: "config"}},
	}}
	drift := persistence.MatchingCanonicalReviewDrift{GroupID: group, EvaluationRevision: "current"}
	for _, mode := range []string{"automatic", "manual"} {
		t.Run(mode, func(t *testing.T) {
			drift.AuthorityMode = mode
			before := store.loads
			refreshed, err := detector.refreshCanonicalManual(context.Background(), drift)
			if err != nil || refreshed || store.publishes != 0 || store.loads != before+1 {
				t.Fatalf("incomplete graph: refreshed=%v loads=%d publishes=%d err=%v", refreshed, store.loads, store.publishes, err)
			}
			if len(provider.releases) != 1 || provider.releases[0] != release.String() || len(provider.keys) != 0 {
				t.Fatalf("unexpected canonical scope: releases=%v cache keys=%v", provider.releases, provider.keys)
			}
		})
	}
	for _, mode := range []string{"manual_review", "", "invalid"} {
		drift.AuthorityMode = mode
		before := store.loads
		_, err := detector.refreshCanonicalManual(context.Background(), drift)
		if err != nil || store.loads != before {
			t.Fatalf("invalid authority %q loaded: loads=%d err=%v", mode, store.loads, err)
		}
	}
	drift.AuthorityMode = "manual"
	provider.err = fmt.Errorf("missing graph: %w", persistence.ErrMatchingCanonicalGraphUnavailable)
	if refreshed, err := detector.refreshCanonicalManual(context.Background(), drift); refreshed || err != nil {
		t.Fatalf("unavailable graph: refreshed=%t err=%v", refreshed, err)
	}
	failure := errors.New("database down")
	provider.err = failure
	if refreshed, err := detector.refreshCanonicalManual(context.Background(), drift); refreshed || !errors.Is(err, failure) {
		t.Fatalf("graph read failure: refreshed=%t err=%v", refreshed, err)
	}
	provider.err = nil
	deps := persistence.MatchingCanonicalDependencies{SchemaVersion: 1,
		Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "config"},
		Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: release.String(), ContentRevision: 1}},
		Discographies: []persistence.MatchingCanonicalDiscographyRef{}}
	provider.graph = persistence.ProviderMatchingSnapshot{
		Source:                persistence.ProviderSource{ID: source, ConfigurationIdentity: "config"},
		Releases:              []persistence.MatchingRelease{{ProviderKey: release.String(), Complete: true}},
		CanonicalDependencies: &deps,
	}
	store.snapshot.OriginalMembers, _ = json.Marshal([]persistence.IncomingMatchMemberFence{{FileMemberID: uuid.New(), WorkID: uuid.New()}})
	detector.evaluator.groups = staticMatchingGroups{}
	detector.evaluator.captures = &blockingMatchingCaptures{}
	detector.evaluator.results = failingManualEvaluationStore{err: failure}
	if refreshed, err := detector.refreshCanonicalManual(context.Background(), drift); refreshed || !errors.Is(err, failure) {
		t.Fatalf("evaluation read failure: refreshed=%t err=%v", refreshed, err)
	}
	store.snapshot.OriginalMembers = []byte(`[]`)
	if refreshed, err := detector.refreshCanonicalManual(context.Background(), drift); refreshed || err != nil {
		t.Fatalf("invalid immutable scope: refreshed=%t err=%v", refreshed, err)
	}
}
