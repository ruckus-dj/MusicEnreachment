//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzReleaseMergeConcurrentEditionAttachmentPostgreSQL(t *testing.T) {
	for _, commitAttachment := range []bool{false, true} {
		name := "rolled_back_attachment"
		if commitAttachment {
			name = "committed_attachment"
		}
		t.Run(name, func(t *testing.T) {
			db := testpostgres.OpenMigrated(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			repo, source := seedMusicBrainzMergeSource(t, ctx, db)
			exec := musicBrainzMergeTestExec(t, ctx, db)
			base := publicationProviderTagAuthorityGraph()
			targetKey := base.Releases[0].ProviderKey
			oldKey := uuid.NewString()
			oldRelease := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+oldKey))
			oldTrack := musicbrainz.ReleaseTrackID(oldKey, "dddddddd-dddd-4ddd-8ddd-dddddddddddd")
			data, err := json.Marshal(base)
			if err != nil {
				t.Fatal(err)
			}
			oldData := strings.NewReplacer(targetKey, oldKey, base.Releases[0].ID.String(), oldRelease.String(),
				base.Tracks[0].ID.String(), oldTrack.String()).Replace(string(data))
			var oldGraph ProviderGraph
			if err := json.Unmarshal([]byte(oldData), &oldGraph); err != nil {
				t.Fatal(err)
			}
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
				graph.Entities[0].Fields, err = json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				graph.Entities[0].FieldEvidence["media"] = ProviderFieldEvidence{Authority: 3}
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
				_, err := tx.ExecContext(ctx, `INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,0)`, position, local, track, recording)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method) VALUES (?,?,?,'manual')`, source.ProviderID, oldRelease, local)
			exec(`INSERT INTO provider_local_track(provider_id,provider_track_id,local_track_id,method) VALUES (?,?,?,'manual')`, source.ProviderID, oldTrack, track)
			exec(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method) VALUES (?,?,?,'manual')`, source.ProviderID, base.Recordings[0].ID, recording)
			exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,generation,fetch_order,observed_at) VALUES (?,?,'release',?,'replacement_pending',?,1,1,now()-interval '1 hour')`, source.ID, source.ConfigurationIdentity, oldKey, targetKey)
			input := musicBrainzMerge{Source: source, Kind: "release", OldMBID: oldKey, TargetMBID: targetKey, IssueFetchOrder: 1}
			if err := db.NewRaw(`SELECT e.content_revision,c.accepted_generation,c.accepted_payload_sha256 FROM provider_source_entity e JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id WHERE e.provider_source_id=? AND e.entity_kind='release' AND e.provider_key=? AND c.cache_key=?`, source.ID, targetKey, "release-lookup:"+targetKey).Scan(ctx, &input.TargetContentRevision, &input.TargetAcceptedGeneration, &input.TargetPayloadSHA256); err != nil {
				t.Fatal(err)
			}
			inserted := false
			conflict, err := repo.acceptMusicBrainzMerge(ctx, input, func(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
				reason, err := moveMusicBrainzReleaseBinding(ctx, tx, merge)
				if reason != "" || err != nil {
					return reason, err
				}
				var movedRelease, movedTrack uuid.UUID
				if err := tx.NewRaw(`SELECT r.provider_release_id,t.provider_track_id FROM provider_local_release r JOIN provider_local_track t ON t.provider_id=r.provider_id WHERE r.provider_id=? AND r.local_release_id=? AND t.local_track_id=?`, source.ProviderID, local, track).Scan(ctx, &movedRelease, &movedTrack); err != nil {
					return "", err
				}
				if movedRelease != base.Releases[0].ID || movedTrack != base.Tracks[0].ID {
					t.Errorf("transfer before attachment: release=%s track=%s", movedRelease, movedTrack)
					return "transfer_not_completed", nil
				}
				writer, stop := context.WithTimeout(ctx, 3*time.Second)
				defer stop()
				attachment, err := db.BeginTx(writer, nil)
				if err != nil {
					return "", err
				}
				defer func() { _ = attachment.Rollback() }()
				if _, err := attachment.ExecContext(writer, `INSERT INTO release_track(release_id,track_id,recording_id,medium,position)
					VALUES (?,?,NULL,0,0)`, other, track); err != nil {
					return "", err
				}
				inserted = true
				if commitAttachment {
					err = attachment.Commit()
				}
				return "", err
			})
			if !inserted {
				t.Fatalf("attachment not reached: conflict=%q err=%v", conflict, err)
			}
			if !commitAttachment {
				if err != nil || conflict != "" {
					t.Fatalf("rolled-back attachment: conflict=%q err=%v", conflict, err)
				}
				var movedRelease, movedTrack uuid.UUID
				var alias, issue, attachment, request bool
				err := db.NewRaw(`SELECT r.provider_release_id,t.provider_track_id,
					EXISTS(SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='release' AND old_mbid=?),
					EXISTS(SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='release' AND mbid=?),
					EXISTS(SELECT 1 FROM release_track WHERE release_id=? AND track_id=?),
					EXISTS(SELECT 1 FROM publication_reconciliation_request WHERE position_id=? AND requested_generation>0)
					FROM provider_local_release r JOIN provider_local_track t ON t.provider_id=r.provider_id
					WHERE r.provider_id=? AND r.local_release_id=? AND t.local_track_id=?`,
					source.ProviderID, oldKey, source.ID, oldKey, other, track, position, source.ProviderID, local, track).
					Scan(ctx, &movedRelease, &movedTrack, &alias, &issue, &attachment, &request)
				if err != nil || movedRelease != base.Releases[0].ID || movedTrack != base.Tracks[0].ID || !alias || issue || attachment || !request {
					t.Fatalf("successful merge: release=%s track=%s alias=%v issue=%v attachment=%v request=%v err=%v", movedRelease, movedTrack, alias, issue, attachment, request, err)
				}
				return
			}
			if !errors.Is(err, errMusicBrainzMergeStale) {
				t.Fatalf("committed attachment: conflict=%q err=%v, want stale", conflict, err)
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
				Scan(ctx, &issue, &alias, &attachment, &request); err != nil || !issue || alias || !attachment || request {
				t.Fatalf("rollback state: issue=%v alias=%v attachment=%v request=%v err=%v", issue, alias, attachment, request, err)
			}
			conflict, err = repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzReleaseBinding)
			if err != nil || conflict != "shared_local_track" {
				t.Fatalf("fresh merge: conflict=%q err=%v", conflict, err)
			}
		})
	}
}
