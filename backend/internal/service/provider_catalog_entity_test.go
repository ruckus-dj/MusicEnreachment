package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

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
