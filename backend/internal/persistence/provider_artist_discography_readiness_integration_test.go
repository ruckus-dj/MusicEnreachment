//go:build integration

package persistence

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestArtistDiscographyReadinessRequiresMembershipPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigrated(t)
	provider, source, artist, providerArtist, localArtist := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, row := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','current')`, nil},
		{`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, []any{provider}},
		{`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,'musicbrainz','https://musicbrainz.test','current')`, []any{source, provider}},
		{`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Artist')`, []any{providerArtist, provider, artist.String()}},
		{`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, []any{localArtist}},
		{`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method) VALUES (?,?,?,'manual')`, []any{provider, providerArtist, localArtist}},
	} {
		if _, err := db.ExecContext(ctx, row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	cache := NewProviderCacheRepository(db)
	library := NewLibraryRepository(db)
	owner := ArtistDiscographyOwner{Inline: uuid.New()}
	check := func(want bool) {
		t.Helper()
		if got, err := cache.IsArtistDiscographyComplete(ctx, source, "current", artist.String()); err != nil || got != want {
			t.Fatalf("completion = %v, %v; want %v", got, err, want)
		}
		if got, err := cache.IsArtistDiscographyCompleteForOwner(ctx, owner, source, "current", artist.String()); err != nil || got != want {
			t.Fatalf("owner completion = %v, %v; want %v", got, err, want)
		}
		got, err := library.ReadLibraryArtist(ctx, localArtist)
		if err != nil || got == nil || got.DiscographyComplete != want {
			t.Fatalf("catalog artist = %#v, %v; want completion %v", got, err, want)
		}
	}
	check(false)
	key := ArtistDiscographyKey{ProviderSourceID: source, ConfigurationIdentity: "current", ArtistMBID: artist.String()}
	claim, snapshot, err := cache.ClaimArtistDiscography(ctx, key, owner, time.Time{})
	if err != nil || claim == nil || snapshot != nil {
		t.Fatalf("missing catalog preparation: claim=%#v snapshot=%#v error=%v", claim, snapshot, err)
	}
	if err := cache.ReleaseArtistDiscographyClaim(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at) VALUES (?,?,'current',?,0,now(),'[]','[]',1,now())`, source, provider, artist); err != nil {
		t.Fatal(err)
	}
	check(true)
	claim, snapshot, err = cache.ClaimArtistDiscography(ctx, key, owner, time.Time{})
	if err != nil || claim != nil || snapshot == nil || len(snapshot.ReleaseKeys) != 0 {
		t.Fatalf("verified empty preparation: claim=%#v snapshot=%#v error=%v", claim, snapshot, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source SET configuration_identity='other' WHERE id=?`, source); err != nil {
		t.Fatal(err)
	}
	check(false)
}
