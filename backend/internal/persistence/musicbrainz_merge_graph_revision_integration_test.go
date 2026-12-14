//go:build integration

package persistence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzArtistMergeConcurrentGraphInsert(t *testing.T) {
	for _, scenario := range []string{"target_binding", "old_registry", "predecessor", "stale_refusal", "rolled_back_writer"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.OpenMigrated(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			repo, source := seedMusicBrainzMergeSource(t, ctx, db)
			exec := musicBrainzMergeTestExec(t, ctx, db)
			old, target, predecessor := uuid.NewString(), uuid.NewString(), uuid.NewString()
			oldID, targetID, owner := uuid.New(), uuid.New(), uuid.New()
			hash := bytes.Repeat([]byte{1}, 32)
			exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'target')`, targetID, source.ProviderID, target)
			if scenario != "old_registry" {
				exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'old')`, oldID, source.ProviderID, old)
			}
			exec(`INSERT INTO local_artist(id,name) VALUES (?,'owner')`, owner)
			exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,raw_source,authority,complete,fetch_order,content_revision,last_successful_check_at)
				VALUES (?,?,'artist',?,'target',jsonb_build_object('id',?::text),3,true,1,1,now())`, source.ID, source.ProviderID, target, target)
			exec(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order,accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
				VALUES (?,?,?,jsonb_build_object('id',?::text),now(),1,1,1,?,?)`, source.ID, source.ProviderID, "artist-lookup:"+target, target, hash, source.ConfigurationIdentity)
			ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+old, source.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, MusicBrainzLookupIssue{Status: MusicBrainzLookupReplacementPending, ReplacementMBID: target, ObservedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE provider_source_entity SET last_successful_check_at=clock_timestamp() WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, source.ID, target)
			input := musicBrainzMerge{Source: source, Kind: "artist", OldMBID: old, TargetMBID: target, IssueFetchOrder: ticket.FetchOrder, TargetContentRevision: 1, TargetAcceptedGeneration: 1, TargetPayloadSHA256: hash}
			inserted := false
			reason, err := repo.acceptMusicBrainzMerge(ctx, input, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
				if state.OldOwnerID != uuid.Nil || state.TargetOwnerID != uuid.Nil {
					return "", fmt.Errorf("expected absent owners: %+v", state)
				}
				if reason, err := moveMusicBrainzArtistBinding(ctx, tx, state); reason != "" || err != nil {
					return reason, err
				}
				writer, stop := context.WithTimeout(ctx, 3*time.Second)
				defer stop()
				var err error
				graph := musicBrainzGraphCapture{providerID: source.ProviderID}
				switch scenario {
				case "target_binding", "stale_refusal":
					err = db.RunInTx(writer, nil, func(ctx context.Context, tx bun.Tx) error {
						return insertMatchingBinding(ctx, tx, "artist", source.ProviderID, targetID, owner, "manual", nil)
					})
				case "rolled_back_writer":
					var competing bun.Tx
					competing, err = db.BeginTx(writer, nil)
					if err == nil {
						defer func() { _ = competing.Rollback() }()
						err = insertMatchingBinding(writer, competing, "artist", source.ProviderID, targetID, owner, "manual", nil)
						if err == nil {
							err = competing.Rollback()
						}
					}
				case "old_registry":
					err = db.RunInTx(writer, nil, func(ctx context.Context, tx bun.Tx) error {
						return writeMusicBrainzTestChange(ctx, tx, graph, "artist", []string{old}, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'old')`, oldID, source.ProviderID, old)
					})
				case "predecessor":
					err = db.RunInTx(writer, nil, func(ctx context.Context, tx bun.Tx) error {
						return writeMusicBrainzTestChange(ctx, tx, graph, "artist", []string{predecessor, old}, testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
							VALUES (?,'artist',?::uuid,?::uuid,?::uuid,?,?,?)`), source.ProviderID, predecessor, old, old, source.ID, source.ConfigurationIdentity, ticket.FetchOrder)
					})
				}
				inserted = err == nil
				if err == nil && scenario == "stale_refusal" {
					return "distinct_local_artist_owners", nil
				}
				return "", err
			})
			if scenario == "rolled_back_writer" {
				if !inserted || reason != "" || err != nil {
					t.Fatalf("rolled-back competing writer: inserted=%v reason=%q err=%v", inserted, reason, err)
				}
				var bindings, aliases, issues int
				err := db.NewRaw(`SELECT
					(SELECT count(*) FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?),
					(SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='artist' AND old_mbid=?::uuid AND target_mbid=?::uuid),
					(SELECT count(*) FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='artist' AND mbid=?)`,
					source.ProviderID, targetID, source.ProviderID, old, target, source.ID, old).Scan(ctx, &bindings, &aliases, &issues)
				if err != nil || bindings != 0 || aliases != 1 || issues != 0 {
					t.Fatalf("rolled-back writer outcome: bindings=%d aliases=%d issues=%d err=%v", bindings, aliases, issues, err)
				}
				return
			}
			if !inserted || reason != "" || !errors.Is(err, errMusicBrainzMergeStale) {
				t.Fatalf("concurrent %s: inserted=%v reason=%q err=%v; want stale rollback", scenario, inserted, reason, err)
			}
			var aliases, issues int
			if err := db.NewRaw(`SELECT (SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='artist' AND old_mbid=?::uuid),
				(SELECT count(*) FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='artist' AND mbid=? AND status='replacement_pending' AND merge_conflict_reason IS NULL AND merge_conflict_fetch_order IS NULL)`,
				source.ProviderID, old, source.ID, old).Scan(ctx, &aliases, &issues); err != nil || aliases != 0 || issues != 1 {
				t.Fatalf("rollback: aliases=%d issues=%d err=%v", aliases, issues, err)
			}
			if scenario == "predecessor" {
				var count int
				if err := db.NewRaw(`SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='artist' AND old_mbid=?::uuid AND target_mbid=?::uuid`,
					source.ProviderID, predecessor, old).Scan(ctx, &count); err != nil || count != 1 {
					t.Fatalf("competing predecessor: count=%d err=%v", count, err)
				}
			}
			if scenario == "stale_refusal" {
				var bindings int
				if err := db.NewRaw(`SELECT count(*) FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=? AND local_artist_id=?`,
					source.ProviderID, targetID, owner).Scan(ctx, &bindings); err != nil || bindings != 1 {
					t.Fatalf("committed competing binding: count=%d err=%v", bindings, err)
				}
			}
			if reason, err := repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzArtistBinding); reason != "" || err != nil {
				t.Fatalf("fresh retry: reason=%q err=%v", reason, err)
			}
			if err := db.NewRaw(`SELECT (SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='artist' AND old_mbid=?::uuid AND target_mbid=?::uuid),
				(SELECT count(*) FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='artist' AND mbid=?)`,
				source.ProviderID, old, target, source.ID, old).Scan(ctx, &aliases, &issues); err != nil || aliases != 1 || issues != 0 {
				t.Fatalf("retry: aliases=%d issues=%d err=%v", aliases, issues, err)
			}
			if scenario == "stale_refusal" {
				var bindings int
				if err := db.NewRaw(`SELECT count(*) FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=? AND local_artist_id=?`,
					source.ProviderID, targetID, owner).Scan(ctx, &bindings); err != nil || bindings != 1 {
					t.Fatalf("fresh retry target binding: count=%d err=%v", bindings, err)
				}
			}
			if scenario == "predecessor" {
				var count int
				if err := db.NewRaw(`SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='artist' AND old_mbid=?::uuid AND target_mbid=?::uuid`,
					source.ProviderID, predecessor, target).Scan(ctx, &count); err != nil || count != 1 {
					t.Fatalf("flattened predecessor: count=%d err=%v", count, err)
				}
			}
		})
	}
}
