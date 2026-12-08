//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPregapCorruptCacheProjectionPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repo := NewProviderCacheRepository(db)
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES('musicbrainz_config_identity','pregap-test') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "musicbrainz", Endpoint: "https://pregap.invalid", ConfigurationIdentity: "pregap-test"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	const release = "00000000-0000-4000-8000-000000000001"
	payload := json.RawMessage(`{"id":"` + release + `","title":"Album","media":[{"track-count":0,"pregap":{"id":"00000000-0000-4000-8000-000000000002","title":"Hidden","position":0,"number":"0","recording":{"id":"00000000-0000-4000-8000-000000000003","title":"Hidden"}}}]}`)
	if err := musicbrainz.ValidateLookupPayload("release", release, payload); err != nil {
		t.Fatalf("fixture is not a valid lookup: %v", err)
	}
	key := "release-lookup:" + release
	ticket, err := repo.BeginRefresh(ctx, source.ID, key, "pregap-test")
	if err != nil {
		t.Fatal(err)
	}
	graph := ProviderGraph{
		Complete: true,
		Releases: []ProviderRelease{{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+release)), ProviderKey: release, Title: "Album", RawSource: payload}},
		Entities: []ProviderSourceEntity{{Kind: "release", ProviderKey: release, Name: "Album",
			Fields:    json.RawMessage(`{"id":"` + release + `","title":"Album","normalized_tracks":[]}`),
			RawSource: payload, Authority: 3, Complete: true}},
	}
	if err := repo.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: payload, Graph: graph}); err != nil {
		t.Fatal(err)
	}
	err = db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		return validatePregapReuseProjection(ctx, tx, source, key, payload)
	})
	if err == nil {
		t.Fatal("mismatched pregap projection was accepted")
	}
}
