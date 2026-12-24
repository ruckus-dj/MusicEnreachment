//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingManualCanonicalWitnessIgnoresCacheDriftPostgreSQL(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		replace bool
	}{
		{name: "manual preview"},
		{name: "manual preview with replacement work", replace: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := context.Background()
			fixture := newIncomingMatchFixture(t, ctx, db)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			// Keep the saved member and file version, but give each analysis
			// its own work ID. The old work must not supply the association.
			replaceWork := func(previous uuid.UUID) uuid.UUID {
				t.Helper()
				next := uuid.New()
				exec(`UPDATE source_analysis_work SET current_location_id=NULL,invalidated_at=now() WHERE id=?`, previous)
				exec(`INSERT INTO source_analysis_work(id,location_id,current_location_id,source_root_id,configured_path,
					inventory_path,relative_path,size_bytes,mtime,sha256_enabled,origin_scan_operation_id)
					SELECT ?,location_id,location_id,source_root_id,configured_path,inventory_path,relative_path,
						size_bytes,mtime,true,origin_scan_operation_id FROM source_analysis_work WHERE id=?`, next, previous)
				exec(`INSERT INTO source_analysis_step(work_id,step,state,success_sha_variant_id,success_reuse_origin)
					VALUES (?,'sha256','succeeded',?,'executed')`, next, fixture.memberA)
				exec(`INSERT INTO source_analysis_step(work_id,step,state,success_metadata_result_id,success_reuse_origin)
					SELECT ?,'metadata','succeeded',success_metadata_result_id,'sha256'
					FROM source_analysis_step WHERE work_id=? AND step='metadata'`, next, previous)
				exec(`DELETE FROM source_work_variant_identity WHERE work_id=?`, previous)
				exec(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, next, fixture.memberA)
				return next
			}
			if scenario.replace {
				digest := sha256.Sum256([]byte("manual fixture A"))
				fixture.sourceSHA256A = digest[:]
				exec(`INSERT INTO media_variant(id,size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm)
					SELECT ?,size_bytes,?,now(),'SHA-256' FROM source_analysis_work WHERE id=?`, fixture.memberA, digest[:], fixture.workA)
				exec(`UPDATE source_location SET media_variant_id=? WHERE id=(SELECT location_id FROM source_analysis_work WHERE id=?)`,
					fixture.memberA, fixture.workA)
				fixture.workA = replaceWork(fixture.workA)
			}
			repo := persistence.NewIncomingMatchCandidateRepository(db)
			header := persistManualMatchFixture(t, db, fixture, "1")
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
			raw, err := json.Marshal(header.CanonicalDependencies)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_dependencies=?::jsonb WHERE group_id=?`, string(raw), fixture.group.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE provider_response_cache SET revision='raw-only-drift' WHERE provider_source_id=?`, fixture.source).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			assignments := []persistence.MatchingManualAssignment{{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1}}
			if _, err := db.NewRaw(`UPDATE provider_source_entity SET content_revision=content_revision+1 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, fixture.releaseKeys[0]).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
				t.Fatalf("changed canonical revision: %v", err)
			}
			var materialized int
			if err := db.NewRaw(`SELECT count(*) FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, fixture.provider, fixture.releaseID).Scan(ctx, &materialized); err != nil || materialized != 0 {
				t.Fatalf("stale decision materialized %d releases: %v", materialized, err)
			}
			if _, err := db.NewRaw(`UPDATE provider_source_entity SET content_revision=content_revision-1 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, fixture.releaseKeys[0]).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			preview, err := repo.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments)
			if err != nil {
				t.Fatal(err)
			}
			requestID := uuid.New()
			if scenario.replace {
				replaceWork(fixture.workA)
				changed := sha256.Sum256([]byte("different audio"))
				exec(`UPDATE media_variant SET source_sha256=? WHERE id=?`, changed[:], fixture.memberA)
				if _, err := repo.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, requestID); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
					t.Fatalf("changed SHA accepted after work replacement: %v", err)
				}
				exec(`UPDATE media_variant SET source_sha256=? WHERE id=?`, fixture.sourceSHA256A, fixture.memberA)
			}
			saved, err := repo.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, requestID)
			if err != nil {
				t.Fatalf("confirm canonical preview: %v", err)
			}
			if scenario.replace && (len(saved.ConfirmedSources) != 1 || saved.ConfirmedSources[0].MediaVariantID != fixture.memberA) {
				t.Fatalf("wrong source after work replacement: %+v", saved.ConfirmedSources)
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
		})
	}
}

func persistManualMatchFixture(t *testing.T, db *bun.DB, fixture *incomingMatchFixture, number string) *persistence.IncomingMatchEvaluationHeader {
	t.Helper()
	ctx := t.Context()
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
			"positions": []any{map[string]any{"track_id": fixture.trackID, "medium": 0, "position": 0, "recording_id": recordingKey, "displayed_number": number, "title": "Fixture Track"}}}},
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

	return header
}

func manualMatchConfirmation(t *testing.T, db *bun.DB, fixture *incomingMatchFixture, number string) func() error {
	t.Helper()
	ctx := t.Context()
	repo := persistence.NewIncomingMatchCandidateRepository(db)
	header := persistManualMatchFixture(t, db, fixture, number)
	assignments := []persistence.MatchingManualAssignment{{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1}}
	preview, err := repo.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments)
	if err != nil {
		t.Fatal(err)
	}
	requestID := uuid.New()
	return func() error {
		_, err := repo.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, requestID)
		return err
	}
}
