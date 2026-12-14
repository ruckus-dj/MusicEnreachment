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

const insertEvidenceCache = `INSERT INTO provider_response_cache
	(provider_source_id,provider_id,cache_key,payload,fetched_at,accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
	VALUES (?,?,?,'{}',now(),1,decode(repeat('00',32),'hex'),'config')`

func evidenceFixture(t *testing.T, db *bun.DB) (provider, source uuid.UUID) {
	t.Helper()
	provider, source = uuid.New(), uuid.New()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'main','','config')`, source, provider); err != nil {
		t.Fatal(err)
	}
	return provider, source
}

func TestMusicBrainzEvidenceRevisionWriters(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo, source := revisionWriterFixture(t, db)
	key, firstTarget, secondTarget := uuid.NewString(), uuid.NewString(), uuid.NewString()
	read := func(key string) (revision, base int64) {
		t.Helper()
		if err := db.NewRaw(`SELECT COALESCE(max(revision),0),COALESCE(max(base_revision),0)
			FROM musicbrainz_evidence_revision WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`,
			source.ID, key).Scan(ctx, &revision, &base); err != nil {
			t.Fatal(err)
		}
		return revision, base
	}
	assertAdvance := func(key string, previous int64) int64 {
		t.Helper()
		revision, base := read(key)
		if revision <= previous || base != previous {
			t.Fatalf("%s revision/base = %d/%d; want advancement from %d", key, revision, base, previous)
		}
		return revision
	}
	begin := func() persistence.ProviderRefreshTicket {
		t.Helper()
		ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+key, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	redirect := func(ticket persistence.ProviderRefreshTicket, target string) {
		t.Helper()
		if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, persistence.MusicBrainzLookupIssue{
			Status: persistence.MusicBrainzLookupReplacementPending, ReplacementMBID: target, ObservedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	ticket := begin()
	if revision, _ := read(key); revision != 0 {
		t.Fatalf("reservation installed a guard: %d", revision)
	}
	redirect(ticket, firstTarget)
	first, firstBucket := assertAdvance(key, 0), assertAdvance(firstTarget, 0)
	redirect(ticket, firstTarget)
	if revision, _ := read(key); revision != first {
		t.Fatalf("replayed issue advanced the guard: %d -> %d", first, revision)
	}
	redirect(begin(), secondTarget)
	second := assertAdvance(key, first)
	firstBucket = assertAdvance(firstTarget, firstBucket)
	secondBucket := assertAdvance(secondTarget, 0)

	ticket = begin()
	if revision, _ := read(key); revision != second {
		t.Fatalf("reservation changed accepted evidence: %d -> %d", second, revision)
	}
	payload := json.RawMessage(`{"id":"` + key + `","name":"Artist","sort-name":"Artist"}`)
	response := persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: payload,
		Graph: persistence.ProviderGraph{
			Artists: []persistence.ProviderArtist{{ID: uuid.New(), ProviderKey: key, Name: "Artist", RawSource: payload}},
			Entities: []persistence.ProviderSourceEntity{{Kind: "artist", ProviderKey: key, Name: "Artist",
				Authority: 3, Complete: true, Fields: payload, RawSource: payload}},
		}}
	if err := repo.ApplySuccessfulResponse(ctx, response); err != nil {
		t.Fatal(err)
	}
	accepted := assertAdvance(key, second)
	assertAdvance(secondTarget, secondBucket)
	if revision, _ := read(firstTarget); revision != firstBucket {
		t.Fatalf("clearing the issue advanced an unrelated bucket: %d -> %d", firstBucket, revision)
	}
	if err := repo.ApplySuccessfulResponse(ctx, response); err != nil {
		t.Fatal(err)
	}
	if revision, _ := read(key); revision != accepted {
		t.Fatalf("replayed response advanced the guard: %d -> %d", accepted, revision)
	}

	settings := persistence.NewSettingsRepository(db)
	saveConfig := func(mode, endpoint, identity string) {
		t.Helper()
		if _, err := settings.SetSetupMusicBrainzConfig(ctx, mode, endpoint, identity); err != nil {
			t.Fatal(err)
		}
	}
	saveConfig("public", "", source.ConfigurationIdentity)
	if revision, _ := read(key); revision != accepted {
		t.Fatalf("unchanged configuration advanced the guard: %d -> %d", accepted, revision)
	}
	saveConfig("self-hosted", "https://different.example.test", "rotated")
	assertAdvance(key, accepted)
	if revision, _ := read(uuid.NewString()); revision != 0 {
		t.Fatalf("configuration change installed an untouched guard: %d", revision)
	}
}
