//go:build integration

package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzBindingScopeExcludesOnlyAffectedIdentities(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	provider, target, unrelated, local := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	oldMBID, targetMBID, unrelatedMBID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, []any{provider}},
		{`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Target'),(?,?,?,'Unrelated')`,
			[]any{target, provider, targetMBID, unrelated, provider, unrelatedMBID}},
		{`INSERT INTO local_artist(id,name) VALUES (?,'Local')`, []any{local}},
	} {
		if _, err := db.ExecContext(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}

	fence, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fence.Rollback() }()
	if err := lockMusicBrainzBindingScope(ctx, fence, provider, "artist", oldMBID, targetMBID); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if err := lockMusicBrainzGraphKeysMode(ctx, writer, provider, true, true, []string{musicBrainzGraphKey("artist", oldMBID)}); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("absent parent graph lock = %v, want contention", err)
	}
	if err := lockMusicBrainzGraphKeysMode(ctx, writer, provider, true, true, []string{musicBrainzGraphKey("recording", oldMBID)}); err != nil {
		t.Fatalf("same MBID in a different kind was blocked: %v", err)
	}
	if _, err := writer.ExecContext(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
		t.Fatal(err)
	}
	if err := lockMusicBrainzBindingScope(ctx, writer, provider, "artist", unrelatedMBID, uuid.NewString()); err != nil {
		t.Fatalf("disjoint merge in same artist graph was blocked: %v", err)
	}
	// Drive the actual registry writer, not only the advisory-lock primitive.
	// The guarded predecessor does not have a parent row yet.
	if _, err := writer.ExecContext(ctx, `SAVEPOINT before_registry_write`); err != nil {
		t.Fatal(err)
	}
	graph := ProviderGraph{Artists: []ProviderArtist{{ID: uuid.New(), ProviderKey: oldMBID}}}
	var pgerr *pgconn.PgError
	if err := applyProviderGraph(ctx, writer, ProviderRefreshTicket{ProviderID: provider}, graph, acceptedProviderSourceChanges{}); !errors.As(err, &pgerr) || pgerr.Code != "55P03" {
		t.Fatalf("phantom predecessor registry write = %v, want lock_not_available", err)
	}
	if _, err := writer.ExecContext(ctx, `ROLLBACK TO SAVEPOINT before_registry_write`); err != nil {
		t.Fatal(err)
	}
	const bind = `INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method) VALUES (?,?,?,'manual')`
	if _, err := writer.ExecContext(ctx, bind, provider, unrelated, local); err != nil {
		t.Fatalf("unrelated binding was blocked: %v", err)
	}
	if _, err := writer.ExecContext(ctx, `DELETE FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, provider, unrelated); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(ctx, bind, provider, target, local); !errors.As(err, &pgerr) || pgerr.Code != "55P03" {
		t.Fatalf("phantom destination binding error = %v, want lock_not_available", err)
	}
}
