//go:build integration

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzDirectLookupIssueRetainsAcceptedCardPostgreSQL(t *testing.T) {
	const release = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const target = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	var status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch status.Load() {
		case http.StatusNotFound:
			w.WriteHeader(http.StatusNotFound)
		case http.StatusMovedPermanently:
			w.Header().Set("Location", "/ws/2/release/"+target)
			w.WriteHeader(http.StatusMovedPermanently)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Accepted release","media":[]}`, release)
		}
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	fetch := NewProviderFetchService(registry, NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	source, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.LookupRelease(ctx, release); err != nil {
		t.Fatal(err)
	}
	localRelease, localArtist := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Test artist')`, localArtist); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Existing local album')`, localRelease); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
			VALUES (?,0,?,'Test artist','')`, localRelease, localArtist); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method)
			SELECT provider_id,id,?,'manual' FROM provider_release WHERE provider_key=? AND provider_id=?`, localRelease, release, source.ProviderID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	expireReleaseCard(t, db, release)
	before, err := cache.MusicBrainzCardCheckedAt(ctx, source.ID, source.ConfigurationIdentity, "release", release)
	if err != nil || before == nil {
		t.Fatalf("read accepted freshness: %v, %v", before, err)
	}
	readIssue := func(wantStatus, wantTarget string) {
		t.Helper()
		detail, err := persistence.NewLibraryRepository(db).ReadReleaseDetail(ctx, localRelease)
		if err != nil || detail == nil {
			t.Fatalf("read release detail: %+v, %v", detail, err)
		}
		issue := detail.MusicBrainzIssue
		if issue == nil || issue.Status != wantStatus || issue.ReplacementMBID != wantTarget {
			t.Fatalf("lookup issue: %+v; want %q/%q", issue, wantStatus, wantTarget)
		}
		if !detail.CanRefreshMusicBrainz || detail.Title != "Existing local album" {
			t.Fatalf("lookup changed existing local title or binding: %+v", detail)
		}
	}

	status.Store(http.StatusNotFound)
	if _, err := fetch.LookupRelease(ctx, release); !errors.Is(err, musicbrainz.ErrEntityNotFound) {
		t.Fatalf("not found lookup: %v", err)
	}
	readIssue(persistence.MusicBrainzLookupNotFound, "")

	status.Store(http.StatusMovedPermanently)
	var replacement *musicbrainz.EntityReplacementError
	if _, err := fetch.LookupRelease(ctx, release); !errors.As(err, &replacement) || replacement.ToMBID != target {
		t.Fatalf("redirect lookup: %v", err)
	}
	readIssue(persistence.MusicBrainzLookupReplacementPending, target)

	checked, err := cache.MusicBrainzCardCheckedAt(ctx, source.ID, source.ConfigurationIdentity, "release", release)
	if err != nil || checked == nil || !checked.Equal(*before) {
		t.Fatalf("issue changed accepted freshness: %v → %v, %v", before, checked, err)
	}
	accepted, err := fetch.CachedResponse(ctx, "release-lookup:"+release)
	if err != nil || accepted == nil || musicbrainz.ValidateLookupPayload("release", release, accepted.Payload) != nil {
		t.Fatalf("issue replaced the last good card: %+v, %v", accepted, err)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL+"/changed"); err != nil {
		t.Fatal(err)
	}
	detail, err := persistence.NewLibraryRepository(db).ReadReleaseDetail(ctx, localRelease)
	if err != nil || detail == nil || !detail.CanRefreshMusicBrainz || detail.MusicBrainzIssue != nil {
		t.Fatalf("release leaked old provider configuration status or lost its binding: %+v, %v", detail, err)
	}
}
