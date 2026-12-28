//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzRematchCandidateReservationPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "candidate", Endpoint: "https://example.invalid", ConfigurationIdentity: "candidate-config"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity)
	id := uuid.NewString()
	payload, err := json.Marshal(map[string]any{"id": strings.ToUpper(id), "title": "Title", "media": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		_, fresh, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "release", id, persistence.MusicBrainzReserveRematchCandidate)
		if err != nil || fresh != want {
			t.Fatalf("fresh = %v, want %v; error: %v", fresh, want, err)
		}
	}
	check(false)
	exec(`INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,'Title','{"title":"Title","media":[],"normalized_tracks":[]}',
		'{"name":{"authority":3,"fetch_order":1},"title":{"authority":3,"fetch_order":1},"__tracks":{"authority":3,"fetch_order":1},"media":{"authority":3,"fetch_order":1},"normalized_tracks":{"authority":3,"fetch_order":1}}',3,1,true,1,now())`, source.ID, provider.ID, id)
	check(false) // A canonical projection alone is not current-config proof.
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Title')`, uuid.New(), provider.ID, id)
	exec(`UPDATE provider_source_entity SET raw_source=?::jsonb WHERE provider_source_id=? AND provider_key=?`, string(payload), source.ID, id)
	exec(`UPDATE provider_response_cache SET payload=?::jsonb,fetched_at=now(),accepted_generation=1,accepted_payload_sha256=decode(repeat('00',32),'hex'),accepted_configuration_identity='old-config' WHERE provider_source_id=? AND cache_key=?`, string(payload), source.ID, "release-lookup:"+id)
	check(false)
	exec(`UPDATE provider_response_cache SET accepted_configuration_identity=? WHERE provider_source_id=? AND cache_key=?`, source.ConfigurationIdentity, source.ID, "release-lookup:"+id)
	data, err := cache.ReadCanonicalMatchingData(ctx, persistence.MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}, []persistence.MatchingCanonicalKey{{Kind: "release", MBID: id}}, nil)
	if err != nil || len(data.Missing) != 0 {
		t.Fatalf("canonical candidate: %+v, %v", data, err)
	}
	check(true)
	exec(`UPDATE provider_source_entity SET raw_source='{}' WHERE provider_source_id=? AND provider_key=?`, source.ID, id)
	check(false)
	exec(`UPDATE provider_source_entity SET raw_source=?::jsonb WHERE provider_source_id=? AND provider_key=?`, string(payload), source.ID, id)
	exec(`UPDATE provider_response_cache SET payload='{}' WHERE provider_source_id=? AND cache_key=?`, source.ID, "release-lookup:"+id)
	check(false)
	exec(`UPDATE provider_source_entity SET raw_source='{}' WHERE provider_source_id=? AND provider_key=?`, source.ID, id)
	check(false) // Matching raw values are not proof of a valid exact lookup.
	exec(`UPDATE provider_source_entity SET raw_source=?::jsonb WHERE provider_source_id=? AND provider_key=?`, string(payload), source.ID, id)
	exec(`UPDATE provider_response_cache SET payload=?::jsonb WHERE provider_source_id=? AND cache_key=?`, string(payload), source.ID, "release-lookup:"+id)
	exec(`UPDATE provider_source_entity SET last_successful_check_at=now()-interval '100 years' WHERE provider_source_id=? AND provider_key=?`, source.ID, id)
	check(false)
	exec(`UPDATE provider_source_entity SET last_successful_check_at=now() WHERE provider_source_id=? AND provider_key=?`, source.ID, id)
	exec(`INSERT INTO musicbrainz_lookup_issue
		(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
		VALUES (?,?,'release',?,'not_found',now(),1,1)`, source.ID, source.ConfigurationIdentity, id)
	check(false)
}

