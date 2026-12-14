//go:build integration

package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

const insertEvidenceCard = `INSERT INTO provider_source_entity
	(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order)
	VALUES (?,?,'release',?,3,1)`

const insertEvidenceCache = `INSERT INTO provider_response_cache
	(provider_source_id,provider_id,cache_key,payload,fetched_at,accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
	VALUES (?,?,?,'{}',now(),1,decode(repeat('00',32),'hex'),'config')`

const insertEvidenceIssue = `INSERT INTO musicbrainz_lookup_issue
	(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
	VALUES (?,'config','release',?,'not_found',now(),1,1)`

func evidenceFixture(t *testing.T, db *bun.DB) (provider, source uuid.UUID) {
	t.Helper()
	provider, source = uuid.New(), uuid.New()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'main','','config')`, source, provider); err != nil {
		t.Fatal(err)
	}
	return provider, source
}

func readEvidenceRevision(t *testing.T, ctx context.Context, db *bun.DB, source uuid.UUID, kind, key string) (revision, base int64) {
	t.Helper()
	err := db.NewRaw(`SELECT COALESCE(r.revision,0),COALESCE(r.base_revision,0)
		FROM (VALUES (?::uuid,?::text,?::text)) k(provider_source_id,entity_kind,provider_key)
		LEFT JOIN musicbrainz_evidence_revision r USING (provider_source_id,entity_kind,provider_key)`, source, kind, key).
		Scan(ctx, &revision, &base)
	if err != nil {
		t.Fatal(err)
	}
	return revision, base
}

func TestMusicBrainzEvidenceRevisionSparseUpgradeAndWriters(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, musicBrainzGraphRevisionMigration)
	provider, source := evidenceFixture(t, db)
	key, moved := uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(insertEvidenceCard, source, provider, key)
	exec(insertEvidenceCache, source, provider, "release-lookup:"+key)
	exec(insertEvidenceIssue, source, key)

	applyMigrationsThrough(t, db, musicBrainzEvidenceRevisionMigration)
	assertSparse := func() {
		t.Helper()
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM musicbrainz_evidence_revision`).Scan(ctx, &count); err != nil || count != 0 {
			t.Fatalf("migration backfilled evidence guards: count %d, error %v", count, err)
		}
	}
	assertSparse()
	change := func(kind, key, query string, args ...any) {
		t.Helper()
		before, _ := readEvidenceRevision(t, ctx, db, source, kind, key)
		exec(query, args...)
		after, base := readEvidenceRevision(t, ctx, db, source, kind, key)
		if after <= before || base != before {
			t.Fatalf("%s: revision/base %d/%d did not advance from %d", query, after, base, before)
		}
	}
	unchanged := func(kind, key, query string, args ...any) {
		t.Helper()
		before, base := readEvidenceRevision(t, ctx, db, source, kind, key)
		exec(query, args...)
		if after, gotBase := readEvidenceRevision(t, ctx, db, source, kind, key); after != before || gotBase != base {
			t.Fatalf("%s: revision/base %d/%d changed from %d/%d", query, after, gotBase, before, base)
		}
	}

	unchanged("release", key, `UPDATE provider_source_entity SET fields=fields`)
	unchanged("release", key, `UPDATE provider_source_entity SET updated_at=updated_at+interval '1 second'`)
	unchanged("release", key, `UPDATE musicbrainz_lookup_issue SET fetch_order=fetch_order`)
	unchanged("release", key, `UPDATE provider_response_cache SET payload=payload,generation=generation+1,fetch_order=fetch_order+1`)
	for _, prefix := range []string{"release-url-lookup-v1:", "release-browse:", "artist-search:"} {
		unchanged("release", key, insertEvidenceCache, source, provider, prefix+key)
	}
	exec(insertEvidenceCache, source, provider, "release-lookup:"+key+":page")
	unchanged("artist", key, `INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,generation,fetch_order)
		VALUES (?,?,?,1,1)`, source, provider, "artist-lookup:"+key)
	unchanged("artist", key, `DELETE FROM provider_response_cache WHERE cache_key=?`, "artist-lookup:"+key)
	assertSparse()

	change("release", key, `UPDATE provider_source_entity SET fields='{"tracks":[]}',field_evidence='{"tracks":{"authority":3}}'`)
	change("release", key, `UPDATE provider_source_entity SET content_revision=1,last_successful_check_at=now()`)
	unchanged("release", key, `UPDATE provider_source_entity SET updated_at=updated_at+interval '1 second'`)
	change("release", key, `UPDATE provider_source_entity SET last_successful_check_at=last_successful_check_at+interval '1 second'`)
	change("release", key, `UPDATE provider_response_cache SET accepted_generation=accepted_generation+1 WHERE cache_key=?`, "release-lookup:"+key)
	change("release", key, `UPDATE provider_response_cache SET payload='{"accepted":true}' WHERE cache_key=?`, "release-lookup:"+key)
	change("release", key, `UPDATE provider_response_cache SET accepted_payload_sha256=decode(repeat('01',32),'hex') WHERE cache_key=?`, "release-lookup:"+key)
	change("release", key, `UPDATE provider_response_cache SET accepted_configuration_identity='new-config' WHERE cache_key=?`, "release-lookup:"+key)
	change("release", key, `UPDATE musicbrainz_lookup_issue SET merge_conflict_reason='conflict',merge_conflict_fetch_order=fetch_order`)

	rekey := func(fromKind, fromKey, toKind, toKey, query string, args ...any) {
		t.Helper()
		before, _ := readEvidenceRevision(t, ctx, db, source, fromKind, fromKey)
		change(toKind, toKey, query, args...)
		if after, base := readEvidenceRevision(t, ctx, db, source, fromKind, fromKey); after <= before || base != before {
			t.Fatalf("%s: old endpoint revision/base %d/%d did not advance from %d", query, after, base, before)
		}
	}
	rekey("release", key, "release", moved, `UPDATE provider_source_entity SET provider_key=?`, moved)
	change("release", moved, `DELETE FROM provider_source_entity`)
	change("release", key, insertEvidenceCard, source, provider, key)
	rekey("release", key, "recording", moved, `UPDATE provider_response_cache SET cache_key=? WHERE cache_key=?`, "recording-lookup:"+moved, "release-lookup:"+key)
	change("recording", moved, `DELETE FROM provider_response_cache WHERE cache_key=?`, "recording-lookup:"+moved)
	change("artist", key, insertEvidenceCache, source, provider, "artist-lookup:"+key)
	rekey("release", key, "release", moved, `UPDATE musicbrainz_lookup_issue SET mbid=?`, moved)
	change("release", moved, `DELETE FROM musicbrainz_lookup_issue`)
	change("release", key, insertEvidenceIssue, source, key)

	target, otherTarget := uuid.NewString(), uuid.NewString()
	change("release", target, `UPDATE musicbrainz_lookup_issue SET status='replacement_pending',replacement_mbid=?`, target)
	rekey("release", key, "release", target, `UPDATE musicbrainz_lookup_issue SET observed_at=observed_at+interval '1 second'`)
	unchanged("release", target, `UPDATE musicbrainz_lookup_issue SET merge_conflict_reason='other conflict'`)
	rekey("release", target, "release", otherTarget, `UPDATE musicbrainz_lookup_issue SET replacement_mbid=?`, otherTarget)
	rekey("release", key, "release", otherTarget, `UPDATE musicbrainz_lookup_issue SET configuration_identity='new-config'`)
	rekey("release", key, "release", otherTarget, `UPDATE musicbrainz_lookup_issue SET status='not_found',replacement_mbid=NULL`)
	change("release", otherTarget, `UPDATE musicbrainz_lookup_issue SET status='replacement_pending',replacement_mbid=?`, otherTarget)
	rekey("release", key, "release", otherTarget, `DELETE FROM musicbrainz_lookup_issue`)
	rekey("release", key, "release", otherTarget, `INSERT INTO musicbrainz_lookup_issue
		(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
		VALUES (?,'config','release',?,'replacement_pending',?,now(),1,1)`, source, key, otherTarget)

	snapshot := func() string {
		t.Helper()
		var result string
		err := db.NewRaw(`SELECT jsonb_build_array(
			(SELECT jsonb_agg(e ORDER BY provider_key) FROM provider_source_entity e),
			(SELECT jsonb_agg(c ORDER BY cache_key) FROM provider_response_cache c),
			(SELECT jsonb_agg(i ORDER BY mbid) FROM musicbrainz_lookup_issue i)
		)::text`).Scan(ctx, &result)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := snapshot()
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{musicBrainzEvidenceRevisionMigration}, "rolled back")
	if relationName(t, db, "musicbrainz_evidence_revision") != nil || snapshot() != before {
		t.Fatal("populated rollback retained the guard table or changed evidence")
	}
	exec(`UPDATE provider_source_entity SET name='after rollback'`)
	exec(`UPDATE provider_response_cache SET accepted_generation=2`)
	exec(`UPDATE musicbrainz_lookup_issue SET fetch_order=2`)
	applyMigrationsThrough(t, db, musicBrainzEvidenceRevisionMigration)
	assertSparse()
}

