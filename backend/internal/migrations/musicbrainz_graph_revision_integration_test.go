//go:build integration

package migrations_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func revisionWriterFixture(t *testing.T, db *bun.DB) (*persistence.ProviderCacheRepository, persistence.ProviderSource) {
	t.Helper()
	ctx := t.Context()
	repo := persistence.NewProviderCacheRepository(db)
	source := persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "main",
		Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
	if err := repo.CreateProvider(ctx, &persistence.Provider{ID: source.ProviderID, Code: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	return repo, source
}

func TestMusicBrainzGraphRevisionWriters(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo, source := revisionWriterFixture(t, db)
	key := uuid.NewString()
	ticket := persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID,
		ConfigurationIdentity: source.ConfigurationIdentity, CacheKey: "artist-search:revision"}
	read := func() (revision, base int64) {
		t.Helper()
		if err := db.NewRaw(`SELECT COALESCE(max(revision),0),COALESCE(max(base_revision),0)
			FROM musicbrainz_graph_revision WHERE provider_id=? AND entity_kind='artist' AND provider_key=?`,
			source.ProviderID, key).Scan(ctx, &revision, &base); err != nil {
			t.Fatal(err)
		}
		return revision, base
	}
	apply := func(name string) {
		t.Helper()
		response := persistence.ProviderSuccessfulResponse{Ticket: ticket, Payload: json.RawMessage(`{"artists":[]}`),
			FetchedAt: time.Now(), Graph: persistence.ProviderGraph{
				Artists: []persistence.ProviderArtist{{ID: uuid.New(), ProviderKey: key}},
				Entities: []persistence.ProviderSourceEntity{{Kind: "artist", ProviderKey: key, Name: name,
					Authority: 1, Fields: json.RawMessage(`{"name":"` + name + `"}`)}},
			}}
		if err := repo.ApplySuccessfulDiscovery(ctx, response); err != nil {
			t.Fatal(err)
		}
	}
	if revision, _ := read(); revision != 0 {
		t.Fatalf("untouched identity has revision %d", revision)
	}
	apply("First")
	created, base := read()
	if created == 0 || base != 0 {
		t.Fatalf("first graph creation revision/base = %d/%d", created, base)
	}
	apply("Second")
	if revision, base := read(); revision != created || base != 0 {
		t.Fatalf("refreshing an existing identity changed graph revision/base to %d/%d", revision, base)
	}
}
