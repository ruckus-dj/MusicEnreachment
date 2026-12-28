//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzReleaseMergeConcurrentEditionAttachmentPostgreSQL(t *testing.T) {
	t.Parallel()
	db, repo, source := openMusicBrainzMergeMatrix(t)
	for _, tc := range []struct {
		name, mutation, conflict string
		commit                   bool
	}{
		{"rolled_back_attachment", "attachment", "", false},
		{"committed_attachment", "attachment", "shared_local_track", true},
		{"rolled_back_recording_retarget", "retarget", "", false},
		{"committed_recording_retarget", "retarget", "local_recording_conflict", true},
		{"rolled_back_position_insert", "position", "", false},
		{"committed_position_insert", "position", "release_positions_unverified", true},
		{"rolled_back_recording_alias_delete", "alias_delete", "", false},
		{"committed_recording_alias_delete", "alias_delete", "release_positions_unverified", true},
		{"committed_recording_alias_insert_after_conflict", "alias_insert", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			exec := musicBrainzMergeTestExec(t, ctx, db)
			// Share artist, recording and track MBIDs only within this pair.
			artistKey, recordingKey, trackKey := uuid.NewString(), uuid.NewString(), uuid.NewString()
			oldKey, targetKey := uuid.NewString(), uuid.NewString()
			oldGraph := publicationProviderGraphForKeys(oldKey, artistKey, recordingKey, trackKey)
			base := publicationProviderGraphForKeys(targetKey, artistKey, recordingKey, trackKey)
			oldRelease, oldTrack := oldGraph.Releases[0].ID, oldGraph.Tracks[0].ID
			for _, graph := range []ProviderGraph{oldGraph, base} {
				var fields, raw map[string]any
				if err := json.Unmarshal(graph.Entities[0].Fields, &fields); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(graph.Releases[0].RawSource, &raw); err != nil {
					t.Fatal(err)
				}
				fields["media"] = raw["media"]
				fields["id"] = graph.Releases[0].ProviderKey
				encodedFields, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				graph.Entities[0].Fields = encodedFields
				graph.Entities[0].FieldEvidence["media"] = catalogdb.FieldEvidence{Authority: 3}
				graph.Entities = graph.Entities[:1]
				graph.Artists[0] = ProviderArtist{ID: graph.Artists[0].ID, ProviderKey: graph.Artists[0].ProviderKey}
				ticket, err := repo.BeginRefresh(ctx, source.ID, "release-lookup:"+graph.Releases[0].ProviderKey, source.ConfigurationIdentity)
				if err != nil {
					t.Fatal(err)
				}
				if err := repo.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: graph.Releases[0].RawSource, Graph: graph}); err != nil {
					t.Fatal(err)
				}
			}
			local, other, artist, recording, track, position := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
			exec(`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, artist)
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'local'),(?,'other')`, local, other); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist',''),(?,0,?,'artist','')`, local, artist, other, artist); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO local_recording(id,title) VALUES (?,'recording')`, recording); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'track')`, track); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `WITH fixture_position AS (
					INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,0) RETURNING release_id, medium
				), fixture_medium AS (
					INSERT INTO release_medium(release_id,medium)
					SELECT DISTINCT release_id, medium FROM fixture_position
					ON CONFLICT (release_id,medium) DO NOTHING
				) SELECT 1 FROM fixture_position`, position, local, track, recording)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			exec(testpostgres.ManualBindingSQL("release", 1), source.ProviderID, oldRelease, local)
			exec(testpostgres.ManualBindingSQL("track", 1), source.ProviderID, oldTrack, track)
			exec(testpostgres.ManualBindingSQL("recording", 1), source.ProviderID, base.Recordings[0].ID, recording)
			unrelated, newTrack, newRecording, newPosition := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'unrelated')`, unrelated, source.ProviderID, uuid.NewString())
			exec(`INSERT INTO local_track(id,title) VALUES (?,'new track')`, newTrack)
			recordingAliasKey := uuid.NewString()
			targetRecordingKey := base.Recordings[0].ProviderKey
			insertAlias := testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias
				(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
				VALUES (?,'recording',?,?,?,?,?,1)`)
			aliasArgs := []any{source.ProviderID, recordingAliasKey, targetRecordingKey, targetRecordingKey,
				source.ID, source.ConfigurationIdentity}
			if tc.mutation == "alias_delete" || tc.mutation == "alias_insert" {
				recordingAliasID := uuid.New()
				exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'recording alias')`,
					recordingAliasID, source.ProviderID, recordingAliasKey)
				// The source witness still refers to the canonical recording.
				// Only the accepted alias makes the registry track agree with it.
				exec(`UPDATE provider_release_track SET recording_id=? WHERE provider_id=? AND id=?`,
					recordingAliasID, source.ProviderID, base.Tracks[0].ID)
				if tc.mutation == "alias_delete" {
					exec(insertAlias, aliasArgs...)
					// The alias is required to prove both the live edge and the saved pin.
					if err := NewSetupManagerRepository(db).SetMetadataEdition(ctx, local, position, oldRelease); err != nil {
						t.Fatal(err)
					}
				}
			}
			exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,generation,fetch_order,observed_at) VALUES (?,?,'release',?,'replacement_pending',?,1,1,now()-interval '1 hour')`, source.ID, source.ConfigurationIdentity, oldKey, targetKey)
			input := musicBrainzMerge{Source: source, Kind: "release", OldMBID: oldKey, TargetMBID: targetKey, IssueFetchOrder: 1}
			if err := db.NewRaw(`SELECT e.content_revision,c.accepted_generation,c.accepted_payload_sha256 FROM provider_source_entity e JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id WHERE e.provider_source_id=? AND e.entity_kind='release' AND e.provider_key=? AND c.cache_key=?`, source.ID, targetKey, "release-lookup:"+targetKey).Scan(ctx, &input.TargetContentRevision, &input.TargetAcceptedGeneration, &input.TargetPayloadSHA256); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO release_medium(release_id,medium) VALUES (?,0) ON CONFLICT DO NOTHING`, other)
			testpostgres.SeedCatalogRevisions(t, db)
			inserted := false
			conflict, err := repo.acceptMusicBrainzMerge(ctx, input, func(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
				reason, err := moveMusicBrainzReleaseBinding(ctx, tx, merge)
				if err != nil {
					return reason, err
				}
				if tc.mutation == "alias_insert" {
					if reason != "release_positions_unverified" {
						t.Errorf("proof without alias: conflict=%q, want release_positions_unverified", reason)
						return reason, nil
					}
				} else {
					if reason != "" {
						return reason, nil
					}
					var movedRelease, movedTrack uuid.UUID
					if err := tx.NewRaw(`SELECT r.provider_release_id,t.provider_track_id FROM provider_local_release r JOIN provider_local_track t ON t.provider_id=r.provider_id WHERE r.provider_id=? AND r.local_release_id=? AND t.local_track_id=?`, source.ProviderID, local, track).Scan(ctx, &movedRelease, &movedTrack); err != nil {
						return "", err
					}
					if movedRelease != base.Releases[0].ID || movedTrack != base.Tracks[0].ID {
						t.Errorf("transfer before attachment: release=%s track=%s", movedRelease, movedTrack)
						return "transfer_not_completed", nil
					}
				}
				writer, stop := context.WithTimeout(ctx, 3*time.Second)
				defer stop()
				attachment, err := db.BeginTx(writer, nil)
				if err != nil {
					return "", err
				}
				defer func() { _ = attachment.Rollback() }()
				var n int64
				graph := musicBrainzGraphCapture{providerID: source.ProviderID}
				switch tc.mutation {
				case "attachment":
					var changed []uuid.UUID
					changed, err = writeCatalogEdges(writer, attachment, releasePositionMutation, `INSERT INTO release_track(release_id,track_id,recording_id,medium,position)
						VALUES (?,?,NULL,0,0)`, other, track)
					n = int64(len(changed))
				case "retarget":
					if err := bindingidentity.ProvisionEntity(writer, attachment, "recording", source.ProviderID, unrelated); err != nil {
						return "", err
					}
					n, err = writeCatalogBinding(writer, attachment, "recording", bindingidentity.MoveProvisionedSQL("recording", "", `provider_id=? AND local_recording_id=?`), unrelated, source.ProviderID, recording)
				case "position":
					if err := insertLocalCatalogOwner(writer, attachment, "local_recording", newRecording, `INSERT INTO local_recording(id,title) VALUES (?,'new recording')`, newRecording); err != nil {
						return "", err
					}
					var changed []uuid.UUID
					changed, err = writeCatalogEdges(writer, attachment, releasePositionMutation, `INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position)
						VALUES (?,?,?,?,0,1)`, newPosition, local, newTrack, newRecording)
					n = int64(len(changed))
				case "alias_delete", "alias_insert":
					if err := graph.observe(writer, attachment, "recording", recordingAliasKey, targetRecordingKey); err != nil {
						return "", err
					}
					var result sql.Result
					if tc.mutation == "alias_delete" {
						result, err = attachment.ExecContext(writer, testpostgres.DeleteAliasSQL(`provider_id=? AND entity_kind='recording' AND old_mbid=?`), source.ProviderID, recordingAliasKey)
					} else {
						result, err = attachment.ExecContext(writer, insertAlias, aliasArgs...)
					}
					if err == nil {
						n, err = result.RowsAffected()
					}
				}
				if err != nil {
					return "", err
				}
				if n != 1 {
					return "mutation_row_count", fmt.Errorf("changed %d rows", n)
				}
				if err := graph.advance(writer, attachment); err != nil {
					return "", err
				}
				inserted = true
				if tc.commit {
					err = attachment.Commit()
				}
				return reason, err
			})
			if !inserted {
				t.Fatalf("%s writer did not finish before merge (possible lock): conflict=%q err=%v", tc.mutation, conflict, err)
			}
			if tc.mutation == "alias_delete" {
				wantRelease, wantTrack := base.Releases[0].ID, base.Tracks[0].ID
				if tc.commit {
					wantRelease, wantTrack = oldRelease, oldTrack
				}
				got, readErr := readMetadataEdition(ctx, db, local, position)
				if readErr != nil || !got.Pinned || got.ScopePositionID != position ||
					got.ProviderReleaseID != wantRelease || got.ProviderTrackID != wantTrack {
					t.Fatalf("merge pin after concurrent alias deletion: %+v, %v", got, readErr)
				}
			}
			if !tc.commit {
				if err != nil || conflict != "" {
					t.Fatalf("rolled-back %s: conflict=%q err=%v", tc.mutation, conflict, err)
				}
				var movedRelease, movedTrack, recordingBinding uuid.UUID
				var alias, issue, attachment, request, positionExists bool
				err := db.NewRaw(`SELECT r.provider_release_id,t.provider_track_id,
					EXISTS(SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='release' AND old_mbid=?),
					EXISTS(SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='release' AND mbid=?),
					EXISTS(SELECT 1 FROM release_track WHERE release_id=? AND track_id=?),
					EXISTS(SELECT 1 FROM publication_reconciliation_request WHERE position_id=? AND requested_generation>0),
					(SELECT provider_recording_id FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?),
					EXISTS(SELECT 1 FROM release_track WHERE id=?)
					FROM provider_local_release r JOIN provider_local_track t ON t.provider_id=r.provider_id
					WHERE r.provider_id=? AND r.local_release_id=? AND t.local_track_id=?`,
					source.ProviderID, oldKey, source.ID, oldKey, other, track, position, source.ProviderID, recording, newPosition, source.ProviderID, local, track).
					Scan(ctx, &movedRelease, &movedTrack, &alias, &issue, &attachment, &request, &recordingBinding, &positionExists)
				if err != nil || movedRelease != base.Releases[0].ID || movedTrack != base.Tracks[0].ID || !alias || issue || attachment || !request || recordingBinding != base.Recordings[0].ID || positionExists {
					t.Fatalf("successful merge: release=%s track=%s alias=%v issue=%v attachment=%v request=%v recording=%s position=%v err=%v", movedRelease, movedTrack, alias, issue, attachment, request, recordingBinding, positionExists, err)
				}
				return
			}
			if !errors.Is(err, errMusicBrainzMergeStale) {
				t.Fatalf("committed %s: conflict=%q err=%v, want stale", tc.mutation, conflict, err)
			}
			var boundRelease, boundTrack uuid.UUID
			if err := db.NewRaw(`SELECT r.provider_release_id,t.provider_track_id FROM provider_local_release r JOIN provider_local_track t ON t.provider_id=r.provider_id WHERE r.provider_id=? AND r.local_release_id=? AND t.local_track_id=?`, source.ProviderID, local, track).Scan(ctx, &boundRelease, &boundTrack); err != nil || boundRelease != oldRelease || boundTrack != oldTrack {
				t.Fatalf("bindings not rolled back: release=%s track=%s err=%v", boundRelease, boundTrack, err)
			}
			var issue, alias, attachment, request bool
			if err := db.NewRaw(`SELECT
				EXISTS(SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='release'
					AND mbid=? AND status='replacement_pending' AND merge_conflict_reason IS NULL),
				EXISTS(SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='release' AND old_mbid=?),
				EXISTS(SELECT 1 FROM release_track WHERE release_id=? AND track_id=?),
				EXISTS(SELECT 1 FROM publication_reconciliation_request WHERE position_id=? AND requested_generation>0)`,
				source.ID, oldKey, source.ProviderID, oldKey, other, track, position).
				Scan(ctx, &issue, &alias, &attachment, &request); err != nil || !issue || alias || attachment != (tc.mutation == "attachment") || request {
				t.Fatalf("rollback state: issue=%v alias=%v attachment=%v request=%v err=%v", issue, alias, attachment, request, err)
			}
			var recordingBinding uuid.UUID
			var positionExists bool
			if err := db.NewRaw(`SELECT provider_recording_id, EXISTS(SELECT 1 FROM release_track WHERE id=? AND release_id=? AND track_id=? AND recording_id=?)
				FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?`, newPosition, local, newTrack, newRecording, source.ProviderID, recording).
				Scan(ctx, &recordingBinding, &positionExists); err != nil {
				t.Fatal(err)
			}
			wantRecording := base.Recordings[0].ID
			if tc.mutation == "retarget" {
				wantRecording = unrelated
			}
			if recordingBinding != wantRecording || positionExists != (tc.mutation == "position") {
				t.Fatalf("competing mutation lost: recording=%s want=%s position=%v", recordingBinding, wantRecording, positionExists)
			}
			conflict, err = repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzReleaseBinding)
			if err != nil || conflict != tc.conflict {
				t.Fatalf("fresh merge: conflict=%q err=%v", conflict, err)
			}
			if tc.mutation == "alias_delete" {
				got, err := readMetadataEdition(ctx, db, local, position)
				if err != nil || !got.Pinned || got.ProviderReleaseID != oldRelease || got.ProviderTrackID != oldTrack {
					t.Fatalf("unproven merge changed accepted pair: %+v, %v", got, err)
				}
			}
		})
	}
}
