//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestFrozenArtistCreditsKeepEditionAliasesInEitherOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse=%t", reverse), func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := t.Context()
			providerID, sourceID, artistID := uuid.New(), uuid.New(), uuid.New()
			const artistKey = "00000000-0000-4000-8000-000000000101"
			if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES (?,?)`, providerID, "musicbrainz"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
				VALUES (?,?,?,'https://musicbrainz.example/ws/2','test')`, sourceID, providerID, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'')`, artistID, providerID, artistKey); err != nil {
				t.Fatal(err)
			}
			releases := []uuid.UUID{uuid.New(), uuid.New()}
			order := []int{0, 1}
			if reverse {
				order = []int{1, 0}
			}
			for _, index := range order {
				raw := json.RawMessage(fmt.Sprintf(`[{"name":"Alias %d","joinphrase":" & ","artist":{"id":%q,"name":"Shared artist"}}]`, index, artistKey))
				credits, _, err := decodeFrozenCredits(raw)
				if err != nil {
					t.Fatal(err)
				}
				applyFrozenArtistName(nil, &credits[0])
				err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Edition')`, releases[index]); err != nil {
						return err
					}
					return materializeFrozenArtistCredits(ctx, tx, MatchingApplySnapshotSourceV2{ID: sourceID, ProviderID: providerID},
						releases[index], "release_artist", credits, "test-policy", "test-revision")
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			for index, releaseID := range releases {
				var name, label, join string
				err := db.NewRaw(`SELECT a.name,c.name,c.name_join_phrase FROM release_artist c
					JOIN local_artist a ON a.id=c.artist_id WHERE c.release_id=?`, releaseID).Scan(ctx, &name, &label, &join)
				if err != nil || name != "Shared artist" || label != fmt.Sprintf("Alias %d", index) || join != " & " {
					t.Fatalf("edition %d credit = %q %q %q, err=%v", index, name, label, join, err)
				}
				mbid := artistKey
				credit := librarymetadata.ArtistCredit{ArtistName: name, CreditName: label, JoinPhrase: join, MBID: &mbid}
				projection, err := publication.ProjectTags(publication.TagProjectionInput{
					Release:  publication.ReleaseTags{Title: "Edition", Artist: []librarymetadata.ArtistCredit{credit}},
					Position: publication.PositionTags{Title: "Track", Artist: []librarymetadata.ArtistCredit{credit}},
				})
				if err != nil || len(projection.Tags["ARTISTS"]) != 1 || projection.Tags["ARTISTS"][0] != "Shared artist" ||
					len(projection.Tags["ALBUMARTISTS"]) != 1 || projection.Tags["ALBUMARTISTS"][0] != "Shared artist" ||
					len(projection.Tags["ALBUMARTIST"]) != 1 || projection.Tags["ALBUMARTIST"][0] != label+join {
					t.Fatalf("edition %d projected tags = %+v, err=%v", index, projection.Tags, err)
				}
			}
		})
	}
}
