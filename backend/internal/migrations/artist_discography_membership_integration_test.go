//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestArtistDiscographyMembershipMigrationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	provider, source, artist := uuid.New(), uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider(id, code) VALUES (?, 'musicbrainz')`, provider); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source
		(id, provider_id, namespace, endpoint, configuration_identity) VALUES (?, ?, 'musicbrainz', 'https://example.test', 'config')`,
		source, provider); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,'config',?,0,now(),'[]','[]',1,now())`, source, provider, artist); err != nil {
		t.Fatalf("empty authoritative membership: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET release_count=1,
		release_mbids='["00000000-0000-0000-0000-000000000001"]',
		release_hints='[{"release_id":"00000000-0000-0000-0000-000000000001","title":"Release","disambiguation":"","date":"","track_count":null,"artist_credit":"","artist_credits":[],"catalog_numbers":[]}]'
		WHERE artist_mbid=?`, artist); err != nil {
		t.Fatalf("typed authoritative membership: %v", err)
	}
	for _, tc := range []struct {
		name  string
		json  string
		hints string
	}{
		{name: "unsorted", json: `["00000000-0000-0000-0000-000000000002","00000000-0000-0000-0000-000000000001"]`, hints: `[{"release_id":"00000000-0000-0000-0000-000000000002"},{"release_id":"00000000-0000-0000-0000-000000000001"}]`},
		{name: "duplicate", json: `["00000000-0000-0000-0000-000000000001","00000000-0000-0000-0000-000000000001"]`, hints: `[{"release_id":"00000000-0000-0000-0000-000000000001"},{"release_id":"00000000-0000-0000-0000-000000000001"}]`},
		{name: "hint count", json: `["00000000-0000-0000-0000-000000000001","00000000-0000-0000-0000-000000000002"]`, hints: `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, `UPDATE provider_artist_discography
				SET release_count=2, release_mbids=?::jsonb, release_hints=?::jsonb WHERE artist_mbid=?`, tc.json, tc.hints, artist)
			if err == nil {
				t.Fatal("invalid membership accepted")
			}
		})
	}
	for _, column := range []string{"release_mbids", "release_hints", "content_revision", "last_verified_at"} {
		t.Run("null "+column, func(t *testing.T) {
			if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET `+column+`=NULL WHERE artist_mbid=?`, artist); err == nil {
				t.Fatal("null membership field accepted")
			}
		})
	}

	listener, err := pgx.Connect(ctx, testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close(ctx)
	if _, err := listener.Exec(ctx, `LISTEN melotrove_data_changed`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography
		SET last_verified_at=last_verified_at + interval '1 second' WHERE artist_mbid=?`, artist); err != nil {
		t.Fatal(err)
	}
	quietCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_, err = listener.WaitForNotification(quietCtx)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("freshness-only update notification: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography
		SET content_revision=content_revision+1 WHERE artist_mbid=?`, artist); err != nil {
		t.Fatal(err)
	}
	notifyCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := listener.WaitForNotification(notifyCtx); err != nil {
		t.Fatalf("revision update notification: %v", err)
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM provider_artist_discography WHERE artist_mbid=?`, artist); err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography_lease
		(provider_source_id, configuration_identity, artist_mbid, token, owner_kind, owner_id, expires_at)
		VALUES (?, 'config', ?, ?, 'inline', ?, now())`, source, artist, uuid.New(), owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO artist_discography_checkpoint
		(owner_kind, owner_id, provider_source_id, configuration_identity, artist_mbid, release_total, next_offset, release_keys, release_hints)
		VALUES ('inline', ?, ?, 'config', ?, 0, 0, '[]', '[]')`, owner, source, artist); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE artist_discography_checkpoint SET release_hints=NULL WHERE owner_id=?`, owner); err == nil {
		t.Fatal("null checkpoint hints accepted")
	}
	if _, err := db.ExecContext(ctx, `UPDATE artist_discography_checkpoint SET release_hints='[{}]' WHERE owner_id=?`, owner); err == nil {
		t.Fatal("mismatched checkpoint hints accepted")
	}
	for _, table := range []string{"provider_artist_discography_lease", "artist_discography_checkpoint"} {
		for _, kind := range []string{"album", "unknown"} {
			t.Run(table+"/"+kind, func(t *testing.T) {
				_, err := db.ExecContext(ctx, `UPDATE `+table+` SET owner_kind=?`, kind)
				pgerr, ok := err.(*pgconn.PgError)
				if !ok || pgerr.Code != "23514" {
					t.Fatalf("invalid owner kind %q in %s: expected check violation, got %v", kind, table, err)
				}
			})
		}
	}
}