func TestMusicBrainzEntityRematchCandidateReservationPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	cache := persistence.NewProviderCacheRepository(db)
	provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "entity-candidate", Endpoint: "https://example.invalid/ws/2", ConfigurationIdentity: "entity-candidate-config"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity)
	t.Run("artist", func(t *testing.T) {
		id := uuid.NewString()
		payload := `{"id":"` + id + `","name":"Title","sort-name":"Title"}`
		check := func(want bool) {
			t.Helper()
			_, fresh, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "artist", id, persistence.MusicBrainzReserveRematchCandidate)
			if err != nil || fresh != want {
				t.Fatalf("fresh = %v, want %v; error: %v", fresh, want, err)
			}
		}
		check(false)
		exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Title')`, uuid.New(), provider.ID, id)
		exec(`INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at,raw_source)
			VALUES (?,?,?,?,'Title',?::jsonb,?::jsonb,3,1,true,1,now(),?::jsonb)`,
			source.ID, provider.ID, "artist", id, `{"name":"Title"}`,
			`{"name":{"authority":3,"fetch_order":1}}`, payload)
		exec(`UPDATE provider_response_cache SET payload=?::jsonb,fetched_at=now(),accepted_generation=1,accepted_payload_sha256=decode(repeat('00',32),'hex'),accepted_configuration_identity=? WHERE provider_source_id=? AND cache_key=?`,
			payload, source.ConfigurationIdentity, source.ID, "artist-lookup:"+id)
		check(true)
		exec(`UPDATE provider_source_entity SET last_successful_check_at=now()-interval '100 years' WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, source.ID, "artist", id)
		check(false)
		exec(`UPDATE provider_source_entity SET last_successful_check_at=now() WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, source.ID, "artist", id)
		exec(`UPDATE provider_response_cache SET accepted_configuration_identity='old-config' WHERE provider_source_id=? AND cache_key=?`, source.ID, "artist-lookup:"+id)
		check(false)
		exec(`UPDATE provider_response_cache SET accepted_configuration_identity=? WHERE provider_source_id=? AND cache_key=?`, source.ConfigurationIdentity, source.ID, "artist-lookup:"+id)
		check(true)
		exec(`INSERT INTO musicbrainz_lookup_issue
			(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
			VALUES (?,?,?,?,'not_found',now(),1,1)`, source.ID, source.ConfigurationIdentity, "artist", id)
		check(false)
	})

	// The reservation reads the running delivery and its published owner in
	// the same transaction that allocates the lookup cache generation.
	intent := persistence.RecordingIdentityIntent{
		ReleaseID: uuid.New(), RecordingID: uuid.New(), Provider: "musicbrainz", CurrentID: uuid.New(), TargetID: uuid.New(),
	}
	id := intent.TargetID.String()
	key := "recording-lookup:" + id
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://example.invalid')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	artist, track, position, old := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`WITH artist AS (INSERT INTO local_artist(id,name) VALUES (?,'Artist')),
		album AS (INSERT INTO local_release(id,title) VALUES (?,'Album')),
		credit AS (INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Artist','')),
		recording AS (INSERT INTO local_recording(id,title) VALUES (?,'Local')),
		track AS (INSERT INTO local_track(id,title) VALUES (?,'Track')),
		medium AS (INSERT INTO release_medium(release_id,medium) VALUES (?,0))
		INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,0)`,
		artist, intent.ReleaseID, intent.ReleaseID, artist, intent.RecordingID, track, intent.ReleaseID,
		position, intent.ReleaseID, track, intent.RecordingID)
	exec(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,
		epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
		SELECT source_sha256,id,?,(SELECT output_epoch FROM publication_namespace_state WHERE singleton),?,
			'track.flac','{}','{}','{}','{}',1,now() FROM fixture_probe`, position, uuid.New())
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Old')`, old, provider.ID, intent.CurrentID.String())
	exec(testpostgres.ManualBindingSQL("recording", 1), provider.ID, old, intent.RecordingID)
	fence := persistence.ProviderDeliveryFence{OperationID: uuid.New(), Attempt: 1, RiverJobID: 17, ExecutionEpoch: 1}
	input, err := json.Marshal(map[string]any{"schema_version": 1, "mbid": id, "recording_identity": intent})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,provider_execution_epoch,
		provider_source_id,provider_configuration_identity,provider_cache_key)
		VALUES (?,'provider_recording_lookup','running','running',?::jsonb,?,?,?,?,?,?)`,
		fence.OperationID, string(input), fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, source.ID, source.ConfigurationIdentity, key)
	if _, _, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, "recording", id, persistence.MusicBrainzReserveRematchCandidate); err == nil {
		t.Fatal("legacy rematch reserved a recording")
	}
	other := intent
	other.ReleaseID = uuid.New()
	if _, _, err := cache.ReserveRecordingIdentityLookup(ctx, source.ID, source.ConfigurationIdentity, other, fence); err == nil {
		t.Fatal("reused delivery for another release")
	}
	check := func(wantFresh bool, generation int64) {
		t.Helper()
		ticket, fresh, err := cache.ReserveRecordingIdentityLookup(ctx, source.ID, source.ConfigurationIdentity, intent, fence)
		if err != nil || fresh != wantFresh || !fresh && (ticket.Generation != generation || ticket.CacheKey != key) {
			t.Fatalf("recording reservation fresh=%v ticket=%+v err=%v", fresh, ticket, err)
		}
		var unchanged bool
		if err := db.NewRaw(`SELECT c.generation=? AND x.provider_recording_id=? AND rt.recording_id=x.local_recording_id
			AND NOT EXISTS (SELECT FROM recording_identity_receipt)
			FROM provider_response_cache c JOIN provider_local_recording x ON x.provider_id=c.provider_id
			JOIN release_track rt ON rt.id=? WHERE c.provider_source_id=? AND c.cache_key=?`,
			generation, old, position, source.ID, key).Scan(ctx, &unchanged); err != nil || !unchanged {
			t.Fatalf("unexpected generation or identity write: %v", err)
		}
	}
	check(false, 1)
	// Force the claim between the initial delivery read and the cache upsert.
	// The next fresh check also proves the losing generation rolled back.
	raceCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	holder, err := db.BeginTx(raceCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	var pid int
	if err := holder.NewRaw(`SELECT pg_backend_pid() FROM provider_response_cache
		WHERE provider_source_id=? AND cache_key=? FOR UPDATE`, source.ID, key).Scan(raceCtx, &pid); err != nil {
		t.Fatal(err)
	}
	stale := fence
	done := make(chan error, 1)
	go func() {
		_, _, err := cache.ReserveRecordingIdentityLookup(raceCtx, source.ID, source.ConfigurationIdentity, intent, stale)
		done <- err
	}()
	if err := waitForSourceRootLockWaiter(raceCtx, db, pid); err != nil {
		t.Fatal(err)
	}
	epoch, claimed, err := persistence.NewSetupManagerRepository(db).ClaimProviderOperationDelivery(raceCtx, fence.OperationID, fence.Attempt, fence.RiverJobID)
	if err != nil || !claimed || epoch <= stale.ExecutionEpoch {
		t.Fatalf("claim recording delivery: epoch=%d claimed=%t err=%v", epoch, claimed, err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, persistence.ErrRecordingIdentityStale) {
		t.Fatalf("superseded delivery during reservation: %v", err)
	}
	fence.ExecutionEpoch = epoch
	if _, _, err := cache.ReserveRecordingIdentityLookup(ctx, source.ID, source.ConfigurationIdentity, intent, stale); err == nil {
		t.Fatal("superseded delivery reserved a recording")
	}
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Title')`, uuid.New(), provider.ID, id)
	payload := `{"id":"` + id + `","title":"Title","releases":[]}`
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,
		field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at,raw_source)
		VALUES (?,?,'recording',?,'Title','{"title":"Title","releases":[]}',
		'{"name":{"authority":3,"fetch_order":1},"title":{"authority":3,"fetch_order":1},"releases":{"authority":3,"fetch_order":1},
		"__direct_recording_lookup":{"authority":3,"fetch_order":1}}',3,1,true,1,now(),?::jsonb)`, source.ID, provider.ID, id, payload)
	check(true, 1) // Missing lookup proof cannot bypass TTL.
	exec(`UPDATE provider_response_cache SET payload=?::jsonb,fetched_at=now(),accepted_generation=1,
		accepted_payload_sha256=decode(repeat('00',32),'hex'),accepted_configuration_identity='old-config'
		WHERE provider_source_id=? AND cache_key=?`, payload, source.ID, key)
	check(true, 1)
	exec(`UPDATE provider_response_cache SET accepted_configuration_identity=? WHERE provider_source_id=? AND cache_key=?`,
		source.ConfigurationIdentity, source.ID, key)
	check(true, 1)
	exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
		VALUES (?,?,'recording',?,'not_found',now(),1,1)`, source.ID, source.ConfigurationIdentity, id)
	check(true, 1)
	exec(`UPDATE provider_source_entity SET last_successful_check_at=now()-interval '24 hours'
		WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, source.ID, id)
	check(true, 1) // Still inside the default 14-day window.
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_metadata_ttl_hours','24')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	check(false, 2)
	exec(`UPDATE track_publication SET epoch=? WHERE position_id=?`, uuid.New(), position)
	if _, _, err := cache.ReserveRecordingIdentityLookup(ctx, source.ID, source.ConfigurationIdentity, intent, fence); !errors.Is(err, persistence.ErrRecordingIdentityStale) {
		t.Fatalf("delivery retained access after losing CURRENT: %v", err)
	}
}
