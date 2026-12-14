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
	if _, err := db.ExecContext(ctx, `INSERT INTO artist_discography_checkpoint
		(owner_kind,owner_id,provider_source_id,configuration_identity,artist_mbid,release_total,next_offset,release_keys,release_hints)
		VALUES ('inline',?,?,'current',?,1,0,'[]','[]')`, owner.Inline, source, artist); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `UPDATE artist_discography_checkpoint SET release_total=2 WHERE owner_id=?`, owner.Inline); err != nil {
		t.Fatal(err)
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	progress, err := cache.LoadArtistDiscographyProgress(bounded, owner, source, "current", artist.String())
	if err != nil || progress == nil || progress.Total != 1 {
		t.Fatalf("read committed checkpoint during concurrent write: progress=%+v err=%v", progress, err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	progress, err = cache.LoadArtistDiscographyProgress(ctx, owner, source, "current", artist.String())
	if err != nil || progress == nil || progress.Total != 2 {
		t.Fatalf("read updated checkpoint: progress=%+v err=%v", progress, err)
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
