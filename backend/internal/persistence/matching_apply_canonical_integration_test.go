//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMatchingCurrentCanonicalWitnessIgnoresCacheDriftPostgreSQL(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "apply"
		if manual {
			name = "manual preview"
		}
		t.Run(name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := context.Background()
			fixture := newIncomingMatchFixture(t, ctx, db)
			repo := persistence.NewIncomingMatchCandidateRepository(db)
			evaluation := fixture.evaluation([]persistence.IncomingMatchCandidate{
				fixture.candidate(fixture.memberA, .95), fixture.candidate(fixture.memberB, .95),
			})
			evaluation.Groups[0].Evidence = matchingApplyEvidence(t, fixture, fixture.trackID)
			var recordingKey string
			if err := db.NewRaw(`SELECT rec.provider_key FROM provider_release_track tr JOIN provider_recording rec ON rec.provider_id=tr.provider_id AND rec.id=tr.recording_id WHERE tr.id=?`, fixture.trackID).Scan(ctx, &recordingKey); err != nil {
				t.Fatal(err)
			}
			var evidence map[string]json.RawMessage
			if err := json.Unmarshal(evaluation.Groups[0].Evidence, &evidence); err != nil {
				t.Fatal(err)
			}
			proposal, err := json.Marshal(map[string]any{
				"version": 1, "group_id": fixture.group.ID,
				"releases": []any{map[string]any{"provider_release_id": fixture.releaseID, "release_id": fixture.releaseKeys[0], "title": "Fixture Album", "tracklist_complete": true,
					"positions": []any{map[string]any{"track_id": fixture.trackID, "medium": 0, "position": 0, "recording_id": recordingKey, "displayed_number": "1", "title": "Fixture Track"}}}},
				"files": []any{},
			})
			if err != nil {
				t.Fatal(err)
			}
			evidence["review_proposal"] = proposal
			evaluation.Groups[0].Evidence, err = json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			keys := make([]persistence.MatchingCanonicalKey, 0, len(fixture.releaseKeys))
			for _, key := range fixture.releaseKeys {
				keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: key})
			}
			data, err := persistence.NewProviderCacheRepository(db).ReadCanonicalMatchingData(ctx, persistence.MatchingCanonicalScope{
				ProviderSourceID: fixture.source, ConfigurationIdentity: evaluation.Provider.ConfigurationIdentity,
			}, keys, nil)
			if err != nil || len(data.Missing) != 0 {
				t.Fatalf("read canonical facts: missing=%v err=%v", data.Missing, err)
			}
			evaluation.Groups[0].CanonicalDependencies = &data.Dependencies
			if err := repo.Replace(ctx, evaluation); err != nil {
				t.Fatalf("persist marked evaluation: %v", err)
			}
			header, _ := mustIncomingMatchResult(t, ctx, repo, fixture.group.ID)
			if manual {
				if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_dependencies=NULL WHERE group_id=?`, fixture.group.ID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				for _, assignments := range [][]persistence.MatchingManualAssignment{
					nil, {{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1}},
				} {
					preview, err := repo.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments)
					if err != nil {
						t.Fatalf("legacy preview remains readable: %v", err)
					}
					if _, err := repo.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, uuid.New()); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
						t.Fatalf("legacy confirmation must conflict: %v", err)
					}
				}
				raw, err := json.Marshal(data.Dependencies)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_dependencies=?::jsonb WHERE group_id=?`, string(raw), fixture.group.ID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.NewRaw(`UPDATE provider_response_cache SET revision='raw-only-drift' WHERE provider_source_id=?`, fixture.source).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			assignments := []persistence.MatchingManualAssignment{{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1}}
			run := func() error {
				if manual {
					_, err := repo.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments)
					return err
				}
				return repo.ApplyCurrentMatchingEvaluation(ctx, fixture.group.ID, header.EvaluationRevision)
			}
			if _, err := db.NewRaw(`UPDATE provider_source_entity SET content_revision=content_revision+1 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, fixture.releaseKeys[0]).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if err := run(); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
				t.Fatalf("changed canonical revision: %v", err)
			}
			var materialized int
			if err := db.NewRaw(`SELECT count(*) FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, fixture.provider, fixture.releaseID).Scan(ctx, &materialized); err != nil || materialized != 0 {
				t.Fatalf("stale decision materialized %d releases: %v", materialized, err)
			}
			if _, err := db.NewRaw(`UPDATE provider_source_entity SET content_revision=content_revision-1 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, fixture.releaseKeys[0]).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if err := run(); err != nil {
				t.Fatalf("unchanged canonical facts with raw cache drift: %v", err)
			}
			if manual {
				preview, err := repo.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments)
				if err != nil {
					t.Fatal(err)
				}
				requestID := uuid.New()
				saved, err := repo.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, requestID)
				if err != nil {
					t.Fatalf("confirm canonical preview: %v", err)
				}
				if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_dependencies=NULL WHERE group_id=?`, fixture.group.ID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				replay, err := repo.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, requestID)
				if err != nil || replay.LocalReleaseID != saved.LocalReleaseID {
					t.Fatalf("legacy receipt replay: %+v, %v", replay, err)
				}
				if _, err := repo.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, nil, preview.PreviewDigest, requestID); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
					t.Fatalf("receipt intent conflict: %v", err)
				}
			}
		})
	}
}
