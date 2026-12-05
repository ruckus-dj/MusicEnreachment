package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type canonicalDriftTestStore struct {
	candidates []persistence.MatchingCanonicalReviewDrift
	marked     []uuid.UUID
}

func TestCanonicalDriftRetryAndInfrastructureErrorsDoNotStopPage(t *testing.T) {
	first := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	second := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	third := uuid.MustParse("00000000-0000-0000-0000-000000000003")
	store := &canonicalDriftTestStore{candidates: []persistence.MatchingCanonicalReviewDrift{
		{GroupID: first}, {GroupID: second}, {GroupID: third},
	}}
	failure := errors.New("database unavailable")
	calls := 0
	detector := (&ArtistMatchingReviewRefreshDetector{}).WithWorkAdmission(func(context.Context, func(context.Context) error) error {
		calls++
		switch calls {
		case 1:
			return fmt.Errorf("publish CAS: %w", persistence.ErrMatchingCanonicalDependenciesStale)
		case 2:
			return failure
		default:
			return nil
		}
	})
	problems := detector.refreshCanonicalDrift(context.Background(), store, 10, 1)
	if calls != 3 || len(problems) != 1 || !errors.Is(problems[0], failure) || len(store.marked) != 0 {
		t.Fatalf("calls=%d problems=%v marked=%v", calls, problems, store.marked)
	}
}

func TestCanonicalArtistGraphUnavailableIsNarrow(t *testing.T) {
	for _, test := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("lookup: %w", persistence.ErrMatchingCanonicalGraphUnavailable), true},
		{errors.New("connection refused"), false},
		{errors.New("canonical matching release is missing or incomplete"), false},
	} {
		got := canonicalReviewGraphReadError(context.Background(), test.err)
		if (got == nil) != test.want || got != nil && !errors.Is(got, test.err) {
			t.Errorf("%v: got %v, unavailable=%t", test.err, got, test.want)
		}
	}
}

func TestCanonicalArtistInvalidDependenciesAreNotRetryable(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	valid := persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	invalid := valid
	invalid.Entities = nil
	if _, err := mergeCanonicalArtistReviewDependencies(valid, invalid); !errors.Is(err, errCanonicalArtistReviewUnprovable) {
		t.Fatalf("invalid graph: %v", err)
	}
	store := &canonicalDriftTestStore{}
	candidate := persistence.MatchingCanonicalReviewDrift{GroupID: uuid.New()}
	err := runCanonicalReviewCandidate(context.Background(), store, candidate, func(context.Context, persistence.MatchingCanonicalReviewDrift) (bool, error) {
		return false, nil // graph missing or unprovable
	})
	if err != nil || len(store.marked) != 1 || store.marked[0] != candidate.GroupID {
		t.Fatalf("unprovable graph err=%v marked=%v", err, store.marked)
	}
}

func TestCanonicalDriftRefreshRespectsBudgetAndAdmission(t *testing.T) {
	first := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	second := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	store := &canonicalDriftTestStore{candidates: []persistence.MatchingCanonicalReviewDrift{
		{GroupID: first, EvaluationRevision: "one"},
		{GroupID: second, EvaluationRevision: "two"},
	}}
	detector := &ArtistMatchingReviewRefreshDetector{}
	if problems := detector.refreshCanonicalDrift(context.Background(), store, 1, 1); len(problems) != 0 {
		t.Fatal(problems)
	}
	if detector.canonicalCursor != first || len(store.marked) != 1 {
		t.Fatalf("cursor=%s marked=%v", detector.canonicalCursor, store.marked)
	}
	detector.WithWorkAdmission(func(context.Context, func(context.Context) error) error {
		return persistence.ErrToolInstallationActive
	})
	if problems := detector.refreshCanonicalDrift(context.Background(), store, 1, 1); len(problems) != 0 {
		t.Fatal(problems)
	}
	if detector.canonicalCursor != first || len(store.marked) != 1 {
		t.Fatal("blocked work advanced cursor or marked a review")
	}
	detector.WithWorkAdmission(nil)
	if problems := detector.refreshCanonicalDrift(context.Background(), store, 1, 1); len(problems) != 0 {
		t.Fatal(errors.Join(problems...))
	}
	if detector.canonicalCursor != second || len(store.marked) != 2 || store.marked[1] != second {
		t.Fatalf("cursor=%s marked=%v", detector.canonicalCursor, store.marked)
	}
}

