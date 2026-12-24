//go:build integration

package persistence_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMatchingSnapshotKeepsUnmarkedRecordingTitlePositionOwnedPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixture := newIncomingMatchFixture(t, ctx, db, func(raw json.RawMessage) json.RawMessage {
		// Force the position title to come from the embedded recording.
		return bytes.Replace(raw, []byte(`"title":"Fixture Track","number":"1"`), []byte(`"title":"","number":"1"`), 1)
	})
	const releaseKey = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	// Seed a conflicting provider-wide projection without a direct-lookup marker.
	const recordingKey = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	if _, err := db.NewRaw(`INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,raw_source,authority,complete,fetch_order)
		VALUES (?,?,'recording',?,'Unmarked Recording',
		'{"title":"Unmarked Recording","artist-credit":[{"name":"Unmarked Credit","artist":{"id":"ffffffff-ffff-4fff-8fff-ffffffffffff","name":"Canonical Recording Artist"}}]}'::jsonb,
		'{"title":{"authority":3,"fetch_order":1},"artist-credit":{"authority":3,"fetch_order":1},"name":{"authority":3,"fetch_order":1}}'::jsonb,
		'{}'::jsonb,3,false,1)`, fixture.source, fixture.provider, recordingKey).Exec(ctx); err != nil {
		t.Fatalf("seed unmarked recording projection: %v", err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	queryKeys := []string{"release-lookup:" + fixture.releaseKeys[0], "release-lookup:" + fixture.releaseKeys[1]}
	snapshot, err := cache.GetMusicBrainzMatchingSnapshot(ctx, "https://musicbrainz.example/ws/2", "incoming-match-integration",
		fixture.releaseKeys, queryKeys)
	if err != nil {
		t.Fatalf("read matching snapshot: %v", err)
	}
	var selected *catalogdb.MatchingRelease
	for index := range snapshot.Releases {
		if snapshot.Releases[index].ProviderKey == releaseKey {
			selected = &snapshot.Releases[index]
		}
	}
	if selected == nil || len(selected.Tracks) != 1 {
		t.Fatalf("snapshot lacks selected release: %+v", snapshot.Releases)
	}
	if track := selected.Tracks[0]; track.RecordingTitle != "" || track.TrackTitle != "Fixture Track" {
		t.Fatalf("snapshot titles: shared=%q position=%q, want only embedded position title", track.RecordingTitle, track.TrackTitle)
	}
}
