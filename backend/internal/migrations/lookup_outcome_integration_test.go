//go:build integration

package migrations_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLookupOutcomeUpgradeAndRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, musicBrainzEvidenceRevisionMigration)
	provider, source := evidenceFixture(t, db)
	old, firstTarget, terminal := uuid.New(), uuid.New(), uuid.New()
	cacheKey := "release-lookup:" + old.String()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(insertEvidenceCache, source, provider, cacheKey)
	exec(`INSERT INTO musicbrainz_lookup_issue
		(provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,observed_at,generation,fetch_order)
		VALUES (?,'config','release',?,'replacement_pending',?,now(),2,2)`, source, old, firstTarget)

	applyMigrationsThrough(t, db, lookupOutcomeMigration)
	assertCache := func(predicate string, args ...any) {
		t.Helper()
		var ok bool
		if err := db.NewRaw(`SELECT `+predicate+` FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
			append(args, source, cacheKey)...).Scan(ctx, &ok); err != nil || !ok {
			t.Fatalf("cache predicate %s = %t, %v", predicate, ok, err)
		}
	}
	assertCache(`accepted_generation=1 AND lookup_issue_generation IS NULL
		AND lookup_issue_status IS NULL AND lookup_issue_replacement IS NULL`)

	updateMarker := `UPDATE provider_response_cache
		SET lookup_issue_generation=?,lookup_issue_status=?,lookup_issue_replacement=?
		WHERE provider_source_id=? AND cache_key=?`
	for _, tt := range []struct {
		name        string
		generation  any
		status      any
		replacement any
	}{
		{"missing generation", nil, "not_found", nil},
		{"missing status", 2, nil, nil},
		{"replacement alone", nil, nil, firstTarget},
		{"zero generation", 0, "not_found", nil},
		{"negative generation", -1, "not_found", nil},
		{"accepted generation", 1, "not_found", nil},
		{"unknown status", 2, "unknown", nil},
		{"not found with replacement", 2, "not_found", firstTarget},
		{"pending without replacement", 2, "replacement_pending", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, updateMarker, tt.generation, tt.status, tt.replacement, source, cacheKey)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "provider_response_cache_lookup_issue_check" {
				t.Fatalf("expected lookup issue check violation, got %v", err)
			}
		})
	}
	reserve := `UPDATE provider_response_cache SET generation=?,fetch_order=? WHERE provider_source_id=? AND cache_key=?`
	exec(reserve, 2, 2, source, cacheKey)
	exec(updateMarker, 2, "replacement_pending", firstTarget, source, cacheKey)

	// Consuming the issue on merge and reserving newer requests do not
	// consume the cache marker.
	exec(`DELETE FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=?`, source, old)
	for generation := 3; generation <= 4; generation++ {
		exec(reserve, generation, generation, source, cacheKey)
	}
	exec(`UPDATE provider_response_cache SET accepted_generation=4 WHERE provider_source_id=? AND cache_key=?`, source, cacheKey)
	assertCache(`accepted_generation=4 AND lookup_issue_generation=2
		AND lookup_issue_status='replacement_pending' AND lookup_issue_replacement=?`, firstTarget)
	exec(reserve, 5, 5, source, cacheKey)
	exec(updateMarker, 5, "not_found", nil, source, cacheKey)
	assertCache(`accepted_generation=4 AND lookup_issue_generation=5
		AND lookup_issue_status='not_found' AND lookup_issue_replacement IS NULL`)

	// Initial lookups can record an issue without ever accepting a payload.
	exec(`INSERT INTO provider_response_cache
		(provider_source_id,provider_id,cache_key,generation,fetch_order,lookup_issue_generation,lookup_issue_status)
		VALUES (?,?,?,1,1,1,'not_found')`, source, provider, "release-lookup:"+uuid.NewString())

	exec(`INSERT INTO musicbrainz_accepted_alias
		(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
		VALUES (?,'release',?,?,?,?,'config',2)`, provider, old, firstTarget, firstTarget, source)
	exec(`UPDATE musicbrainz_accepted_alias SET target_mbid=? WHERE provider_id=? AND old_mbid=?`, terminal, provider, old)
	exec(`UPDATE musicbrainz_accepted_alias SET issue_target_mbid=issue_target_mbid WHERE provider_id=? AND old_mbid=?`, provider, old)
	rewriteIssueTarget := `UPDATE musicbrainz_accepted_alias SET issue_target_mbid=? WHERE provider_id=? AND old_mbid=?`
	_, err := db.ExecContext(ctx, rewriteIssueTarget, terminal, provider, old)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.Message != "a MusicBrainz alias issue target is immutable" {
		t.Fatalf("expected immutable alias issue target violation, got %v", err)
	}
	var preserved bool
	if err := db.NewRaw(`SELECT target_mbid=? AND issue_target_mbid=? FROM musicbrainz_accepted_alias WHERE provider_id=? AND old_mbid=?`,
		terminal, firstTarget, provider, old).Scan(ctx, &preserved); err != nil || !preserved {
		t.Fatalf("retarget preserved original issue target = %t, %v", preserved, err)
	}

	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard retained lookup issue outcomes") {
		t.Fatalf("rollback with retained markers = %v", err)
	}
	assertCache(`lookup_issue_generation=5`)
	exec(`UPDATE provider_response_cache SET lookup_issue_generation=NULL,lookup_issue_status=NULL,lookup_issue_replacement=NULL`)
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{lookupOutcomeMigration}, "rolled back")
	assertCache(`accepted_generation=4`)
	var columns int
	if err := db.NewRaw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name='provider_response_cache'
		AND column_name IN ('lookup_issue_generation','lookup_issue_status','lookup_issue_replacement')`).Scan(ctx, &columns); err != nil || columns != 0 {
		t.Fatalf("lookup marker columns after rollback = %d, %v", columns, err)
	}
	exec(rewriteIssueTarget, terminal, provider, old)
}
