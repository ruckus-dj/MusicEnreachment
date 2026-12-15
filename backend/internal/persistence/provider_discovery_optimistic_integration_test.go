//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestProviderDiscoveryDetectsFirstConcurrentCard(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	key := uuid.NewString()
	response := ProviderSuccessfulResponse{
		Ticket: ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID,
			ConfigurationIdentity: source.ConfigurationIdentity, CacheKey: "artist-search:concurrent"},
		Payload: json.RawMessage(`{"artists":[]}`), FetchedAt: time.Now(),
		Graph: ProviderGraph{
			Artists: []ProviderArtist{{ID: uuid.New(), ProviderKey: key}},
			Entities: []ProviderSourceEntity{{Kind: "artist", ProviderKey: key, Name: "Discovery",
				Authority: 1, Fields: json.RawMessage(`{"name":"Discovery"}`)}},
		},
	}
	hook := &afterProviderRead{query: "FROM musicbrainz_evidence_revision", run: func() {
		writer, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		if err := db.RunInTx(writer, nil, func(ctx context.Context, tx bun.Tx) error {
			return writeMusicBrainzTestChange(ctx, tx, musicBrainzGraphCapture{sourceID: source.ID}, "artist", []string{key}, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,name,authority,complete,fetch_order,content_revision,last_successful_check_at)
			VALUES (?,?,'artist',?,'Direct',3,true,1,1,now())`, source.ID, source.ProviderID, key)
		}); err != nil {
			t.Fatal(err)
		}
	}}
	var order int64
	err := NewProviderCacheRepository(db.WithQueryHook(hook)).applyDiscoveryAttempt(ctx, response, &order, nil, nil, nil, &mandatoryArtistSearchRetry{})
	if hook.run != nil || !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("discovery used superseded absence: %v", err)
	}
	check := func(wantRegistry bool) int64 {
		t.Helper()
		var name string
		var revision int64
		var registered bool
		err := db.NewRaw(`SELECT name,r.revision,EXISTS(SELECT 1 FROM provider_artist WHERE provider_id=? AND provider_key=?)
			FROM provider_source_entity JOIN musicbrainz_evidence_revision r USING(provider_source_id,entity_kind,provider_key)
			WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`,
			source.ProviderID, key, source.ID, key).Scan(ctx, &name, &revision, &registered)
		if err != nil || name != "Direct" || registered != wantRegistry {
			t.Fatalf("card=%q registry=%t want=%t err=%v", name, registered, wantRegistry, err)
		}
		return revision
	}
	before := check(false)
	if err := repo.ApplySuccessfulDiscovery(ctx, response); err != nil {
		t.Fatal(err)
	}
	if after := check(true); after != before {
		t.Fatalf("skipped authoritative card changed evidence revision: %d -> %d", before, after)
	}
}

func TestProviderDiscoveryRetryPreservesFetchOrder(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, source := seedMusicBrainzMergeSource(t, ctx, db)
	key := uuid.NewString()
	response := ProviderSuccessfulResponse{
		Ticket: ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID,
			ConfigurationIdentity: source.ConfigurationIdentity, CacheKey: "artist-search:retry"},
		Payload: json.RawMessage(`{"artists":[]}`), FetchedAt: time.Now(),
		Graph: ProviderGraph{
			Artists: []ProviderArtist{{ID: uuid.New(), ProviderKey: key}},
			Entities: []ProviderSourceEntity{{Kind: "artist", ProviderKey: key, Name: "Earlier",
				Authority: 1, Fields: json.RawMessage(`{"name":"Earlier"}`)}},
		},
	}
	hook := &afterProviderRead{query: "FROM musicbrainz_evidence_revision", run: func() {
		writer, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		if err := db.RunInTx(writer, nil, func(ctx context.Context, tx bun.Tx) error {
			return writeMusicBrainzTestChange(ctx, tx, musicBrainzGraphCapture{sourceID: source.ID}, "artist", []string{key}, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,complete,fetch_order)
			SELECT ?,?,'artist',?,'Later','{"name":"Later"}',
				jsonb_build_object('name',jsonb_build_object('authority',1,'fetch_order',n)),1,false,n
			FROM (SELECT nextval('provider_fetch_order_seq') AS n) AS later`, source.ID, source.ProviderID, key)
		}); err != nil {
			t.Fatal(err)
		}
	}}
	if err := NewProviderCacheRepository(db.WithQueryHook(hook)).ApplySuccessfulDiscovery(ctx, response); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := db.NewRaw(`SELECT name FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='artist'
		AND provider_key=?`, source.ID, key).Scan(ctx, &name); err != nil || name != "Later" {
		t.Fatalf("older response overtook newer evidence: name=%q err=%v", name, err)
	}
}
