//go:build integration

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestDiscographyInlineCheckpointCleanupPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "http://127.0.0.1:8081"); err != nil {
		t.Fatal(err)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	source, err := cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	key := persistence.ArtistDiscographyKey{ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: uuid.NewString()}
	claim := func(owner persistence.ArtistDiscographyOwner) *persistence.ArtistDiscographyClaim {
		t.Helper()
		got, snapshot, err := cache.ClaimArtistDiscography(ctx, key, owner, time.Time{})
		if err != nil || got == nil || snapshot != nil {
			t.Fatalf("claim = %+v, snapshot = %+v, error = %v", got, snapshot, err)
		}
		return got
	}
	partial := func(owner persistence.ArtistDiscographyOwner, claim *persistence.ArtistDiscographyClaim) {
		t.Helper()
		items := make([]musicbrainz.Entity, 0, 100)
		raws, keys := make([]string, 0, 100), make([]string, 0, 100)
		for i := 0; i < 100; i++ {
			id := fmt.Sprintf("%08x-0000-4000-8000-000000000000", i+1)
			raw := fmt.Sprintf(`{"id":%q,"title":"Release"}`, id)
			items = append(items, musicbrainz.Entity{ID: id, Raw: json.RawMessage(raw)})
			raws, keys = append(raws, raw), append(keys, id)
		}
		graph, err := NormalizeMusicBrainzArtistReleaseBrowse(musicbrainz.SearchResult{Items: items})
		if err != nil {
			t.Fatal(err)
		}
		response := persistence.ProviderSuccessfulResponse{
			Ticket:    persistence.ProviderRefreshTicket{ProviderSourceID: source.ID, ProviderID: source.ProviderID, ConfigurationIdentity: config.Identity, CacheKey: mbcatalog.ArtistReleaseBrowseKey(key.ArtistMBID, 0, 100)},
			FetchedAt: time.Now(), Payload: json.RawMessage(`{"release-count":101,"release-offset":0,"releases":[` + strings.Join(raws, ",") + `]` + `}`), Graph: graph,
		}
		if err := cache.ApplySuccessfulDiscographyPage(ctx, response, owner, key.ArtistMBID, persistence.ArtistDiscographyProgress{Total: 101, ReleaseKeys: keys}, 0, claim); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(kind string, owner uuid.UUID) bool {
		t.Helper()
		var found bool
		if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM artist_discography_checkpoint WHERE owner_kind=? AND owner_id=?)`, kind, owner).Scan(ctx, &found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	first := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
	firstClaim := claim(first)
	partial(first, firstClaim)
	if !exists("inline", first.Inline) {
		t.Fatal("accepted page did not save inline checkpoint")
	}
	if err := cache.ReleaseArtistDiscographyClaim(ctx, firstClaim); err != nil || exists("inline", first.Inline) {
		t.Fatalf("release retained inline checkpoint: %v", err)
	}

	old := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
	oldClaim := claim(old)
	partial(old, oldClaim)
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography_lease SET expires_at=clock_timestamp()-interval '1 second' WHERE token=?`, oldClaim.Token); err != nil {
		t.Fatal(err)
	}
	current := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
	currentClaim := claim(current)
	if exists("inline", old.Inline) {
		t.Fatal("takeover retained obsolete inline checkpoint")
	}
	partial(current, currentClaim)
	if err := cache.ReleaseArtistDiscographyClaim(ctx, oldClaim); err != nil || !exists("inline", current.Inline) {
		t.Fatalf("stale release removed current checkpoint: %v", err)
	}
	if err := cache.RenewArtistDiscographyClaim(ctx, currentClaim, current); err != nil {
		t.Fatalf("stale release removed current lease: %v", err)
	}
	if err := cache.ReleaseArtistDiscographyClaim(ctx, currentClaim); err != nil {
		t.Fatal(err)
	}
	t.Run("operation checkpoint survives takeover and release", func(t *testing.T) {
		const kind = "operation"
		ownerID, token := uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO artist_discography_checkpoint
				(owner_kind,owner_id,provider_source_id,configuration_identity,artist_mbid,release_total,next_offset,release_keys,release_hints)
				VALUES (?,?,?,?,?,1,0,'[]'::jsonb,'[]'::jsonb)`, kind, ownerID, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography_lease
				(provider_source_id,configuration_identity,artist_mbid,token,owner_kind,owner_id,expires_at)
				VALUES (?,?,?,?,?,?,clock_timestamp()+interval '1 minute')`,
			key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, token, kind, ownerID); err != nil {
			t.Fatal(err)
		}
		if err := cache.ReleaseArtistDiscographyClaim(ctx, &persistence.ArtistDiscographyClaim{Key: key, Token: token}); err != nil || !exists(kind, ownerID) {
			t.Fatalf("durable release changed checkpoint: %v", err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography_lease
				(provider_source_id,configuration_identity,artist_mbid,token,owner_kind,owner_id,expires_at)
				VALUES (?,?,?,?,?,?,clock_timestamp()-interval '1 second')`,
			key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, token, kind, ownerID); err != nil {
			t.Fatal(err)
		}
		next := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
		nextClaim := claim(next)
		if !exists(kind, ownerID) {
			t.Fatal("takeover deleted durable checkpoint")
		}
		if err := cache.ReleaseArtistDiscographyClaim(ctx, &persistence.ArtistDiscographyClaim{Key: key, Token: token}); err != nil || !exists(kind, ownerID) {
			t.Fatalf("stale durable release changed checkpoint: %v", err)
		}
		if err := cache.ReleaseArtistDiscographyClaim(ctx, nextClaim); err != nil || !exists(kind, ownerID) {
			t.Fatalf("release changed durable checkpoint: %v", err)
		}
	})
	rotated := persistence.ArtistDiscographyOwner{Inline: uuid.New()}
	rotatedClaim := claim(rotated)
	partial(rotated, rotatedClaim)
	// Release does not depend on the now-rotated current configuration.
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "http://127.0.0.1:8082"); err != nil {
		t.Fatal(err)
	}
	if err := cache.ReleaseArtistDiscographyClaim(ctx, rotatedClaim); err != nil || exists("inline", rotated.Inline) {
		t.Fatalf("release after rotation retained checkpoint: %v", err)
	}
}
