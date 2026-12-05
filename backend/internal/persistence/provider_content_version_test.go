package persistence

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestProviderContentFields(t *testing.T) {
	tests := []struct {
		name     string
		entity   ProviderSourceEntity
		current  string
		expected string
	}{
		{
			name: "sparse fields retain title and ignore transport",
			entity: ProviderSourceEntity{Kind: "release", Name: "Album",
				Fields: json.RawMessage(`{"score":99,"__tracks":true,"date":null}`)},
			current:  `{"name":"Album","title":"Album","score":10,"date":"2020","__credits":true}`,
			expected: `{"name":"Album","title":"Album","date":null}`,
		},
		{
			name: "incomplete collection does not replace either field",
			entity: ProviderSourceEntity{Kind: "release",
				Fields: json.RawMessage(`{"media":[],"normalized_artist_credits":[]}`)},
			current:  `{"media":[1],"normalized_tracks":[2],"artist-credit":[3],"normalized_artist_credits":[4]}`,
			expected: `{"media":[1],"normalized_tracks":[2],"artist-credit":[3],"normalized_artist_credits":[4]}`,
		},
		{
			name: "paired empty arrays clear collections",
			entity: ProviderSourceEntity{Kind: "release",
				Fields: json.RawMessage(`{"media":[],"normalized_tracks":[],"artist-credit":[],"normalized_artist_credits":[]}`)},
			current:  `{"media":[1],"normalized_tracks":[2],"artist-credit":[3],"normalized_artist_credits":[4]}`,
			expected: `{"media":[],"normalized_tracks":[],"artist-credit":[],"normalized_artist_credits":[]}`,
		},
		{
			name: "name overrides incoming field name",
			entity: ProviderSourceEntity{Kind: "artist", Name: "New",
				Fields: json.RawMessage(`{"name":"Other"}`)},
			current:  `{"name":"Old"}`,
			expected: `{"name":"New"}`,
		},
		{
			name: "release title name overrides conflicting extra name",
			entity: ProviderSourceEntity{Kind: "release", Name: "Album",
				Fields: json.RawMessage(`{"title":"Album","name":"Unrelated"}`)},
			current:  `{"name":"Album","title":"Album"}`,
			expected: `{"name":"Album","title":"Album"}`,
		},
		{
			name: "sparse name remains usable without normalized name",
			entity: ProviderSourceEntity{Kind: "artist",
				Fields: json.RawMessage(`{"name":"Artist"}`)},
			current:  `{}`,
			expected: `{"name":"Artist"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, got, err := providerContentFields(tt.entity, []byte(tt.current))
			if err != nil {
				t.Fatal(err)
			}
			var actual, expected any
			if err := json.Unmarshal(got, &actual); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.expected), &expected); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(actual, expected) {
				t.Fatalf("effective fields = %s, want %s", got, tt.expected)
			}
		})
	}
}
