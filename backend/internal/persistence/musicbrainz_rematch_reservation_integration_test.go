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
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "entity-candidate", Endpoint: "https://example.invalid", ConfigurationIdentity: "entity-candidate-config"}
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
	for _, tc := range []struct {
		kind, field, extra, insert string
	}{
		{"artist", "name", `,"sort-name":"Title"`, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Title')`},
		{"recording", "title", `,"releases":[]`, `INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Title')`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			id := uuid.NewString()
			payload := `{"id":"` + id + `","` + tc.field + `":"Title"` + tc.extra + `}`
			check := func(want bool) {
				t.Helper()
				_, fresh, err := cache.ReserveMusicBrainzCardIfNeeded(ctx, source.ID, source.ConfigurationIdentity, tc.kind, id, persistence.MusicBrainzReserveRematchCandidate)
				if err != nil || fresh != want {
					t.Fatalf("fresh = %v, want %v; error: %v", fresh, want, err)
				}
			}
			check(false)
			exec(tc.insert, uuid.New(), provider.ID, id)
			marker := ""
			if tc.kind == "recording" {
				marker = `,"__direct_recording_lookup":{"authority":3,"fetch_order":1}`
			}
			exec(`INSERT INTO provider_source_entity
				(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at,raw_source)
				VALUES (?,?,?,?,'Title',?::jsonb,?::jsonb,3,1,true,1,now(),?::jsonb)`,
				source.ID, provider.ID, tc.kind, id, `{"`+tc.field+`":"Title"}`,
				`{"name":{"authority":3,"fetch_order":1},"`+tc.field+`":{"authority":3,"fetch_order":1}`+marker+`}`, payload)
			exec(`UPDATE provider_response_cache SET payload=?::jsonb,fetched_at=now(),accepted_generation=1,accepted_payload_sha256=decode(repeat('00',32),'hex'),accepted_configuration_identity=? WHERE provider_source_id=? AND cache_key=?`,
				payload, source.ConfigurationIdentity, source.ID, tc.kind+"-lookup:"+id)
			check(true)
			exec(`UPDATE provider_source_entity SET last_successful_check_at=now()-interval '100 years' WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, source.ID, tc.kind, id)
			check(false)
			exec(`UPDATE provider_source_entity SET last_successful_check_at=now() WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, source.ID, tc.kind, id)
			exec(`UPDATE provider_response_cache SET accepted_configuration_identity='old-config' WHERE provider_source_id=? AND cache_key=?`, source.ID, tc.kind+"-lookup:"+id)
			check(false)
			exec(`UPDATE provider_response_cache SET accepted_configuration_identity=? WHERE provider_source_id=? AND cache_key=?`, source.ConfigurationIdentity, source.ID, tc.kind+"-lookup:"+id)
			check(true)
			exec(`INSERT INTO musicbrainz_lookup_issue
				(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
				VALUES (?,?,?,?,'not_found',now(),1,1)`, source.ID, source.ConfigurationIdentity, tc.kind, id)
			check(false)
		})
	}
}
