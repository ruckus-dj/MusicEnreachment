package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestRecordingProbeAllowed(t *testing.T) {
	for _, code := range []string{"network_failure", "http_status", "cancelled", "http_deadline", "admission_deadline", ""} {
		for _, status := range []int{0, 400, 401, 403, 404, 408, 429, 500, 501, 502, 503, 504} {
			want := code == "network_failure" && status == 0
			switch status {
			case 500, 502, 503, 504:
				want = code == "http_status"
			}
			if recordingProbeAllowed(code, status) != want {
				t.Fatalf("probe eligibility for %q HTTP %d: want %t", code, status, want)
			}
		}
	}
}

func TestExecuteCatalogEntityRejectsInvalidBeforeDependencies(t *testing.T) {
	valid := persistence.MusicBrainzCatalogEntityArgs{
		SourceID: uuid.New(), ConfigurationIdentity: "identity", EntityKind: "release",
		MBID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	}
	for _, tc := range []struct {
		name string
		edit func(*persistence.MusicBrainzCatalogEntityArgs)
	}{
		{name: "source", edit: func(a *persistence.MusicBrainzCatalogEntityArgs) { a.SourceID = uuid.Nil }},
		{name: "identity", edit: func(a *persistence.MusicBrainzCatalogEntityArgs) { a.ConfigurationIdentity = "" }},
		{name: "kind", edit: func(a *persistence.MusicBrainzCatalogEntityArgs) { a.EntityKind = "artist" }},
		{name: "mbid", edit: func(a *persistence.MusicBrainzCatalogEntityArgs) { a.MBID = "bad" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := valid
			tc.edit(&args)
			err := (&ProviderFetchService{}).ExecuteCatalogEntity(context.Background(), args)
			if !errors.Is(err, ErrCatalogEntityInvalid) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}
