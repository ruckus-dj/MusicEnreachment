//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestIncomingMatchEvaluationCASDistinguishesNeverAndEmptyAndSerializesWriters(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixture := newIncomingMatchFixture(t, ctx, db)
	repository := persistence.NewIncomingMatchCandidateRepository(db)
	evaluation := fixture.evaluation(nil)

	if err := repository.ReplaceIfCurrent(ctx, evaluation, map[uuid.UUID]*string{fixture.group.ID: nil}); err != nil {
		t.Fatalf("publish initial evaluated-empty result: %v", err)
	}
	header, candidates := mustIncomingMatchResult(t, ctx, repository, fixture.group.ID)
	if header.EvaluationRevision == "" || len(candidates) != 0 {
		t.Fatalf("evaluated-empty header = %#v candidates=%#v", header, candidates)
	}
	if err := repository.ReplaceIfCurrent(ctx, evaluation, map[uuid.UUID]*string{fixture.group.ID: nil}); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("nil prior revision against evaluated-empty result = %v, want conflict", err)
	}

	prior := header.EvaluationRevision
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			results <- repository.ReplaceIfCurrent(ctx, evaluation, map[uuid.UUID]*string{fixture.group.ID: &prior})
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	var successes, conflicts int
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, persistence.ErrIncomingMatchConflict):
			conflicts++
		default:
			t.Fatalf("concurrent CAS returned unexpected error: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent CAS outcomes = %d successes, %d conflicts", successes, conflicts)
	}
	updated, _, err := repository.Get(ctx, fixture.group.ID)
	if err != nil || updated == nil || updated.EvaluationRevision == prior {
		t.Fatalf("evaluation revision did not advance: %#v, err=%v", updated, err)
	}
}

func TestIncomingMatchEvaluationRejectsChangedSavedLocationWitness(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	fixture := newIncomingMatchFixture(t, ctx, db)
	evaluation := fixture.evaluation(nil)

	// Leave the current same-variant capture intact but make it differ from the
	// saved physical witness. A capture found by variant alone still looks valid.
	if _, err := db.ExecContext(ctx, `UPDATE incoming_group_member_location SET size_bytes=size_bytes+1
		WHERE group_id=? AND variant_id=?`, fixture.group.ID, fixture.memberA); err != nil {
		t.Fatal(err)
	}
	repository := persistence.NewIncomingMatchCandidateRepository(db)
	if err := repository.ReplaceIfCurrent(ctx, evaluation, map[uuid.UUID]*string{fixture.group.ID: nil}); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("publish with changed location witness = %v, want conflict", err)
	}
}

func TestIncomingMatchEvaluationRejectsStaleLookupAndUnownedDiscoveryPostgreSQL(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(context.Context, *testing.T, *bun.DB, *incomingMatchFixture, *persistence.IncomingMatchEvaluation)
	}{
		{
			name: "lookup revision changed",
			mutate: func(ctx context.Context, t *testing.T, db *bun.DB, fixture *incomingMatchFixture, evaluation *persistence.IncomingMatchEvaluation) {
				t.Helper()
				if _, err := db.ExecContext(ctx, `UPDATE provider_response_cache SET revision='changed'
					WHERE provider_source_id=? AND cache_key=?`, fixture.source, evaluation.Provider.CacheKey); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "lookup payload changed without revision change",
			mutate: func(ctx context.Context, t *testing.T, db *bun.DB, fixture *incomingMatchFixture, evaluation *persistence.IncomingMatchEvaluation) {
				t.Helper()
				if _, err := db.ExecContext(ctx, `UPDATE provider_response_cache SET payload=jsonb_set(payload, '{title}', '"changed"')
					WHERE provider_source_id=? AND cache_key=?`, fixture.source, evaluation.Provider.CacheKey); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "legacy unowned discovery requires replan",
			mutate: func(_ context.Context, _ *testing.T, _ *bun.DB, fixture *incomingMatchFixture, evaluation *persistence.IncomingMatchEvaluation) {
				evaluation.Provider.CacheRevisions = map[string]*string{fixture.cacheKey: nil}
				evaluation.Provider.CacheKey = fixture.cacheKey
				evaluation.Provider.CacheRevision = nil
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := context.Background()
			fixture := newIncomingMatchFixture(t, ctx, db)
			evaluation := fixture.evaluation(nil)
			test.mutate(ctx, t, db, fixture, &evaluation)
			repository := persistence.NewIncomingMatchCandidateRepository(db)
			if err := repository.ReplaceIfCurrent(ctx, evaluation, map[uuid.UUID]*string{fixture.group.ID: nil}); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
				t.Fatalf("publish stale or unowned evidence = %v, want conflict", err)
			}
			header, _, err := repository.Get(ctx, fixture.group.ID)
			if err != nil || header != nil {
				t.Fatalf("rejected evaluation published header=%#v, err=%v", header, err)
			}
		})
	}
}