func TestMusicBrainzEvidenceRevisionProviderScopeAndSourceCascade(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, musicBrainzEvidenceRevisionMigration)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	otherProvider, otherSource := uuid.New(), uuid.New()
	provider, source := uuid.New(), uuid.New()
	cardKey, cachedKey := uuid.NewString(), uuid.NewString()
	cacheKey := "release-lookup:" + cachedKey
	exec(`INSERT INTO provider(id,code) VALUES (?,'other')`, otherProvider)
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'main','','config')`, otherSource, otherProvider)
	exec(insertEvidenceCard, otherSource, otherProvider, cardKey)
	exec(insertEvidenceCache, otherSource, otherProvider, cacheKey)
	exec(`UPDATE provider_source_entity SET name='other'`)
	exec(`UPDATE provider_response_cache SET accepted_generation=2`)
	assertNonMusicBrainz := func() {
		t.Helper()
		for _, key := range []string{cardKey, cachedKey} {
			if rev, _ := readEvidenceRevision(t, ctx, db, otherSource, "release", key); rev != 0 {
				t.Fatalf("non-MusicBrainz evidence advanced %s to %d", key, rev)
			}
		}
	}
	assertNonMusicBrainz()

	// All rows are new to the very same statement. Looking up the provider
	// under the frozen guard snapshot would silently skip this evidence.
	exec(`WITH added_provider AS (
			INSERT INTO provider(id,code) VALUES (?,'musicbrainz') RETURNING id
		), added_source AS (
			INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
			SELECT ?,id,'main','','config' FROM added_provider RETURNING id,provider_id
		), added_card AS (
			INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order)
			SELECT id,provider_id,'release',?,3,1 FROM added_source
		)
		INSERT INTO provider_response_cache
			(provider_source_id,provider_id,cache_key,payload,fetched_at,accepted_generation,accepted_payload_sha256)
		SELECT id,provider_id,?,'{}',now(),1,decode(repeat('00',32),'hex') FROM added_source`,
		provider, source, cardKey, cacheKey)
	card, cardBase := readEvidenceRevision(t, ctx, db, source, "release", cardKey)
	cached, cachedBase := readEvidenceRevision(t, ctx, db, source, "release", cachedKey)
	if card == 0 || cached == 0 || cardBase != 0 || cachedBase != 0 {
		t.Fatalf("same-statement provider creation lost evidence: card %d/%d, cache %d/%d", card, cardBase, cached, cachedBase)
	}

	// Cross-provider rekeys must consider the old and new endpoints separately.
	move := func(fromSource, toSource, toProvider uuid.UUID) {
		t.Helper()
		exec(`UPDATE provider_source_entity SET provider_source_id=?,provider_id=? WHERE provider_source_id=?`,
			toSource, toProvider, fromSource)
		exec(`UPDATE provider_response_cache SET provider_source_id=?,provider_id=? WHERE provider_source_id=?`,
			toSource, toProvider, fromSource)
	}
	assertAdvanced := func(key string, previous int64) int64 {
		t.Helper()
		revision, base := readEvidenceRevision(t, ctx, db, source, "release", key)
		if revision <= previous || base != previous {
			t.Fatalf("revision/base %d/%d for %s did not advance from %d", revision, base, key, previous)
		}
		return revision
	}
	exec(`DELETE FROM provider_source_entity WHERE provider_source_id=?`, otherSource)
	exec(`DELETE FROM provider_response_cache WHERE provider_source_id=?`, otherSource)
	move(source, otherSource, otherProvider)
	card = assertAdvanced(cardKey, card)
	cached = assertAdvanced(cachedKey, cached)
	assertNonMusicBrainz()
	move(otherSource, source, provider)
	card = assertAdvanced(cardKey, card)
	cached = assertAdvanced(cachedKey, cached)
	assertNonMusicBrainz()

	exec(`DELETE FROM provider_source WHERE id=?`, source)
	assertAdvanced(cardKey, card)
	assertAdvanced(cachedKey, cached)
}

func TestMusicBrainzEvidenceRevisionConcurrentWriter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		cacheFirst  bool
		sameRowWait bool
	}{
		{name: "card wins absent guard"},
		{name: "cache wins existing guard", cacheFirst: true},
		{name: "card update waits before trigger", sameRowWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testpostgres.Open(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			applyMigrationsThrough(t, db, musicBrainzGraphRevisionMigration)
			provider, source := evidenceFixture(t, db)
			key := uuid.NewString()
			if _, err := db.ExecContext(ctx, insertEvidenceCard, source, provider, key); err != nil {
				t.Fatal(err)
			}
			applyMigrationsThrough(t, db, musicBrainzEvidenceRevisionMigration)
			if tc.cacheFirst {
				if _, err := db.ExecContext(ctx, insertEvidenceIssue, source, key); err != nil {
					t.Fatal(err)
				}
			}
			observed, observedBase := readEvidenceRevision(t, ctx, db, source, "release", key)
			winnerSQL, winnerArgs := `UPDATE provider_source_entity SET name='winner'`, []any{}
			loserSQL, loserArgs := insertEvidenceCache, []any{source, provider, "release-lookup:" + key}
			loserPersisted := `SELECT EXISTS (SELECT FROM provider_response_cache)`
			if tc.cacheFirst {
				winnerSQL, loserSQL = loserSQL, winnerSQL
				winnerArgs, loserArgs = loserArgs, winnerArgs
				loserPersisted = `SELECT EXISTS (SELECT FROM provider_source_entity WHERE name='winner')`
			}
			if tc.sameRowWait {
				loserSQL, loserArgs = `UPDATE provider_source_entity SET name='loser'`, nil
				loserPersisted = `SELECT EXISTS (SELECT FROM provider_source_entity WHERE name='loser')`
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			var pid int
			if err := tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, winnerSQL, winnerArgs...); err != nil {
				t.Fatal(err)
			}
			// Two more witnesses in one statement retain the original base.
			// None of the writes blocks a plain observation.
			if _, err := tx.ExecContext(ctx, `INSERT INTO musicbrainz_lookup_issue
				(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order)
				SELECT ?,configuration,'release',?,'not_found',now(),1,1
				FROM (VALUES ('other-config'),('another-config')) c(configuration)`, source, key); err != nil {
				t.Fatal(err)
			}
			if rev, base := readEvidenceRevision(t, ctx, db, source, "release", key); rev != observed || base != observedBase {
				t.Fatalf("uncommitted revision/base visible: %d/%d", rev, base)
			}

			result := make(chan error, 1)
			go func() {
				_, err := db.ExecContext(ctx, loserSQL, loserArgs...)
				result <- err
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waiting bool
				if err := db.NewRaw(`SELECT EXISTS (
					SELECT FROM pg_stat_activity WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))
				)`, pid).Scan(ctx, &waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case err := <-result:
					t.Fatalf("expected evidence write to wait, got %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-ticker.C:
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				assertTrackEditionSQLState(t, err, "40001")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var persisted bool
			if err := db.NewRaw(loserPersisted).Scan(ctx, &persisted); err != nil || persisted {
				t.Fatalf("losing evidence write persisted: %v, error %v", persisted, err)
			}
			winner, base := readEvidenceRevision(t, ctx, db, source, "release", key)
			if winner <= observed || base != observed {
				t.Fatalf("winner revision/base %d/%d did not advance from %d", winner, base, observed)
			}
			if _, err := db.ExecContext(ctx, loserSQL, loserArgs...); err != nil {
				t.Fatal(err)
			}
			if rev, base := readEvidenceRevision(t, ctx, db, source, "release", key); rev <= winner || base != winner {
				t.Fatalf("retry revision/base %d/%d did not advance from %d", rev, base, winner)
			}
		})
	}
}
