//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLocalAutomaticPolicyRejectsUnicodeWhitespace(t *testing.T) {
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
		name, columns          string
		providerID, registryID uuid.UUID
	}{
		{"provider_local_artist", "provider_id,provider_artist_id,local_artist_id,method,policy_version", provider, artist},
		{"provider_local_release", "provider_id,provider_release_id,local_release_id,method,policy_version", provider, release},
		{"provider_local_recording", "provider_id,provider_recording_id,local_recording_id,method,policy_version", provider, recording},
		{"provider_local_track", "provider_id,provider_track_id,local_track_id,method,policy_version", provider, track},
		{"track_source", "id,track_id,media_variant_id,decision_method,policy_version", uuid.New(), uuid.New()},
	} {
		t.Run(table.name, func(t *testing.T) {
			for _, policy := range []string{"\r", "\t\n\v\f\r ", "\u0085\u00a0\u2003\u2028\u3000"} {
				query := fmt.Sprintf("INSERT INTO %s (%s) VALUES (?,?,?,'automatic',?)", table.name, table.columns)
				_, err := database.ExecContext(ctx, query, table.providerID, table.registryID, uuid.New(), policy)
				var databaseError *pgconn.PgError
				if !errors.As(err, &databaseError) || databaseError.Code != "23514" || databaseError.ConstraintName != table.name+"_check" {
					t.Fatalf("whitespace policy %q returned %v, want the policy CHECK violation (not an unrelated FK failure)", policy, err)
				}
			}
		})
	}
}
