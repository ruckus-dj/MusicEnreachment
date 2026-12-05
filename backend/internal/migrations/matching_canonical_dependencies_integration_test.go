//go:build integration

package migrations_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun/migrate"
)

func TestMatchingCanonicalDependenciesMigrationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	prior := migrate.NewMigrations()
	for _, migration := range loadMigrations(t).Sorted() {
		if migration.Name < matchingCanonicalDependenciesMigration {
			prior.Add(migration)
		}
	}
	migrator := migrate.NewMigrator(db, prior, migrate.WithMarkAppliedOnSuccess(true))
	if err := migrator.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	provider, source, group, otherGroup := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO provider(id,code) VALUES (?, 'canonical-test')`, []any{provider}},
		{`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
			VALUES (?,?,'canonical-test','https://example.test','config')`, []any{source, provider}},
		{`INSERT INTO incoming_match_evaluation
			(group_id,evaluation_revision,group_revision,groups_revision,grouping_epoch,policy_version,
			 provider_source_id,provider_id,provider_configuration_identity,provider_fences)
			VALUES (?,'rev','group','groups',0,'policy',?,?,'config','{}')`, []any{group, source, provider}},
		{`INSERT INTO incoming_match_evaluation
			(group_id,evaluation_revision,group_revision,groups_revision,grouping_epoch,policy_version,
			 provider_source_id,provider_id,provider_configuration_identity,provider_fences)
			VALUES (?,'rev','group','groups',0,'policy',?,?,'config','{}')`, []any{otherGroup, source, provider}},
	} {
		if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrations.Apply(ctx, db); err != nil {
		var pgerr *pgconn.PgError
		if errors.As(err, &pgerr) {
			t.Logf("postgres error: %#v", pgerr)
		}
		t.Fatal(err)
	}
	// LIKE copies the actual CHECKs without requiring unrelated run and operation
	// fixtures; foreign keys are intentionally not copied.
	if _, err := db.ExecContext(ctx, `CREATE TABLE receipt_shape_test
		(LIKE matching_provider_dependency INCLUDING CONSTRAINTS)`); err != nil {
		t.Fatal(err)
	}
	releaseID := "11111111-1111-1111-1111-111111111111"
	key := "release-lookup:" + releaseID
	header := fmt.Sprintf(`{"kind":"provider_release_lookup","cache_key":%q,"role":"canonical_header",
		"canonical":{"schema_version":1,"scope":{"provider_source_id":%q,"configuration_identity":"config"},
		"entities":[{"kind":"release","mbid":%q,"content_revision":1}],"discographies":[]}}`, key, source.String(), releaseID)
	checkReceipt := func(name, receipt string, valid bool) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO receipt_shape_test
			(parent_run_id,request_id,cache_key,accepted_artist_response) VALUES (?,?,?,?::jsonb)`,
			uuid.New(), uuid.New(), key, receipt)
		if (err == nil) != valid {
			t.Errorf("%s: valid=%t, error=%v", name, valid, err)
		} else if err != nil {
			var pgerr *pgconn.PgError
			if !errors.As(err, &pgerr) || pgerr.Code != "23514" {
				t.Errorf("%s: expected check violation, got %v", name, err)
			}
		}
	}
	checkReceipt("compact", header, true)
	checkReceipt("null projection", strings.Replace(header, `"canonical":`, `"projection":null,"canonical":`, 1), true)
	for _, tc := range []struct{ name, old, replacement string }{
		{"missing schema", `"schema_version":1,`, ""},
		{"wrong schema", `"schema_version":1`, `"schema_version":2`},
		{"fractional schema", `"schema_version":1`, `"schema_version":1.0`},
		{"missing scope", `"scope":`, `"missing":`},
		{"scalar scope", `"scope":{`, `"scope":"invalid","discarded":{`},
		{"nil source", source.String(), "00000000-0000-0000-0000-000000000000"},
		{"empty identity", `"configuration_identity":"config"`, `"configuration_identity":""`},
		{"wrong key", key, "release-lookup:22222222-2222-2222-2222-222222222222"},
		{"missing reference", `"entities":[`, `"missing":[`},
		{"scalar reference", `"entities":[{`, `"entities":["invalid", {`},
		{"wrong reference", `"kind":"release"`, `"kind":"artist"`},
		{"absent reference", `"content_revision":1`, `"content_revision":1,"absent":true`},
		{"zero revision", `"content_revision":1`, `"content_revision":0`},
		{"missing revision", `"content_revision":1`, `"other":1`},
		{"extra discography", `"discographies":[]`, `"discographies":[{}]`},
		{"raw payload", `"canonical":`, `"payload":{},"canonical":`},
		{"null payload", `"canonical":`, `"payload":null,"canonical":`},
		{"case alias payload", `"canonical":`, `"Payload":{},"canonical":`},
		{"case alias schema", `"schema_version":1`, `"schema_version":1,"Schema_Version":2`},
		{"unknown scope field", `"scope":{`, `"scope":{"unexpected":1,`},
		{"case alias entity", `"content_revision":1`, `"content_revision":1,"Absent":true`},
		{"projection", `"canonical":`, `"projection":{},"canonical":`},
		{"wrong kind", `"kind":"provider_release_lookup"`, `"kind":"provider_artist_lookup"`},
		{"missing role", `"role":"canonical_header",`, ""},
	} {
		checkReceipt(tc.name, strings.Replace(header, tc.old, tc.replacement, 1), false)
	}
	checkReceipt("legacy search", fmt.Sprintf(`{"kind":"provider_artist_search","cache_key":%q,"payload":{}}`, key), true)
	checkReceipt("artist lookup", fmt.Sprintf(`{"kind":"provider_artist_lookup","cache_key":%q,"payload":{}}`, key), true)
	checkReceipt("full release", fmt.Sprintf(`{"kind":"provider_release_lookup","cache_key":%q,"payload":{},"projection":{"Source":{},"Releases":[],"Responses":{}}}`, key), true)
	var legacy bool
	if err := db.NewRaw(`SELECT canonical_dependencies IS NULL AND NOT canonical_review_stale
		FROM incoming_match_evaluation WHERE group_id=?`, group).Scan(ctx, &legacy); err != nil || !legacy {
		t.Fatalf("legacy evaluation has no backfilled dependencies = %v, %v", legacy, err)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_match_canonical_dependency`).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("backfilled reverse dependencies = %d, %v", count, err)
	}
	for _, id := range []uuid.UUID{group, otherGroup} {
		if _, err := db.ExecContext(ctx, `INSERT INTO incoming_match_canonical_dependency
			(group_id,evaluation_revision,provider_source_id,configuration_identity,entity_kind,provider_key,observed_revision)
			VALUES (?,'rev',?,'config','artist','11111111-1111-1111-1111-111111111111',NULL)`, id, source); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		kind     string
		observed any
	}{{"recording", nil}, {"artist", int64(1)}, {"release", int64(1)}, {"artist_discography", int64(1)}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO incoming_match_canonical_dependency
			(group_id,evaluation_revision,provider_source_id,configuration_identity,entity_kind,provider_key,observed_revision)
			VALUES (?,'rev',?,'config',?,?,?)`, group, source, row.kind, uuid.NewString(), row.observed); err != nil {
			t.Fatalf("valid %s dependency: %v", row.kind, err)
		}
	}
	for _, tc := range []struct {
		name, revision, kind, key string
		observed                  any
	}{
		{"wrong evaluation revision", "wrong", "artist", uuid.NewString(), int64(1)},
		{"non-uuid key", "rev", "artist", "artist-key", int64(1)},
		{"nil uuid", "rev", "artist", uuid.Nil.String(), int64(1)},
		{"zero revision", "rev", "artist", uuid.NewString(), int64(0)},
		{"negative revision", "rev", "recording", uuid.NewString(), int64(-1)},
		{"absent release", "rev", "release", uuid.NewString(), nil},
		{"absent discography", "rev", "artist_discography", uuid.NewString(), nil},
	} {
		_, err := db.ExecContext(ctx, `INSERT INTO incoming_match_canonical_dependency
			(group_id,evaluation_revision,provider_source_id,configuration_identity,entity_kind,provider_key,observed_revision)
			VALUES (?,?,?,'config',?,?,?)`, group, tc.revision, source, tc.kind, tc.key, tc.observed)
		if err == nil {
			t.Errorf("%s unexpectedly accepted", tc.name)
		}
	}
	refuses := func() {
		t.Helper()
		if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard matching canonical dependency authority") {
			t.Fatalf("rollback with canonical authority = %v", err)
		}
	}
	refuses()
	if _, err := db.ExecContext(ctx, `DELETE FROM incoming_match_evaluation WHERE group_id=?`, group); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM incoming_match_canonical_dependency WHERE group_id=?`, otherGroup).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("other group's keyed dependency after cascade = %d, %v", count, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM incoming_match_canonical_dependency WHERE group_id=?`, group).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("deleted group's dependency after cascade = %d, %v", count, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM incoming_match_canonical_dependency`); err != nil {
		t.Fatal(err)
	}
	for _, update := range []string{
		`UPDATE incoming_match_evaluation SET canonical_dependencies='{}'`,
		`UPDATE incoming_match_evaluation SET canonical_dependencies=NULL, canonical_review_stale=true`,
	} {
		if _, err := db.ExecContext(ctx, update); err != nil {
			t.Fatal(err)
		}
		refuses()
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_match_evaluation SET canonical_review_stale=false`); err != nil {
		t.Fatal(err)
	}
	parent, child := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
		VALUES (?,'matching_evaluation_v1','queued','queued','{}'),
		       (?,'matching_evaluation_v1','queued','queued','{}')`, parent, child); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_run
		(id,operation_id,plan_admission_key,plan_digest,immutable_plan,grouping_revision,grouping_epoch,
		 provider_source_id,provider_configuration_identity,policy_version,state)
		VALUES (?,?,'receipt-test',decode(repeat('00',32),'hex'),'{}',0,0,?,'config','policy','queued')`,
		parent, parent, source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_provider_dependency
		(parent_run_id,request_id,cache_key,accepted_artist_response) VALUES (?,?,?,?::jsonb)`,
		parent, child, key, header); err != nil {
		t.Fatal(err)
	}
	refuses()
	if _, err := db.ExecContext(ctx, `DELETE FROM matching_provider_dependency WHERE parent_run_id=?`, parent); err != nil {
		t.Fatal(err)
	}
	rolledBack, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("rollback empty canonical authority: %v", err)
	}
	assertMigrationGroup(t, rolledBack, []string{matchingCanonicalDependenciesMigration, musicBrainzEnrichmentMigration, musicBrainzTTLCooldownMigration}, "rolled back canonical dependencies")
	if _, err := db.ExecContext(ctx, `DROP TABLE receipt_shape_test`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE receipt_shape_test
		(LIKE matching_provider_dependency INCLUDING CONSTRAINTS)`); err != nil {
		t.Fatal(err)
	}
	checkReceipt("compact after rollback", header, false)
	checkReceipt("artist lookup after rollback", fmt.Sprintf(`{"kind":"provider_artist_lookup","cache_key":%q,"payload":{}}`, key), true)
}

