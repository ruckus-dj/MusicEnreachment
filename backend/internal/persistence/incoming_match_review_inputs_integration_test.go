//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMatchingReviewInputsUseCanonicalCreditsPostgreSQL(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	fixture := newIncomingMatchFixture(t, ctx, db, func(raw json.RawMessage) json.RawMessage {
		return json.RawMessage(strings.Replace(string(raw), `"name":"Fixture Artist","artist":`, `"artist":`, 1))
	})
	repo := persistence.NewIncomingMatchCandidateRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	evaluation := fixture.evaluation(nil)
	canonical, err := cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, evaluation.Provider.Endpoint,
		evaluation.Provider.ConfigurationIdentity, fixture.releaseKeys[:1], []string{fixture.cacheKey})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Replace(ctx, evaluation); err != nil {
		t.Fatal(err)
	}
	header, _ := mustIncomingMatchResult(t, ctx, repo, fixture.group.ID)
	proof, err := json.Marshal(canonical.CanonicalDependencies)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_match_evaluation SET canonical_dependencies=?::jsonb WHERE group_id=?`, string(proof), fixture.group.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist SET name='Changed Registry Artist'
		WHERE provider_id=? AND provider_key='cccccccc-cccc-4ccc-8ccc-cccccccccccc'`, fixture.provider); err != nil {
		t.Fatal(err)
	}
	// Simulate a mutable legacy credit projection that disagrees with the
	// embedded release observation.
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_release_artist_credit SET name='Changed Registry Artist'
		WHERE provider_source_id=? AND release_id=?`, fixture.source, fixture.releaseID); err != nil {
		t.Fatal(err)
	}
	captures, got, err := repo.ReadMatchingReviewInputs(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseKeys[:1], []string{fixture.cacheKey})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Releases) == 0 || got.Releases[0].Credits[0].Name != "Fixture Artist" {
		t.Fatalf("canonical embedded credit not used: %+v", got.Releases)
	}
	keys := map[uuid.UUID]service.MatchingSearchKeys{fixture.memberA: {Release: fixture.cacheKey}}
	wantEdges, err := service.BuildLayoutMatchingInputs(captures, canonical, keys, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotEdges, err := service.BuildLayoutMatchingInputs(captures, got, keys, nil)
	if err != nil || len(gotEdges) == 0 || !reflect.DeepEqual(gotEdges, wantEdges) {
		t.Fatalf("review scores differ from canonical evaluation: got=%+v want=%+v err=%v", gotEdges, wantEdges, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_match_evaluation SET canonical_dependencies=NULL WHERE group_id=?`, fixture.group.ID); err != nil {
		t.Fatal(err)
	}
	_, legacy, err := repo.ReadMatchingReviewInputs(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseKeys[:1], []string{fixture.cacheKey})
	if err != nil || len(legacy.Releases) == 0 || legacy.Releases[0].Credits[0].Name != "Changed Registry Artist" {
		t.Fatalf("legacy reader did not retain projected credit: %+v err=%v", legacy.Releases, err)
	}
}
