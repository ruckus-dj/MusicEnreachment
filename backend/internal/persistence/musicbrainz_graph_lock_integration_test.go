//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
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
	if err := writeMusicBrainzTestChange(ctx, writer, musicBrainzGraphCapture{providerID: provider}, "artist",
		[]string{oldMBID}, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'New')`, uuid.New(), provider, oldMBID); err != nil {
		t.Fatal(err)
	}
	if err := insertMatchingBinding(ctx, writer, "artist", provider, unrelated, local, "manual", nil); err != nil {
		t.Fatalf("unrelated binding was blocked: %v", err)
	}
	if err := writeMusicBrainzTestChange(ctx, writer, musicBrainzGraphCapture{providerID: provider}, "artist", []string{unrelatedMBID},
		`DELETE FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, provider, unrelated); err != nil {
		t.Fatal(err)
	}
	if err := insertMatchingBinding(ctx, writer, "artist", provider, target, local, "manual", nil); err != nil {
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
		{testpostgres.ManualBindingSQL("artist", 1),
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
	if _, err := rematch.ExecContext(ctx, testpostgres.MoveBindingSQL("artist", "", `provider_id=? AND provider_artist_id=? AND local_artist_id=?`), target, provider, old, incumbent); err != nil {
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
		// The binding CTE can push INSERT past pg_stat_activity's query limit.
		// Identify the writer by its target table lock and the actual blocker.
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_locks
			WHERE locktype='relation' AND relation='provider_local_artist'::regclass
				AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
				AND mode='RowExclusiveLock' AND granted AND ?=ANY(pg_blocking_pids(pid)))`, pid).Scan(ctx, &blocked); err != nil {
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
		// The explicit post-insert check sees the committed retirement.
		// It is a domain conflict, not a PostgreSQL serialization failure.
		if !errors.Is(err, ErrIncomingMatchConflict) || isMatchingWriteContention(err) {
			t.Fatalf("stale matching insert = %v, want a retirement conflict", err)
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
	// An apply must protect even the first insertion of an absent artist,
	// without blocking an unrelated card on the same provider source.
	if _, err := fence.ExecContext(ctx, "SAVEPOINT apply_cards"); err != nil {
		t.Fatal(err)
	}
	if err := lockMatchingCards(ctx, fence, source.ID, proof.observed, true); err != nil {
		t.Fatal(err)
	}
	independent, cancelIndependent := context.WithTimeout(ctx, 3*time.Second)
	defer cancelIndependent()
	// Even groups sharing an artist can verify their inputs concurrently.
	if err := db.RunInTx(independent, nil, func(ctx context.Context, tx bun.Tx) error {
		return lockMatchingCards(ctx, tx, source.ID, proof.observed, true)
	}); err != nil {
		t.Fatalf("concurrent apply reader was blocked: %v", err)
	}
	if err := cache.ApplySuccessfulResponse(independent, second); err != nil {
		t.Fatalf("unrelated response was blocked on the same source: %v", err)
	}
	overlapping, cancelOverlapping := context.WithTimeout(ctx, 3*time.Second)
	defer cancelOverlapping()
	done := make(chan error, 1)
	go func() { done <- cache.ApplySuccessfulResponse(overlapping, first) }()
	for {
		var blocked bool
		if err := fence.NewRaw(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND locktype='advisory' AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(overlapping, &blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("first insert bypassed matching apply: %v", err)
		case <-overlapping.Done():
			t.Fatal(overlapping.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := fence.ExecContext(ctx, "ROLLBACK TO SAVEPOINT apply_cards"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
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

	// Hold the projection reservation before opening the first transaction.
	// Both release cards introduce the same recording MBID and reverse layout.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	makeRelease := func(releaseKey, artistKey, recordingKey string) ProviderSuccessfulResponse {
		t.Helper()
		base := publicationProviderTagAuthorityGraph()
		trackKey := uuid.NewString()
		replacements := strings.NewReplacer(
			base.Releases[0].ProviderKey, releaseKey,
			base.Artists[0].ProviderKey, artistKey,
			base.Recordings[0].ProviderKey, recordingKey,
			"dddddddd-dddd-4ddd-8ddd-dddddddddddd", trackKey,
			base.Releases[0].ID.String(), uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+releaseKey)).String(),
			base.Artists[0].ID.String(), uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:"+artistKey)).String(),
			base.Recordings[0].ID.String(), uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+recordingKey)).String(),
			base.Tracks[0].ID.String(), musicbrainz.ReleaseTrackID(releaseKey, trackKey).String(),
		)
		encoded, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		var graph ProviderGraph
		if err := json.Unmarshal([]byte(replacements.Replace(string(encoded))), &graph); err != nil {
			t.Fatal(err)
		}
		graph.Releases[0].RawSource = json.RawMessage(replacements.Replace(string(base.Releases[0].RawSource)))
		graph.Artists[0].RawSource = json.RawMessage(replacements.Replace(string(base.Artists[0].RawSource)))
		for i := range graph.Entities {
			graph.Entities[i].Fields = json.RawMessage(replacements.Replace(string(base.Entities[i].Fields)))
			graph.Entities[i].RawSource = json.RawMessage(replacements.Replace(string(base.Entities[i].RawSource)))
		}
		graph.Entities = graph.Entities[:1]
		graph.Entities[0].FieldEvidence["media"] = catalogdb.FieldEvidence{Authority: 3}
		graph.Artists[0] = ProviderArtist{ID: graph.Artists[0].ID, ProviderKey: graph.Artists[0].ProviderKey}
		if graph.Releases[0].ProviderKey != releaseKey || !providerLookupObjectIdentity(graph.Releases[0].RawSource, releaseKey) {
			t.Fatalf("release fixture key=%s want=%s raw=%s", graph.Releases[0].ProviderKey, releaseKey, graph.Releases[0].RawSource)
		}
		ticket, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+releaseKey, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		return ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: graph.Releases[0].RawSource, Graph: graph}
	}
	sharedRecording := uuid.NewString()
	cardA := makeRelease(uuid.NewString(), uuid.NewString(), sharedRecording)
	cardB := makeRelease(uuid.NewString(), uuid.NewString(), sharedRecording)
	cardC := makeRelease(uuid.NewString(), uuid.NewString(), uuid.NewString())
	entered, releaseFirst := make(chan struct{}), make(chan struct{})
	defer close(releaseFirst)
	type outcome struct {
		attempts int
		err      error
	}
	run := func(response ProviderSuccessfulResponse, pause bool) <-chan outcome {
		done := make(chan outcome, 1)
		go func() {
			var result outcome
			result.err = cache.saveProviderProjection(ctx, response, func(attempt ProviderSuccessfulResponse) error {
				result.attempts++
				if pause && result.attempts == 1 {
					close(entered)
					select {
					case <-releaseFirst:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				_, err := cache.applyProviderResponse(ctx, attempt)
				return err
			})
			done <- result
		}()
		return done
	}
	a := run(cardA, true)
	<-entered
	b := run(cardB, false)
	c := run(cardC, false)
	select {
	case result := <-c:
		if result.err != nil || result.attempts != 1 {
			t.Fatalf("independent card: attempts=%d err=%v", result.attempts, result.err)
		}
	case <-ctx.Done():
		t.Fatal("independent card blocked:", ctx.Err())
	}
	select {
	case result := <-b:
		t.Fatalf("shared recording card bypassed reservation: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	// Unblock A once; avoid closing twice in the deferred cleanup.
	releaseFirst <- struct{}{}
	for name, done := range map[string]<-chan outcome{"first": a, "second": b} {
		select {
		case result := <-done:
			if result.err != nil || result.attempts != 1 {
				t.Fatalf("%s card: attempts=%d err=%v", name, result.attempts, result.err)
			}
		case <-ctx.Done():
			t.Fatalf("%s card blocked: %v", name, ctx.Err())
		}
	}
	var cards, tracks, recordings, cached int
	if err := db.NewRaw(`SELECT
		(SELECT count(*) FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key IN (?,?)),
		(SELECT count(*) FROM provider_source_release_track t JOIN provider_recording r ON r.id=t.recording_id
		 JOIN provider_release rel ON rel.id=t.release_id
		 WHERE t.provider_source_id=? AND r.provider_id=? AND r.provider_key=? AND rel.provider_key IN (?,?) AND t.present),
		(SELECT count(*) FROM provider_recording WHERE provider_id=? AND provider_key=?),
		(SELECT count(*) FROM provider_response_cache WHERE provider_source_id=? AND cache_key IN (?,?) AND payload IS NOT NULL AND accepted_generation=generation)`,
		source.ID, cardA.Graph.Releases[0].ProviderKey, cardB.Graph.Releases[0].ProviderKey,
		source.ID, provider.ID, sharedRecording, cardA.Graph.Releases[0].ProviderKey, cardB.Graph.Releases[0].ProviderKey,
		provider.ID, sharedRecording, source.ID, cardA.Ticket.CacheKey, cardB.Ticket.CacheKey).Scan(ctx, &cards, &tracks, &recordings, &cached); err != nil {
		t.Fatal(err)
	}
	if cards != 2 || tracks != 2 || recordings != 1 || cached != 2 {
		t.Fatalf("persisted shared recording: cards=%d tracks=%d recordings=%d cached=%d", cards, tracks, recordings, cached)
	}
}