func TestMatchingCanonicalAuthorityRollbackGuardPostgreSQL(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"artist phase", `INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
			VALUES (?,1,'artist_release_headers','{}','{"canonical_mode":"canonical_artist_v1"}','[]')`},
		{"fallback phase", `INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
			VALUES (?,1,'release_hydration','{"canonical_mode":"canonical_fallback_v1"}','{}','[]')`},
		{"acquisition seal", `INSERT INTO matching_acquisition_seal
			(run_id,acquisition_revision,input,input_digest,catalog_digest,river_job_id,operation_attempt)
			VALUES (?,1,'{"canonical_dependencies":{}}',decode(repeat('00',32),'hex'),decode(repeat('00',32),'hex'),1,1)`},
		{"calculation", `INSERT INTO matching_fallback_calculation_receipt
			(run_id,acquisition_revision,stage_index,schema_version,input_digest,context,layout_decision,decision_digest)
			VALUES (?,1,0,1,decode(repeat('00',32),'hex'),'{"CanonicalData":{}}',
			'{"schema_version":1,"policy_version":"matching-layout-v1","pair_threshold":"1","status":"none"}',
			decode(repeat('00',32),'hex'))`},
		{"authority seal", `INSERT INTO matching_fallback_authority_seal(run_id,wait_revision,schema_version,authority,authority_digest)
			VALUES (?,1,1,'{"canonical_dependencies":{}}',decode(repeat('00',32),'hex'))`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.Open(t)
			prior := migrate.NewMigrations()
			for _, migration := range loadMigrations(t).Sorted() {
				if migration.Name < matchingCanonicalDependenciesMigration {
					prior.Add(migration)
				}
			}
			migrator := migrate.NewMigrator(db, prior, migrate.WithMarkAppliedOnSuccess(true))
			if err := migrator.Init(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := migrator.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			if err := migrations.Apply(ctx, db); err != nil {
				t.Fatal(err)
			}
			provider, source, run := uuid.New(), uuid.New(), uuid.New()
			for _, stmt := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO provider(id,code) VALUES (?,'guard-test')`, []any{provider}},
				{`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
					VALUES (?,?,'guard-test','https://example.test','config')`, []any{source, provider}},
				{`INSERT INTO operation(id,kind,state,stage,input_snapshot)
					VALUES (?,'matching_evaluation_v1','queued','queued','{}')`, []any{run}},
				{`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
					grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state)
					VALUES (?,?,'test',decode(repeat('00',32),'hex'),'{}',0,0,?,'config','policy','queued')`, []any{run, run, source}},
				{`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase)
					VALUES (?,1,'{}',decode(repeat('00',32),'hex'),'test')`, []any{run}},
			} {
				if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "calculation" {
				if _, err := db.ExecContext(ctx, `INSERT INTO matching_acquisition_phase
					(run_id,revision,phase,input,output,response_provenance) VALUES (?,1,'test','{}','{}','[]')`, run); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, tc.sql, run); err != nil {
				t.Fatal(err)
			}
			if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard matching canonical dependency authority") {
				t.Fatalf("rollback retained %s: %v", tc.name, err)
			}
			var intact bool
			if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM bun_migrations WHERE name=?)
				AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='public'
					AND table_name='incoming_match_evaluation' AND column_name='canonical_dependencies')`,
				matchingCanonicalDependenciesMigration).Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("rollback was not atomic: intact=%v err=%v", intact, err)
			}
		})
	}
}
