package persistence

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

func TestMergeMatchingCanonicalDependencies(t *testing.T) {
	scope := MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	id1 := "10000000-0000-4000-8000-000000000001"
	id2 := "10000000-0000-4000-8000-000000000002"
	base := MatchingCanonicalDependencies{SchemaVersion: 1, Scope: scope, Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}}
	first := base
	first.Entities = []MatchingCanonicalEntityRef{{Kind: "recording", MBID: id2, Absent: true}, {Kind: "artist", MBID: id1, ContentRevision: 1}}
	first.Discographies = []MatchingCanonicalDiscographyRef{{ArtistMBID: id2, ContentRevision: 2}}
	second := base
	second.Entities = []MatchingCanonicalEntityRef{{Kind: "artist", MBID: id1, ContentRevision: 1}, {Kind: "recording", MBID: id2, Absent: true}}
	second.Discographies = []MatchingCanonicalDiscographyRef{{ArtistMBID: id2, ContentRevision: 2}, {ArtistMBID: id1, ContentRevision: 1}}
	got, err := MergeMatchingCanonicalDependencies(first, second)
	if err != nil || !canonicalDependenciesValid(got) || len(got.Entities) != 2 || got.Entities[0].Kind != "artist" || !got.Entities[1].Absent || len(got.Discographies) != 2 || got.Discographies[0].ArtistMBID != id1 {
		t.Fatalf("merge: %+v, %v", got, err)
	}
	reversed, err := MergeMatchingCanonicalDependencies(second, first)
	if err != nil || !reflect.DeepEqual(got, reversed) {
		t.Fatalf("merge order changed result: %+v, %v", reversed, err)
	}
	empty, err := MergeMatchingCanonicalDependencies(base)
	if err != nil || empty.Entities == nil || empty.Discographies == nil {
		t.Fatalf("explicit empty arrays: %+v, %v", empty, err)
	}
	cases := []struct {
		name string
		sets []MatchingCanonicalDependencies
	}{
		{"no observations", nil},
		{"unknown arrays", []MatchingCanonicalDependencies{{SchemaVersion: 1, Scope: scope}}},
		{"scope mismatch", []MatchingCanonicalDependencies{base, {SchemaVersion: 1, Scope: MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}, Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}}}},
		{"entity revision conflict", []MatchingCanonicalDependencies{first, {SchemaVersion: 1, Scope: scope, Entities: []MatchingCanonicalEntityRef{{Kind: "artist", MBID: id1, ContentRevision: 2}}, Discographies: []MatchingCanonicalDiscographyRef{}}}},
		{"absence conflict", []MatchingCanonicalDependencies{first, {SchemaVersion: 1, Scope: scope, Entities: []MatchingCanonicalEntityRef{{Kind: "recording", MBID: id2, ContentRevision: 1}}, Discographies: []MatchingCanonicalDiscographyRef{}}}},
		{"discography conflict", []MatchingCanonicalDependencies{first, {SchemaVersion: 1, Scope: scope, Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{{ArtistMBID: id2, ContentRevision: 3}}}}},
		{"invalid schema", []MatchingCanonicalDependencies{{SchemaVersion: 2, Scope: scope, Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := MergeMatchingCanonicalDependencies(tc.sets...)
			if !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestCanonicalDependenciesValidation(t *testing.T) {
	scope := MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	base := MatchingCanonicalDependencies{SchemaVersion: MatchingCanonicalDependenciesSchemaVersion, Scope: scope, Entities: []MatchingCanonicalEntityRef{}, Discographies: []MatchingCanonicalDiscographyRef{}}
	if !canonicalDependenciesValid(base) {
		t.Fatal("explicit empty references must be valid")
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var decoded MatchingCanonicalDependencies
	if err = json.Unmarshal(raw, &decoded); err != nil || !canonicalDependenciesValid(decoded) {
		t.Fatalf("round trip: %s %v", raw, err)
	}
	var legacy MatchingCanonicalDependencies
	if err = json.Unmarshal([]byte(`{"schema_version":1,"scope":{"provider_source_id":"`+scope.ProviderSourceID.String()+`","configuration_identity":"config"}}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if canonicalDependenciesValid(legacy) {
		t.Fatal("missing arrays accepted")
	}
	id := "10000000-0000-4000-8000-000000000001"
	cases := []struct {
		name  string
		refs  []MatchingCanonicalEntityRef
		valid bool
	}{
		{"positive", []MatchingCanonicalEntityRef{{Kind: "release", MBID: id, ContentRevision: 1}}, true},
		{"zero", []MatchingCanonicalEntityRef{{Kind: "release", MBID: id}}, false},
		{"absent artist", []MatchingCanonicalEntityRef{{Kind: "artist", MBID: id, Absent: true}}, true},
		{"absent recording", []MatchingCanonicalEntityRef{{Kind: "recording", MBID: id, Absent: true}}, true},
		{"absent release", []MatchingCanonicalEntityRef{{Kind: "release", MBID: id, Absent: true}}, false},
		{"absent with revision", []MatchingCanonicalEntityRef{{Kind: "artist", MBID: id, Absent: true, ContentRevision: 1}}, false},
		{"negative absent", []MatchingCanonicalEntityRef{{Kind: "artist", MBID: id, Absent: true, ContentRevision: -1}}, false},
		{"duplicate absent and present", []MatchingCanonicalEntityRef{{Kind: "artist", MBID: id, Absent: true}, {Kind: "artist", MBID: id, ContentRevision: 1}}, false},
		{"duplicates", []MatchingCanonicalEntityRef{{Kind: "release", MBID: id, ContentRevision: 1}, {Kind: "release", MBID: id, ContentRevision: 1}}, false},
		{"order", []MatchingCanonicalEntityRef{{Kind: "release", MBID: id, ContentRevision: 1}, {Kind: "artist", MBID: id, ContentRevision: 1}}, false},
		{"invalid kind", []MatchingCanonicalEntityRef{{Kind: "other", MBID: id, ContentRevision: 1}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := base
			d.Entities = tc.refs
			if got := canonicalDependenciesValid(d); got != tc.valid {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestCanonicalMatchingDirectFields(t *testing.T) {
	evidence := []byte(`{"name":{"authority":3,"fetch_order":7},"title":{"authority":3,"fetch_order":7},"media":{"authority":3,"fetch_order":7},"normalized_tracks":{"authority":3,"fetch_order":7},"__tracks":{"authority":3,"fetch_order":7},"artist-credit":{"authority":2,"fetch_order":8},"date":{"authority":3,"fetch_order":7}}`)
	fields := []byte(`{"title":"Album","media":[],"normalized_tracks":[],"artist-credit":[{"name":"provisional"}],"date":"2001"}`)
	got, ok, err := canonicalMatchingDirectFields("release", "Album", fields, evidence, true)
	if err != nil || !ok || string(got) != `{"date":"2001","media":[],"normalized_tracks":[],"title":"Album"}` {
		t.Fatalf("direct fields: %s %v %v", got, ok, err)
	}
	for _, tc := range []struct {
		name     string
		fields   []byte
		evidence []byte
		complete bool
	}{
		{"incomplete", fields, evidence, false},
		{"missing tracks", []byte(`{"title":"Album","media":[]}`), evidence, true},
		{"unknown tracks", []byte(`{"title":"Album","media":[],"normalized_tracks":null}`), evidence, true},
		{"non direct title", fields, []byte(`{"name":{"authority":3,"fetch_order":7},"title":{"authority":2,"fetch_order":7}}`), true},
		{"mixed track observation", fields, []byte(`{"name":{"authority":3,"fetch_order":7},"title":{"authority":3,"fetch_order":7},"media":{"authority":3,"fetch_order":7},"normalized_tracks":{"authority":3,"fetch_order":8},"__tracks":{"authority":3,"fetch_order":7}}`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok, err := canonicalMatchingDirectFields("release", "Album", tc.fields, tc.evidence, tc.complete)
			if err != nil || ok {
				t.Fatalf("got usable=%v err=%v", ok, err)
			}
		})
	}
}
