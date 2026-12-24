//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLocalAutomaticDecisionRejectsUnknownOrigin(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	provider, artist, release, recording, track := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, seed := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, []any{provider}},
		{`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'artist')`, []any{artist, provider, uuid.NewString()}},
		{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'release')`, []any{release, provider, uuid.NewString()}},
		{`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'recording')`, []any{recording, provider, uuid.NewString()}},
		{`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
			VALUES (?,?,?,?,0,0,'1')`, []any{track, provider, release, recording}},
	} {
		if _, err := database.ExecContext(ctx, seed.query, seed.args...); err != nil {
			t.Fatalf("seed provider registry: %v", err)
		}
	}
	for _, table := range []struct {
		name, kind             string
		providerID, registryID uuid.UUID
	}{
		{"provider_local_artist", "artist", provider, artist},
		{"provider_local_release", "release", provider, release},
		{"provider_local_recording", "recording", provider, recording},
		{"provider_local_track", "track", provider, track},
		{"track_source", "", uuid.New(), uuid.New()},
	} {
		t.Run(table.name, func(t *testing.T) {
			query := `INSERT INTO track_source(id,track_id,media_variant_id,decision_method,decision_origin)
				VALUES (?,?,sha256(uuid_send(?)),'automatic',?)`
			if table.kind != "" {
				query = testpostgres.BindingSQL(table.kind, `VALUES (?,?,?,'automatic',?)`)
			}
			for _, origin := range []string{"unknown", "", "   ", "\t\n", "\u00a0", "\u2003", " matching "} {
				_, err := database.ExecContext(ctx, query, table.providerID, table.registryID, uuid.New(), origin)
				var databaseError *pgconn.PgError
				if !errors.As(err, &databaseError) || databaseError.Code != "23514" || databaseError.ConstraintName != table.name+"_check" {
					t.Fatalf("invalid origin %q returned %v, want the origin CHECK violation (not an unrelated FK failure)", origin, err)
				}
			}
		})
	}
}
