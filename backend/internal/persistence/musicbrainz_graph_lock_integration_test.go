//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzGraphScopeRejectsOnlyOverlappingGraphChanges(t *testing.T) {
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
	proof := musicBrainzGraphCapture{providerID: provider}
	if err := proof.observe(ctx, fence, "artist", oldMBID, targetMBID); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	independent := musicBrainzGraphCapture{providerID: provider}
	if err := independent.observe(ctx, fence, "recording", oldMBID); err != nil {
		t.Fatalf("same MBID in a different kind was blocked: %v", err)
	}
	if _, err := writer.ExecContext(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'New')`, uuid.New(), provider, oldMBID); err != nil {
		t.Fatal(err)
	}
	const bind = `INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method) VALUES (?,?,?,'manual')`
	if _, err := writer.ExecContext(ctx, bind, provider, unrelated, local); err != nil {
		t.Fatalf("unrelated binding was blocked: %v", err)
	}
	if _, err := writer.ExecContext(ctx, `DELETE FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, provider, unrelated); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(ctx, bind, provider, target, local); err != nil {
		t.Fatalf("eligible binding was blocked by the application graph scope: %v", err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := independent.advance(ctx, fence); err != nil {
		t.Fatal(err)
	}
	if err := proof.advance(ctx, fence); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("accepted stale graph: %v", err)
	}
}

func TestMatchingBindingCannotReviveConcurrentManualRetirement(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	provider, old, target, incumbent, provisional := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, []any{provider}},
		{`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Old'),(?,?,?,'Target')`,
			[]any{old, provider, uuid.NewString(), target, provider, uuid.NewString()}},
		{`INSERT INTO local_artist(id,name) VALUES (?,'Incumbent')`, []any{incumbent}},
		{`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method) VALUES (?,?,?,'manual')`,
			[]any{provider, old, incumbent}},
	} {
		if _, err := db.ExecContext(ctx, step.query, step.args...); err != nil {
			t.Fatal(err)
		}
	}

	rematch, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rematch.Rollback() }()
	var pid int
	if err := rematch.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	if _, err := rematch.ExecContext(ctx, `UPDATE provider_local_artist SET provider_artist_id=?
		WHERE provider_id=? AND provider_artist_id=? AND local_artist_id=?`, target, provider, old, incumbent); err != nil {
		t.Fatal(err)
	}
	if _, err := rematch.ExecContext(ctx, `INSERT INTO musicbrainz_manual_entity_receipt
		(preview_digest,provider_id,entity_kind,old_provider_entity_id,intent)
		VALUES (repeat('a',64),?,'artist',?,'{}')`, provider, old); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			resolved, err := resolveMatchingAlias(ctx, tx, provider, old, "artist")
			if err != nil {
				return fmt.Errorf("resolve before retirement commits: %w", err)
			}
			if resolved != old {
				return fmt.Errorf("resolved to %s, want pre-retirement identity %s", resolved, old)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Provisional')`, provisional); err != nil {
				return err
			}
			return insertMatchingBinding(ctx, tx, "artist", provider, resolved, provisional, "manual", nil)
		})
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND strpos(query,'INSERT INTO provider_local_artist') > 0
				AND ?=ANY(pg_blocking_pids(pid)))`, pid).Scan(ctx, &blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("matching insert did not wait for rematch: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	if err := rematch.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		// The graph trigger now detects the stale statement before the
		// post-insert retirement check. Deliveries retry the whole transaction.
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "40001" || !errors.Is(matchingWriteConflict(err), ErrIncomingMatchConflict) {
			t.Fatalf("stale matching insert = %v, want serialization failure and synchronous conflict", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Provisional')`, provisional); err != nil {
			return err
		}
		return insertMatchingBinding(ctx, tx, "artist", provider, old, provisional, "manual", nil)
	}); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("fresh attempt to bind retired artist = %v, want matching conflict", err)
	}
	var oldBound, targetBound, provisionalExists bool
	if err := db.NewRaw(`SELECT
		EXISTS (SELECT 1 FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?),
		EXISTS (SELECT 1 FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=? AND local_artist_id=?),
		EXISTS (SELECT 1 FROM local_artist WHERE id=?)`,
		provider, old, provider, target, incumbent, provisional).Scan(ctx, &oldBound, &targetBound, &provisionalExists); err != nil {
		t.Fatal(err)
	}
	if oldBound || !targetBound || provisionalExists {
		t.Fatalf("after rollback: old bound=%t, target bound=%t, provisional artist=%t", oldBound, targetBound, provisionalExists)
	}
}

func TestMusicBrainzProviderWritesOnSameSourceUseEntityScope(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	cache := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "graph-scope"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	reserve := func() ProviderSuccessfulResponse {
		t.Helper()
		id := uuid.NewString()
		ticket, err := cache.BeginRefresh(ctx, source.ID, "artist-lookup:"+id, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Artist","sort-name":"Artist"}`, id))
		return ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now(), Payload: payload,
			Graph: ProviderGraph{
				Entities: []ProviderSourceEntity{{Kind: "artist", ProviderKey: id, Name: "Artist", Fields: payload, RawSource: payload, Authority: 3}},
				Artists:  []ProviderArtist{{ID: uuid.New(), ProviderKey: id, Name: "Artist", RawSource: payload}},
			},
		}
	}
	first, second := reserve(), reserve()
	fence, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fence.Rollback() }()
	proof, err := observeProviderCards(ctx, fence, source.ID, first.Graph)
	if err != nil {
		t.Fatal(err)
	}
	independent, cancelIndependent := context.WithTimeout(ctx, 3*time.Second)
	defer cancelIndependent()
	if err := cache.ApplySuccessfulResponse(independent, second); err != nil {
		t.Fatalf("unrelated response was blocked on the same source: %v", err)
	}
	overlapping, cancelOverlapping := context.WithTimeout(ctx, 3*time.Second)
	defer cancelOverlapping()
	if err := cache.ApplySuccessfulResponse(overlapping, first); err != nil {
		t.Fatalf("overlapping response blocked: %v", err)
	}
	if err := proof.advance(ctx, fence); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("stale proof accepted: %v", err)
	}
	if err := fence.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, first); err != nil {
		t.Fatalf("overlapping response failed after release: %v", err)
	}
}
