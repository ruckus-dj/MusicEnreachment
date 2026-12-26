package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMatchingCatalogSearch(t *testing.T) {
	t.Parallel()
	const mb, local = "musicbrainz", "local"
	policies := []persistence.CatalogPolicy{
		{Code: local, Priority: 20, Enabled: true},
		{Code: mb, Priority: 10, Enabled: true},
	}
	group := uuid.New()
	unique := func(code string, count int) *MatchingEvaluationDecision {
		d := &MatchingEvaluationDecision{
			Version: matchingDecisionVersion, GroupID: group, Outcome: MatchingDecisionOutcomeUnique,
			SelectedRelease: &MatchingDecisionSelectedRelease{ProviderReleaseID: uuid.New(), ProviderReleaseKey: code},
		}
		for i := 1; i <= count; i++ {
			d.Assignments = append(d.Assignments, MatchingDecisionAssignment{
				FileMemberID: domain.MediaVariantID{byte(i)}, ProviderTrackID: uuid.New(), Medium: 1, Position: i,
			})
		}
		return d
	}
	partial, full := unique(mb, 1), unique(local, 2)
	check := func(t *testing.T, rules []persistence.CatalogPolicy, results map[string]catalogSearchResult, want string, state MatchingGroupDecision) {
		t.Helper()
		before := slices.Clone(rules)
		code, got := chooseMatchingCatalog(group, rules, results)
		if code != want || got != state || !slices.Equal(before, rules) {
			t.Fatalf("got (%q, %s), want (%q, %s), policies %v -> %v", code, got, want, state, before, rules)
		}
	}

	for _, first := range []string{local, mb} {
		t.Run(first+" first", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan string, 2)
				release := map[string]chan struct{}{mb: make(chan struct{}), local: make(chan struct{})}
				answers := map[string]*MatchingEvaluationDecision{mb: partial, local: full}
				identified := []domain.IdentificationResult{
					{FileID: "a", State: domain.IdentificationReady},
					{FileID: "b", State: domain.IdentificationFailed},
				}
				if !identificationComplete(identified) {
					t.Fatal("completed identification blocked search")
				}
				out := startCatalogSearches(t.Context(), policies, func(_ context.Context, code string) (*MatchingEvaluationDecision, error) {
					started <- code
					<-release[code]
					return answers[code], nil
				})
				if a, b := <-started, <-started; a == b || release[a] == nil || release[b] == nil {
					t.Errorf("started %q and %q", a, b)
				}
				results := make(map[string]catalogSearchResult)
				receive := func(code string) {
					close(release[code])
					r, ok := <-out
					if !ok || r.code != code || r.decision != answers[code] || r.finalErr != nil {
						t.Errorf("expected %s result, got %+v", code, r)
					}
					results[r.code] = r
				}
				receive(first)
				localFirst := slices.Clone(policies)
				localFirst[0].Priority = 5
				if first == local {
					check(t, localFirst, results, local, MatchingDecisionSelected)
				} else {
					check(t, localFirst, results, "", MatchingDecisionDeferred)
				}
				if first == local {
					check(t, policies, results, "", MatchingDecisionDeferred)
					receive(mb)
				} else {
					check(t, policies, results, mb, MatchingDecisionSelected)
					receive(local)
				}
				if _, ok := <-out; ok {
					t.Fatal("extra catalog result")
				}
				check(t, localFirst, results, local, MatchingDecisionSelected)
				for range 2 {
					check(t, policies, results, mb, MatchingDecisionSelected)
				}
				if len(partial.Assignments) != 1 || len(full.Assignments) != 2 {
					t.Fatal("catalog assignments changed")
				}
			})
		})
	}

	finalErr := errors.New("catalog unavailable")
	t.Run("fallback", func(t *testing.T) {
		results := map[string]catalogSearchResult{local: {code: local, decision: full}}
		out := startCatalogSearches(t.Context(), policies[1:], func(context.Context, string) (*MatchingEvaluationDecision, error) { return nil, nil })
		retry, ok := <-out
		if !ok || retry.code != mb || retry.decision != nil || retry.finalErr != nil {
			t.Fatalf("unexpected retry result %+v", retry)
		}
		results[mb] = retry
		check(t, policies, results, "", MatchingDecisionDeferred)
		results[mb] = catalogSearchResult{code: mb, finalErr: finalErr}
		check(t, policies, results, local, MatchingDecisionSelected)
		for _, outcome := range []MatchingEvaluationDecisionOutcome{MatchingDecisionOutcomeTie, MatchingDecisionOutcomeReview} {
			results[mb] = catalogSearchResult{code: mb, decision: &MatchingEvaluationDecision{
				Version: matchingDecisionVersion, GroupID: group, Outcome: outcome,
			}}
			check(t, policies, results, "", MatchingDecisionReview)
		}
		results[mb] = catalogSearchResult{code: mb, decision: &MatchingEvaluationDecision{
			Version: matchingDecisionVersion, GroupID: group, Outcome: MatchingDecisionOutcomeInfeasible,
		}}
		check(t, policies, results, local, MatchingDecisionSelected)
		results[local] = catalogSearchResult{code: local, finalErr: finalErr}
		check(t, policies, results, "", MatchingDecisionReview)
	})

	t.Run("interrupted searches", func(t *testing.T) {
		for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
			out := startCatalogSearches(t.Context(), policies[1:], func(context.Context, string) (*MatchingEvaluationDecision, error) {
				return nil, err
			})
			check(t, policies, map[string]catalogSearchResult{
				mb: <-out, local: {code: local, decision: full},
			}, "", MatchingDecisionDeferred)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		out := startCatalogSearches(ctx, policies[1:], func(context.Context, string) (*MatchingEvaluationDecision, error) {
			cancel()
			return partial, nil
		})
		if _, ok := <-out; ok {
			t.Fatal("returned a decision after cancellation")
		}
	})

	t.Run("invalid evidence blocks fallback", func(t *testing.T) {
		foreign, broken := *partial, *partial
		foreign.GroupID = uuid.New()
		broken.Assignments = nil
		for _, d := range []*MatchingEvaluationDecision{&foreign, &broken} {
			results := map[string]catalogSearchResult{mb: {code: mb, decision: d}, local: {code: local, decision: full}}
			check(t, policies, results, "", MatchingDecisionDeferred)
		}
	})

	t.Run("policy", func(t *testing.T) {
		results := map[string]catalogSearchResult{mb: {code: mb, decision: partial}, local: {code: local, decision: full}}
		rules := slices.Clone(policies)
		rules[0].Priority = 5
		check(t, rules, results, local, MatchingDecisionSelected)
		rules[0].Priority = 10
		check(t, rules, results, mb, MatchingDecisionSelected)
		rules[1].Enabled = false
		check(t, rules, results, local, MatchingDecisionSelected)
		out := startCatalogSearches(t.Context(), rules, func(_ context.Context, code string) (*MatchingEvaluationDecision, error) {
			if code != local {
				t.Errorf("searched disabled catalog %q", code)
			}
			return nil, finalErr
		})
		if r := <-out; r.code != local || !errors.Is(r.finalErr, finalErr) || r.decision != nil {
			t.Fatalf("unexpected failure result %+v", r)
		}
		if _, ok := <-out; ok {
			t.Fatal("extra result for disabled catalog")
		}
	})

	t.Run("AcoustID barrier", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, state := range []domain.IdentificationState{domain.IdentificationPending, "unknown"} {
			if identificationComplete([]domain.IdentificationResult{{State: domain.IdentificationReady}, {State: state}}) {
				t.Fatal("incomplete identification allowed search")
			}
		}
		out := startCatalogSearches(ctx, policies, func(context.Context, string) (*MatchingEvaluationDecision, error) {
			t.Error("started search after cancellation")
			return nil, nil
		})
		if _, ok := <-out; ok {
			t.Fatal("unexpected catalog result after cancellation")
		}
	})
}