func (store *canonicalDriftTestStore) ListMatchingCanonicalReviewDrift(_ context.Context, after uuid.UUID, limit int) ([]persistence.MatchingCanonicalReviewDrift, error) {
	var page []persistence.MatchingCanonicalReviewDrift
	for _, candidate := range store.candidates {
		if candidate.GroupID.String() > after.String() && len(page) < limit {
			page = append(page, candidate)
		}
	}
	return page, nil
}

func (store *canonicalDriftTestStore) MarkMatchingCanonicalReviewStale(_ context.Context, candidate persistence.MatchingCanonicalReviewDrift) (bool, error) {
	store.marked = append(store.marked, candidate.GroupID)
	return true, nil
}

func TestCanonicalDriftRefreshOnlyMarksAffectedReview(t *testing.T) {
	affected := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	unaffected := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	store := &canonicalDriftTestStore{candidates: []persistence.MatchingCanonicalReviewDrift{
		{GroupID: affected, EvaluationRevision: "old"},
	}}
	admitted := 0
	detector := (&ArtistMatchingReviewRefreshDetector{}).WithWorkAdmission(func(ctx context.Context, work func(context.Context) error) error {
		admitted++
		return work(ctx)
	})
	if problems := detector.refreshCanonicalDrift(context.Background(), store, 10, 1); len(problems) != 0 {
		t.Fatal(problems)
	}
	if admitted != 1 || len(store.marked) != 1 || store.marked[0] != affected || store.marked[0] == unaffected {
		t.Fatalf("admitted=%d marked=%v", admitted, store.marked)
	}
	// The store boundary exposes only stale marking, not reconciliation or apply.
}

func TestCanonicalArtistReviewRaceRetriesWithoutStaling(t *testing.T) {
	group := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	release := uuid.MustParse("00000000-0000-0000-0000-000000000002").String()
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	headers := persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: release, ContentRevision: 1}},
		Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	graph := headers
	graph.Entities = []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: release, ContentRevision: 2}}
	store := &canonicalDriftTestStore{candidates: []persistence.MatchingCanonicalReviewDrift{
		{GroupID: group, EvaluationRevision: "old", AuthorityMode: "automatic"},
	}}
	writes, applies := 0, 0
	detector := (&ArtistMatchingReviewRefreshDetector{}).WithWorkAdmission(func(ctx context.Context, _ func(context.Context) error) error {
		return runCanonicalReviewCandidate(ctx, store, store.candidates[0], func(context.Context, persistence.MatchingCanonicalReviewDrift) (bool, error) {
			if _, err := mergeCanonicalArtistReviewDependencies(headers, graph); err != nil {
				return false, err
			}
			writes++ // review-only publisher
			return true, nil
		})
	})
	if problems := detector.refreshCanonicalDrift(context.Background(), store, 10, 1); len(problems) != 0 {
		t.Fatal(problems)
	}
	if writes != 0 || len(store.marked) != 0 {
		t.Fatalf("raced refresh wrote=%d marked=%v", writes, store.marked)
	}
	graph.Entities[0].ContentRevision = 1
	if problems := detector.refreshCanonicalDrift(context.Background(), store, 10, 1); len(problems) != 0 {
		t.Fatal(problems)
	}
	if writes != 1 || len(store.marked) != 0 || applies != 0 {
		t.Fatalf("stable refresh wrote=%d marked=%v applied=%d", writes, store.marked, applies)
	}
}
