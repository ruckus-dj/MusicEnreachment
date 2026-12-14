//go:build integration

package persistence_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzAcceptedAliasRedirectObservationPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := persistence.NewProviderCacheRepository(db)
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "alias", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "alias"}
	if err := repo.CreateProvider(ctx, &persistence.Provider{ID: source.ProviderID, Code: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	aliasSource := persistence.ProviderSource{ID: uuid.New(), ProviderID: source.ProviderID, Namespace: "other", Endpoint: "https://other.example.test/ws/2", ConfigurationIdentity: "previous"}
	if err := repo.CreateProviderSource(ctx, &aliasSource); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	old, original, terminal, different := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias
		(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
		VALUES (?,'artist',?,?,?,?,?,1)`), source.ProviderID, old, terminal, original, aliasSource.ID, aliasSource.ConfigurationIdentity)
	reserve := func() persistence.ProviderRefreshTicket {
		t.Helper()
		ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+old, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	record := func(ticket persistence.ProviderRefreshTicket, target string) error {
		return repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, persistence.MusicBrainzLookupIssue{
			Status: persistence.MusicBrainzLookupReplacementPending, ReplacementMBID: target, ObservedAt: time.Now(),
		})
	}
	check := func(ticket persistence.ProviderRefreshTicket, reason string) {
		t.Helper()
		var got string
		var classified, order int64
		if err := db.NewRaw(`SELECT COALESCE(merge_conflict_reason,''),merge_conflict_fetch_order,fetch_order
			FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND configuration_identity=? AND entity_kind='artist' AND mbid=?`,
			source.ID, source.ConfigurationIdentity, old).Scan(ctx, &got, &classified, &order); err != nil {
			t.Fatal(err)
		}
		if got != reason || classified != ticket.FetchOrder || order != ticket.FetchOrder {
			t.Fatalf("classification = %q,%d,%d, want %q,%d", got, classified, order, reason, ticket.FetchOrder)
		}
	}
	prior := reserve()
	if err := repo.RecordMusicBrainzLookupIssue(ctx, prior, nil, persistence.MusicBrainzLookupIssue{
		Status: persistence.MusicBrainzLookupNotFound, ObservedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := record(prior, original); err == nil {
		t.Fatal("redirect replaced a contradictory outcome from the same reservation")
	}
	first := reserve()
	if err := record(first, original); err != nil {
		t.Fatal(err)
	}
	check(first, "")
	if err := record(first, different); err == nil {
		t.Fatal("contradictory redirect replaced the first outcome")
	}
	body := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Artist","sort-name":"Artist"}`, old))
	if err := repo.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: first, FetchedAt: time.Now(), Payload: body,
	}); err == nil {
		t.Fatal("200 replaced the first redirect outcome")
	}
	second := reserve()
	if err := record(second, terminal); err != nil {
		t.Fatal(err)
	}
	check(second, "")
	third := reserve()
	if err := record(third, different); err != nil {
		t.Fatal(err)
	}
	check(third, "accepted_alias_disagrees")
	var ready bool
	if err := db.NewRaw(`SELECT merge_conflict_fetch_order IS DISTINCT FROM fetch_order FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND configuration_identity=? AND entity_kind='artist' AND mbid=?`,
		source.ID, source.ConfigurationIdentity, old).Scan(ctx, &ready); err != nil || ready {
		t.Fatalf("classified observation remains eligible: ready=%v err=%v", ready, err)
	}
	if err := record(third, terminal); err == nil {
		t.Fatal("agreement replaced a contradictory outcome from the same reservation")
	}
	var target string
	if err := db.NewRaw(`SELECT target_mbid::text FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='artist' AND old_mbid=?`,
		source.ProviderID, old).Scan(ctx, &target); err != nil || target != terminal {
		t.Fatalf("alias changed: target=%s err=%v", target, err)
	}
}
