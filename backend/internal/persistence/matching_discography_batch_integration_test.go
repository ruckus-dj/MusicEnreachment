//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingDiscographyBatchReceiptPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	cache := NewProviderCacheRepository(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	source, provider, op := uuid.New(), uuid.New(), uuid.New()
	key := ArtistDiscographyKey{ProviderSourceID: source, ConfigurationIdentity: "current", ArtistMBID: uuid.NewString()}
	cacheKey := "artist-discography:" + key.ArtistMBID
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','current')`)
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'musicbrainz','https://musicbrainz.test','current')`, source, provider)
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,
		provider_source_id,provider_configuration_identity,provider_cache_key)
		VALUES (?,'provider_artist_release_browse','running','fetching','{"discography":true}',1,81,3,?,'current',?)`, op, source, cacheKey)
	releaseID := uuid.NewString()
	exec(`INSERT INTO provider_artist_discography(provider_source_id,provider_id,configuration_identity,artist_mbid,
		release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,'current',?,1,now(),jsonb_build_array(?::text),
			jsonb_build_array(jsonb_build_object('release_id',?::text,'title','original')),1,now())`,
		source, provider, key.ArtistMBID, releaseID, releaseID)
	register := func() uuid.UUID {
		t.Helper()
		parent := uuid.New()
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,'matching_evaluation_v1','running','waiting_provider','{}')`, parent)
		exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
			grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state)
			VALUES (?,?,?,?,'{"intent":"automatic_artist_acquisition","mode":"automatic"}',1,1,?,'current','test','waiting_provider')`,
			parent, parent, parent.String(), make([]byte, 32), source)
		exec(`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase)
			VALUES (?,2,'{"layout_target":{}}',?,'admitted')`, parent, make([]byte, 32))
		exec(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
			VALUES (?,0,'admitted','{}','{"canonical_mode":"canonical_artist_v1"}','[]')`, parent)
		exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, parent, op, cacheKey)
		return parent
	}
	parent := register()
	register()
	fence := ProviderDeliveryFence{OperationID: op, Attempt: 1, RiverJobID: 81, ExecutionEpoch: 3}
	snapshot, err := cache.ReadArtistDiscography(ctx, key)
	if err != nil || snapshot == nil {
		t.Fatalf("snapshot: %+v %v", snapshot, err)
	}
	for _, race := range []struct{ target, change string }{
		{"UPDATE OPERATION SET UPDATED_AT", `UPDATE operation SET provider_execution_epoch=4 WHERE id=?`},
		{"UPDATE PROVIDER_ARTIST_DISCOGRAPHY SET RECEIPT_CAPTURE_COUNT", `UPDATE provider_artist_discography
			SET release_hints=jsonb_set(release_hints,'{0,title}','"replacement"') WHERE provider_source_id=?`},
	} {
		hook := &discographyCASRaceHook{target: race.target}
		hook.change = func(ctx context.Context) error {
			id := source
			if race.target == "UPDATE OPERATION SET UPDATED_AT" {
				id = op
			}
			_, err := db.ExecContext(ctx, race.change, id)
			return err
		}
		racing := NewProviderCacheRepository(db.WithQueryHook(hook))
		err := racing.CaptureMatchingArtistDiscography(ctx, fence, *snapshot)
		if !hook.fired || hook.err != nil || hook.lockingRead != "" || err == nil {
			t.Fatalf("race %s fired=%t writer=%v locking read=%s capture=%v", race.target, hook.fired, hook.err, hook.lockingRead, err)
		}
		var clean bool
		if err := db.NewRaw(`SELECT receipt_capture_count=0 AND NOT EXISTS (
			SELECT 1 FROM matching_provider_dependency WHERE request_id=? AND accepted_artist_response IS NOT NULL)
			FROM provider_artist_discography WHERE provider_source_id=?`, op, source).Scan(ctx, &clean); err != nil || !clean {
			t.Fatalf("lost authority left provisional receipts: clean=%t err=%v", clean, err)
		}
		fence.ExecutionEpoch = 4
	}
	snapshot, err = cache.ReadArtistDiscography(ctx, key)
	if err != nil || snapshot == nil || snapshot.ReleaseHints[0].Title != "replacement" {
		t.Fatalf("new hints: %+v %v", snapshot, err)
	}
	// Sequence values survive rollback. Reject the second write regardless
	// of which parent happens to be first in the batch.
	exec(`CREATE SEQUENCE receipt_writes`)
	exec(`CREATE FUNCTION count_receipt_writes() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('receipt_writes')=2 THEN RETURN NULL; END IF;
			RETURN NEW;
		END $$`)
	exec(`CREATE TRIGGER count_receipt_writes BEFORE UPDATE OF accepted_artist_response
		ON matching_provider_dependency FOR EACH ROW EXECUTE FUNCTION count_receipt_writes()`)
	check := func(wantCount, wantWrites int) {
		t.Helper()
		var count, writes, distinct int
		err := db.NewRaw(`SELECT count(accepted_artist_response),count(DISTINCT accepted_artist_response),
			(SELECT last_value FROM receipt_writes) FROM matching_provider_dependency WHERE request_id=?`, op).
			Scan(ctx, &count, &distinct, &writes)
		if err != nil || count != wantCount || writes != wantWrites || distinct > 1 {
			t.Fatalf("receipts=%d distinct=%d writes=%d err=%v, want %d receipts and %d writes", count, distinct, writes, err, wantCount, wantWrites)
		}
	}
	if err := cache.CaptureMatchingArtistDiscography(ctx, fence, *snapshot); err == nil {
		t.Fatal("second rejected receipt did not abort the batch")
	}
	check(0, 2)
	if err := cache.CaptureMatchingArtistDiscography(ctx, fence, *snapshot); err != nil {
		t.Fatal(err)
	}
	check(2, 4)
	readCapture := func() string {
		t.Helper()
		var state string
		if err := db.NewRaw(`SELECT jsonb_build_array(o.updated_at,d.receipt_capture_count,d.ctid)::text
			FROM provider_artist_discography d JOIN operation o ON o.provider_source_id=d.provider_source_id
			WHERE o.id=? AND d.receipt_capture_count=1`, op).Scan(ctx, &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	before := readCapture()
	if err := cache.CaptureMatchingArtistDiscography(ctx, fence, *snapshot); err != nil || readCapture() != before {
		t.Fatalf("pure replay changed operation or snapshot: %v", err)
	}
	exec(`DELETE FROM provider_artist_discography WHERE provider_source_id=?`, source)
	register()
	for range 2 {
		if err := cache.CaptureMatchingArtistDiscography(ctx, fence, ArtistDiscographySnapshot{Key: key}); err != nil {
			t.Fatal(err)
		}
		check(3, 5)
	}
	t.Run("header winner keeps its own version", func(t *testing.T) {
		request, release := uuid.New(), uuid.NewString()
		lookup := "release-lookup:" + release
		exec(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
			VALUES (?,1,'artist_release_headers','{}',jsonb_build_object('canonical_mode','canonical_artist_v1',
				'lookups',jsonb_build_array(jsonb_build_object('release_id',?::text,'request_id',?::text,'cache_key',?::text))),'[]')`,
			parent, release, request, lookup)
		winner := MatchingArtistResponse{Kind: "provider_release_lookup", CacheKey: lookup, Role: "canonical_header",
			Canonical: &MatchingCanonicalDependencies{
				SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
				Scope:         MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "current"},
				Entities:      []MatchingCanonicalEntityRef{{Kind: "release", MBID: release, ContentRevision: 7}},
			}}
		raw, err := json.Marshal(winner)
		if err != nil {
			t.Fatal(err)
		}
		revision := "new"
		delivered := MatchingArtistResponse{Kind: winner.Kind, CacheKey: lookup, Payload: json.RawMessage(`{"title":"new"}`), Revision: &revision}
		err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validateCapturedMatchingArtistResponse(ctx, tx, parent, request,
				ProviderSource{ID: source, ConfigurationIdentity: "current"}, string(raw), delivered)
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cached artist delivery replacement", func(t *testing.T) {
		request := uuid.New()
		lookup := "artist-lookup:" + key.ArtistMBID
		payload := json.RawMessage(`{"id":"` + key.ArtistMBID + `","name":"Artist","sort-name":"Artist"}`)
		card := ProviderSourceEntity{
			Kind: "artist", ProviderKey: key.ArtistMBID, Name: "Artist",
			Authority: 3, Fields: payload, RawSource: payload,
		}
		accept := func(ctx context.Context) error {
			ticket, err := cache.BeginRefresh(ctx, source, lookup, "current")
			if err != nil {
				return err
			}
			return cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{
				Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload,
				Graph: ProviderGraph{Entities: []ProviderSourceEntity{card}},
			})
		}
		if err := accept(ctx); err != nil {
			t.Fatalf("accept the initial artist card: %v", err)
		}
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,
			provider_source_id,provider_configuration_identity,provider_cache_key)
			VALUES (?,'provider_artist_lookup','running','fetching','{}',1,82,1,?,'current',?)`, request, source, lookup)
		exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, parent, request, lookup)
		cached := &ProviderCachedResponse{ProviderSourceID: source, ProviderID: provider, CacheKey: lookup, Payload: payload}
		delivery := ProviderDeliveryFence{OperationID: request, Attempt: 1, RiverJobID: 82, ExecutionEpoch: 1}
		readCard := func() (int64, string) {
			t.Helper()
			var acceptedGeneration int64
			var name string
			if err := db.NewRaw(`SELECT cache.accepted_generation,card.name
				FROM provider_response_cache cache JOIN provider_source_entity card USING(provider_source_id)
				WHERE cache.provider_source_id=? AND cache.cache_key=? AND card.entity_kind='artist' AND card.provider_key=?`,
				source, lookup, key.ArtistMBID).Scan(ctx, &acceptedGeneration, &name); err != nil {
				t.Fatal(err)
			}
			return acceptedGeneration, name
		}
		generation, _ := readCard()
		for _, change := range []string{"accepted generation", "projection", "eligibility"} {
			hook := &discographyCASRaceHook{target: "UPDATE OPERATION SET UPDATED_AT"}
			hook.change = func(ctx context.Context) error {
				if change == "projection" {
					// Exercise the source-card writer independently of cache acceptance.
					return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						ticket := ProviderRefreshTicket{ProviderSourceID: source, ProviderID: provider, CacheKey: lookup, ConfigurationIdentity: "current"}
						if err := tx.NewRaw(`SELECT nextval('provider_fetch_order_seq')`).Scan(ctx, &ticket.FetchOrder); err != nil {
							return err
						}
						replacement := card
						replacement.Name = "Projected Artist"
						graph := ProviderGraph{Entities: []ProviderSourceEntity{replacement}}
						evidence, err := observeProviderCards(ctx, tx, source, graph)
						if err != nil {
							return err
						}
						if _, err := applyProviderSourceGraph(ctx, tx, ticket, graph, &evidence); err != nil {
							return err
						}
						return evidence.advanceChanges(ctx, tx)
					})
				}
				if err := accept(ctx); err != nil {
					return err
				}
				if change == "eligibility" {
					_, err := db.ExecContext(ctx, `DELETE FROM matching_provider_dependency WHERE request_id=?`, request)
					return err
				}
				return nil
			}
			captured, err := NewProviderCacheRepository(db.WithQueryHook(hook)).CaptureMatchingArtistResponseReuse(ctx, delivery, cached)
			if !hook.fired || hook.err != nil || hook.lockingRead != "" {
				t.Fatalf("%s: fired=%t writer=%v locking read=%s captured=%t err=%v", change, hook.fired, hook.err, hook.lockingRead, captured, err)
			}
			if change == "eligibility" {
				if captured || err == nil || !strings.Contains(err.Error(), "lost eligibility") {
					t.Fatalf("eligibility changed after rollback: captured=%t err=%v; want a terminal error, not a cache miss", captured, err)
				}
				exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, parent, request, lookup)
				continue
			}
			if !captured || err != nil {
				t.Fatalf("%s: cache-only retry did not capture the receipt: captured=%t err=%v", change, captured, err)
			}
			next, name := readCard()
			if change == "accepted generation" && (next <= generation || name != "Artist") ||
				change == "projection" && (next != generation || name != "Projected Artist") {
				t.Fatalf("%s changed the wrong evidence: previous generation=%d generation=%d artist=%q", change, generation, next, name)
			}
			generation = next
			exec(`DELETE FROM matching_provider_dependency WHERE request_id=?`, request)
			exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, parent, request, lookup)
		}
		for _, commit := range []bool{true, false} {
			hook := &discographyCASRaceHook{target: "UPDATE OPERATION SET UPDATED_AT"}
			hook.change = func(ctx context.Context) error {
				if !commit {
					if _, err := cache.BeginRefresh(ctx, source, lookup, "current"); err != nil {
						return err
					}
				}
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, `UPDATE operation SET provider_execution_epoch=provider_execution_epoch+1 WHERE id=?`, request); err != nil {
					return err
				}
				if commit {
					return tx.Commit()
				}
				return tx.Rollback()
			}
			racing := NewProviderCacheRepository(db.WithQueryHook(hook))
			captured, err := racing.CaptureMatchingArtistResponseReuse(ctx, delivery, cached)
			if !hook.fired || hook.err != nil || hook.lockingRead != "" || captured == commit || (err != nil) != commit {
				t.Fatalf("commit=%t fired=%t writer=%v locking read=%s captured=%t err=%v",
					commit, hook.fired, hook.err, hook.lockingRead, captured, err)
			}
			var stored bool
			if err := db.NewRaw(`SELECT accepted_artist_response IS NOT NULL FROM matching_provider_dependency
				WHERE request_id=?`, request).Scan(ctx, &stored); err != nil || stored != captured {
				t.Fatalf("stored=%t captured=%t err=%v", stored, captured, err)
			}
			delivery.ExecutionEpoch = 2
		}
		version := func() string {
			t.Helper()
			var v string
			if err := db.NewRaw(`SELECT o.ctid::text || '/' || d.ctid::text FROM operation o
				JOIN matching_provider_dependency d ON o.id=d.request_id WHERE o.id=?`, request).Scan(ctx, &v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		before := version()
		if captured, err := cache.CaptureMatchingArtistResponseReuse(ctx, delivery, cached); !captured || err != nil || before != version() {
			t.Fatalf("cached replay changed operation or receipt: captured=%t err=%v", captured, err)
		}
		exec(`UPDATE matching_provider_dependency SET terminal_outcome='succeeded',settled_at=now() WHERE request_id=?`, request)
		if replay, err := cache.ReplayMatchingArtistResponse(ctx, delivery); err != nil || replay {
			t.Errorf("settled receipt authorized replay: replay=%t err=%v", replay, err)
		}
		if captured, err := cache.CaptureMatchingArtistResponseReuse(ctx, delivery, cached); captured || err == nil {
			t.Errorf("settled receipt authorized cache reuse: captured=%t err=%v", captured, err)
		}
	})
}
