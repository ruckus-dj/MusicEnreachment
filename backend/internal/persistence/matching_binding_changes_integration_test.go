//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingSharedBindingReconciliationPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"automatic", "manual"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			fixture := newIncomingMatchFixture(t, ctx, db)
			repo := persistence.NewIncomingMatchCandidateRepository(db)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			read := func(query string, args []any, dest ...any) {
				t.Helper()
				if err := db.NewRaw(query, args...).Scan(ctx, dest...); err != nil {
					t.Fatal(err)
				}
			}

			// A second release position shares the recording and credits the
			// same provider artist, but is on a different local track.
			var otherEdition, providerRecording uuid.UUID
			var recordingKey string
			read(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`,
				[]any{fixture.provider, fixture.releaseKeys[1]}, &otherEdition)
			read(`SELECT recording.id,recording.provider_key
				FROM provider_release_track track JOIN provider_recording recording
					ON recording.provider_id=track.provider_id AND recording.id=track.recording_id
				WHERE track.id=?`, []any{fixture.trackID}, &providerRecording, &recordingKey)
			otherRelease, otherTrack, otherPosition := uuid.New(), uuid.New(), uuid.New()
			unrelatedRelease, unrelatedTrack, unrelatedPosition := uuid.New(), uuid.New(), uuid.New()
			recordingRelease, recordingPosition := uuid.New(), uuid.New()
			artistPosition, artistID := uuid.New(), uuid.New()
			exec(`INSERT INTO local_artist(id,name) VALUES (?,'Local credit')`, artistID)
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Other edition'),(?,'Recording only'),(?,'Unrelated')`,
					otherRelease, recordingRelease, unrelatedRelease); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name)
					VALUES (?,0,?,'Local credit'),(?,0,?,'Local credit'),(?,0,?,'Local credit')`,
					otherRelease, artistID, recordingRelease, artistID, unrelatedRelease, artistID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO local_track(id,title) VALUES (?,'Other track'),(?,'Unrelated track')`, otherTrack, unrelatedTrack)
			exec(testpostgres.ManualBindingSQL("release", 1), fixture.provider, otherEdition, otherRelease)
			exec(`INSERT INTO provider_source_release_artist_credit
				(provider_source_id,provider_id,release_id,position,artist_id,authority,fetch_order)
				SELECT provider_source_id,provider_id,?,position,artist_id,authority,fetch_order
				FROM provider_source_release_artist_credit WHERE provider_source_id=? AND release_id=?`,
				otherEdition, fixture.source, fixture.releaseID)
			if mode == "automatic" {
				// There is no binding yet; the provider track relation still
				// makes this position a consumer of the recording binding.
				providerTrack := uuid.New()
				exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
					VALUES (?,?,?,?,0,0,'1')`, providerTrack, fixture.provider, otherEdition, providerRecording)
				exec(testpostgres.ManualBindingSQL("track", 1), fixture.provider, providerTrack, otherTrack)
				exec(`WITH fixture_position AS (
					INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0),(?,?,?,0) RETURNING release_id, medium
				), fixture_medium AS (
					INSERT INTO release_medium(release_id,medium)
					SELECT DISTINCT release_id, medium FROM fixture_position
					ON CONFLICT (release_id,medium) DO NOTHING
				) SELECT 1 FROM fixture_position`,
					otherPosition, otherRelease, otherTrack, recordingPosition, recordingRelease, otherTrack)
			} else {
				// Confirmation promotes the retained automatic binding.
				sharedRecording := uuid.New()
				if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO local_recording(id,title) VALUES (?,'Shared recording')`, sharedRecording); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `WITH fixture_position AS (
						INSERT INTO release_track(id,release_id,track_id,recording_id,position) VALUES (?,?,?,?,0),(?,?,?,?,0) RETURNING release_id, medium
					), fixture_medium AS (
						INSERT INTO release_medium(release_id,medium)
						SELECT DISTINCT release_id, medium FROM fixture_position
						ON CONFLICT (release_id,medium) DO NOTHING
					) SELECT 1 FROM fixture_position`,
						otherPosition, otherRelease, otherTrack, sharedRecording, recordingPosition, recordingRelease, otherTrack, sharedRecording)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				exec(testpostgres.BindingSQL("recording", `VALUES (?,?,?,'automatic','matching')`), fixture.provider, providerRecording, sharedRecording)
			}
			exec(`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0),(?,?,?,1) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`,
				unrelatedPosition, unrelatedRelease, unrelatedTrack, artistPosition, otherRelease, unrelatedTrack)
			// A mapped provider track from the selected edition can live on
			// another local release without being one of the assigned tracks.
			releasePosition, releaseTrack := uuid.New(), uuid.New()
			unassignedProviderTrack, unassignedRecording := uuid.New(), uuid.New()
			exec(`INSERT INTO local_track(id,title) VALUES (?,'Unassigned track')`, releaseTrack)
			exec(`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,1) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`,
				releasePosition, unrelatedRelease, releaseTrack)
			exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Unassigned recording')`,
				unassignedRecording, fixture.provider, uuid.New())
			exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
				VALUES (?,?,?,?,0,9,'10')`, unassignedProviderTrack, fixture.provider, fixture.releaseID, unassignedRecording)
			exec(testpostgres.ManualBindingSQL("track", 1), fixture.provider, unassignedProviderTrack, releaseTrack)
			testpostgres.SeedCatalogRevisions(t, db)

			evaluation := fixture.evaluation([]persistence.IncomingMatchCandidate{
				fixture.candidate(fixture.memberA, .95), fixture.candidate(fixture.memberB, .95),
			})
			evaluation.Groups[0].Evidence = matchingApplyEvidence(t, fixture, fixture.trackID)
			assignments := []persistence.MatchingManualAssignment{
				{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1},
			}
			if mode == "manual" {
				var evidence map[string]json.RawMessage
				if err := json.Unmarshal(evaluation.Groups[0].Evidence, &evidence); err != nil {
					t.Fatal(err)
				}
				proposal, err := json.Marshal(map[string]any{
					"version": 1, "group_id": fixture.group.ID,
					"releases": []any{map[string]any{
						"provider_release_id": fixture.releaseID, "release_id": fixture.releaseKeys[0],
						"title": "Fixture Album", "tracklist_complete": true,
						"positions": []any{map[string]any{
							"track_id": fixture.trackID, "medium": 0, "position": 0,
							"recording_id": recordingKey, "displayed_number": "1", "title": "Fixture Track",
						}},
					}},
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
				canonical, err := persistence.NewProviderCacheRepository(db).ReadCanonicalMatchingData(ctx, persistence.MatchingCanonicalScope{
					ProviderSourceID: fixture.source, ConfigurationIdentity: evaluation.Provider.ConfigurationIdentity,
				}, []persistence.MatchingCanonicalKey{
					{Kind: "release", MBID: fixture.releaseKeys[0]}, {Kind: "release", MBID: fixture.releaseKeys[1]},
				}, nil)
				if err != nil || len(canonical.Missing) != 0 {
					t.Fatalf("read fixture canonical dependencies: missing=%v err=%v", canonical.Missing, err)
				}
				evaluation.Groups[0].CanonicalDependencies = &canonical.Dependencies
			}
			if err := repo.Replace(ctx, evaluation); err != nil {
				t.Fatal(err)
			}
			header, _ := mustIncomingMatchResult(t, ctx, repo, fixture.group.ID)
			apply := func() error {
				return repo.ApplyCurrentMatchingEvaluation(ctx, fixture.group.ID, header.EvaluationRevision)
			}
			if mode == "manual" {
				preview, err := repo.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments)
				if err != nil {
					t.Fatal(err)
				}
				requestID := uuid.New()
				apply = func() error {
					_, err := repo.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision,
						fixture.releaseID, assignments, preview.PreviewDigest, requestID)
					return err
				}
			}
			exec(`CREATE FUNCTION reject_matching_binding_request() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'injected binding reconciliation failure'; END $$`)
			exec(`CREATE TRIGGER reject_matching_binding_request BEFORE INSERT ON publication_reconciliation_dirty_scope
				FOR EACH ROW WHEN (NEW.scope='binding_change') EXECUTE FUNCTION reject_matching_binding_request()`)
			if err := apply(); err == nil || !strings.Contains(err.Error(), "injected binding reconciliation failure") {
				t.Fatalf("apply must fail when binding reconciliation fails: %v", err)
			}
			var pending int
			var method string
			read(`SELECT (SELECT count(*) FROM publication_reconciliation_request), COALESCE((
				SELECT method FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=?), '')`,
				[]any{fixture.provider, providerRecording}, &pending, &method)
			originalMethod := ""
			if mode == "manual" {
				originalMethod = "automatic"
			}
			if pending != 0 || method != originalMethod {
				t.Fatalf("failed apply leaked changes: pending=%d recording method=%q, want 0 and %q", pending, method, originalMethod)
			}
			exec(`DROP TRIGGER reject_matching_binding_request ON publication_reconciliation_dirty_scope`)
			if err := apply(); err != nil {
				t.Fatal(err)
			}

			var ownPosition uuid.UUID
			read(`SELECT position.id FROM release_track position JOIN provider_local_release binding
				ON binding.local_release_id=position.release_id WHERE binding.provider_id=? AND binding.provider_release_id=?`,
				[]any{fixture.provider, fixture.releaseID}, &ownPosition)
			assertRequest := func(position uuid.UUID, wantScope string) {
				t.Helper()
				var generation, scopes int
				var scope string
				read(`SELECT r.requested_generation,count(*),min(d.scope)
					FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d
						ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id
					WHERE r.position_id=? GROUP BY r.requested_generation`, []any{position}, &generation, &scopes, &scope)
				if generation != 1 || scopes != 1 || scope != wantScope {
					t.Fatalf("position %s: generation=%d scopes=%d scope=%q, want one %q request", position, generation, scopes, scope, wantScope)
				}
			}
			ownScope := "automatic_matching"
			if mode == "manual" {
				ownScope = "manual_confirmation"
			}
			assertRequest(ownPosition, ownScope)
			assertRequest(otherPosition, "binding_change")
			assertRequest(artistPosition, "binding_change")
			assertRequest(recordingPosition, "binding_change")
			assertRequest(releasePosition, "binding_change")
			var unrelatedRequests int
			read(`SELECT count(*) FROM publication_reconciliation_request WHERE position_id=?`, []any{unrelatedPosition}, &unrelatedRequests)
			if unrelatedRequests != 0 {
				t.Fatalf("unrelated position received %d reconciliation requests", unrelatedRequests)
			}
			if mode == "manual" {
				if err := apply(); err != nil {
					t.Fatalf("replay confirmation: %v", err)
				}
				assertRequest(otherPosition, "binding_change")
				assertRequest(artistPosition, "binding_change")
				assertRequest(recordingPosition, "binding_change")
				assertRequest(releasePosition, "binding_change")
			}
		})
	}
}
