package service

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestValidProviderMBIDRejectsNil(t *testing.T) {
	if validProviderMBID(uuid.Nil.String()) {
		t.Fatal("nil MusicBrainz ID accepted")
	}
	if !validProviderMBID(uuid.NewString()) {
		t.Fatal("valid MusicBrainz ID rejected")
	}
}

func TestIsCompoundDiscographyOperation(t *testing.T) {
	const artist = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	source, identity := uuid.New(), "configuration"
	key := mbcatalog.ArtistDiscographyKey(artist)
	base := persistence.Operation{Kind: artistDiscographyOperationKind, ProviderSourceID: &source,
		ProviderConfigurationIdentity: &identity, ProviderCacheKey: &key,
		InputSnapshot: []byte(`{"schema_version":1,"mbid":"` + artist + `","discography":true,"limit":100}`)}
	for _, tc := range []struct {
		name   string
		mutate func(*persistence.Operation)
		want   bool
	}{
		{name: "compound", mutate: func(*persistence.Operation) {}, want: true},
		{name: "missing page size", mutate: func(op *persistence.Operation) {
			op.InputSnapshot = []byte(`{"schema_version":1,"mbid":"` + artist + `","discography":true}`)
		}},
		{name: "invalid limit", mutate: func(op *persistence.Operation) {
			op.InputSnapshot = []byte(`{"schema_version":1,"mbid":"` + artist + `","discography":true,"limit":99}`)
		}},
		{name: "negative limit", mutate: func(op *persistence.Operation) {
			op.InputSnapshot = []byte(`{"schema_version":1,"mbid":"` + artist + `","discography":true,"limit":-1}`)
		}},
		{name: "ordinary page", mutate: func(op *persistence.Operation) {
			op.InputSnapshot = []byte(`{"schema_version":1,"mbid":"` + artist + `","offset":0,"limit":100}`)
			pageKey := mbcatalog.ArtistReleaseBrowseKey(artist, 0, 100)
			op.ProviderCacheKey = &pageKey
		}},
		{name: "wrong kind", mutate: func(op *persistence.Operation) { op.Kind = "provider_release_lookup" }},
		{name: "wrong key", mutate: func(op *persistence.Operation) {
			wrong := mbcatalog.ArtistReleaseBrowseKey(artist, 0, 100)
			op.ProviderCacheKey = &wrong
		}},
		{name: "compound with page offset", mutate: func(op *persistence.Operation) {
			op.InputSnapshot = []byte(`{"schema_version":1,"mbid":"` + artist + `","discography":true,"limit":100,"offset":100}`)
		}},
		{name: "unknown intent field", mutate: func(op *persistence.Operation) {
			op.InputSnapshot = []byte(`{"schema_version":1,"mbid":"` + artist + `","discography":true,"limit":100,"extra":true}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := base
			tc.mutate(&op)
			if got := isCompoundDiscographyOperation(&op); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestColdLookupPauseIsScopedAndExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate providerFetchGate
		key := providerFetchKey{uuid.New(), "current", "release-lookup:one"}
		release, err := gate.acquire(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		gate.pause(key)
		release()
		for _, other := range []providerFetchKey{
			{uuid.New(), key.configurationIdentity, key.cacheKey},
			{key.sourceID, "changed", key.cacheKey},
			{key.sourceID, key.configurationIdentity, "release-lookup:two"},
		} {
			if remaining := gate.cooldownRemaining(other); remaining != 0 {
				t.Fatalf("unrelated key %+v paused for %v", other, remaining)
			}
		}
		if remaining := gate.cooldownRemaining(key); remaining != 5*time.Second {
			t.Fatalf("pause = %v, want 5s", remaining)
		}
		time.Sleep(5 * time.Second)
		if remaining := gate.cooldownRemaining(key); remaining != 0 {
			t.Fatalf("pause at expiry = %v", remaining)
		}
	})
}
