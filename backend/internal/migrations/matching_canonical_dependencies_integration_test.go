//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingCanonicalDependenciesMigrationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	if err := migrations.Apply(ctx, db); err != nil {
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
			 provider_source_id,provider_id,provider_configuration_identity,result_kind,provider_fences)
			VALUES (?,'rev','group','groups',0,'policy',?,?,'config','provider_fenced','{}')`, []any{group, source, provider}},
		{`INSERT INTO incoming_match_evaluation
			(group_id,evaluation_revision,group_revision,groups_revision,grouping_epoch,policy_version,
			 provider_source_id,provider_id,provider_configuration_identity,result_kind,provider_fences)
			VALUES (?,'rev','group','groups',0,'policy',?,?,'config','provider_fenced','{}')`, []any{otherGroup, source, provider}},
	} {
		if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	// LIKE copies the actual CHECKs without requiring unrelated run and operation
	// fixtures; foreign keys are intentionally not copied.
	if _, err := db.ExecContext(ctx, `CREATE TABLE receipt_shape_test
		(LIKE matching_provider_dependency INCLUDING DEFAULTS INCLUDING CONSTRAINTS)`); err != nil {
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
	var defaultState bool
	if err := db.NewRaw(`SELECT canonical_dependencies IS NULL AND NOT canonical_review_stale
		FROM incoming_match_evaluation WHERE group_id=?`, group).Scan(ctx, &defaultState); err != nil || !defaultState {
		t.Fatalf("evaluation default canonical state = %v, %v", defaultState, err)
	}
	var pgErr *pgconn.PgError
	if _, err := db.ExecContext(ctx, `UPDATE incoming_match_evaluation SET result_kind=DEFAULT WHERE group_id=?`, group); !errors.As(err, &pgErr) || pgErr.Code != "23502" || pgErr.ColumnName != "result_kind" {
		t.Fatalf("expected an explicit result_kind to be required, got %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_match_evaluation SET result_kind='legacy' WHERE group_id=?`, group); !errors.As(err, &pgErr) || pgErr.ConstraintName != "incoming_match_evaluation_result_kind_check" {
		t.Fatalf("expected the obsolete result kind to be rejected, got %v", err)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_match_canonical_dependency`).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("initial reverse dependencies = %d, %v", count, err)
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
	if _, err := db.ExecContext(ctx, `DELETE FROM incoming_match_evaluation WHERE group_id=?`, group); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM incoming_match_canonical_dependency WHERE group_id=?`, otherGroup).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("other group's keyed dependency after cascade = %d, %v", count, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM incoming_match_canonical_dependency WHERE group_id=?`, group).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("deleted group's dependency after cascade = %d, %v", count, err)
	}
}

func TestMatchingCanonicalAuthorityRollbackGuardPostgreSQL(t *testing.T) {
	for _, tc := range []struct {
		name  string
		table string
		sql   string
	}{
		{"canonical dependency", "incoming_match_canonical_dependency", `INSERT INTO incoming_match_canonical_dependency
			(group_id,evaluation_revision,provider_source_id,configuration_identity,entity_kind,provider_key,observed_revision)
			VALUES (?,'rev',gen_random_uuid(),'config','artist','11111111-1111-1111-1111-111111111111',1)`},
		{"canonical evaluation", "incoming_match_evaluation", `INSERT INTO incoming_match_evaluation
			(group_id,evaluation_revision,group_revision,groups_revision,grouping_epoch,policy_version,provider_source_id,
			 provider_id,provider_configuration_identity,result_kind,provider_fences,canonical_dependencies)
			VALUES (?,'rev','group','groups',0,'policy',gen_random_uuid(),gen_random_uuid(),'config','provider_fenced','{}','{}')`},
		{"stale evaluation", "incoming_match_evaluation", `INSERT INTO incoming_match_evaluation
			(group_id,evaluation_revision,group_revision,groups_revision,grouping_epoch,policy_version,provider_source_id,
			 provider_id,provider_configuration_identity,result_kind,provider_fences,canonical_review_stale)
			VALUES (?,'rev','group','groups',0,'policy',gen_random_uuid(),gen_random_uuid(),'config','provider_fenced','{}',true)`},
		{"provider dependency", "matching_provider_dependency", `INSERT INTO matching_provider_dependency
			(parent_run_id,request_id,cache_key,accepted_artist_response)
			VALUES (?,gen_random_uuid(),'key','{"kind":"provider_artist_lookup","cache_key":"key","payload":{}}')`},
		{"artist phase", "matching_acquisition_phase", `INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
			VALUES (?,1,'artist_release_headers','{}','{"canonical_mode":"canonical_artist_v1"}','[]')`},
		{"fallback phase", "matching_acquisition_phase", `INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
			VALUES (?,1,'release_hydration','{"canonical_mode":"canonical_fallback_v1"}','{}','[]')`},
		{"current artist result", "incoming_match_evaluation", `INSERT INTO incoming_match_evaluation
			(group_id,evaluation_revision,group_revision,groups_revision,grouping_epoch,policy_version,provider_source_id,
			 provider_id,provider_configuration_identity,target_run_id,fence_version,result_kind,calc_order,current_artist_input)
			VALUES (?,'rev','group','groups',0,'policy',gen_random_uuid(),gen_random_uuid(),'config',
			 gen_random_uuid(),3,'artist_current_v1',1,jsonb_build_object('active_group_revision','group',
			 'target_sha256',repeat('0',64),'effective_graph_sha256',repeat('1',64),'release_ids','[]'::jsonb))`},
		{"current fallback stage", "matching_fallback_stage_fact", `INSERT INTO matching_fallback_stage_fact(run_id,stage_index,fact)
			VALUES (?,0,'{}')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.Open(t)
			if err := migrations.Apply(ctx, db); err != nil {
				t.Fatal(err)
			}
			run := uuid.New()
			// Isolate the authority row; bypass foreign keys only for fixture setup.
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, tc.sql, run)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), tc.table+" contains data") {
				t.Fatalf("rollback retained %s: %v", tc.name, err)
			}
			var retained int
			if err := db.NewRaw(`SELECT count(*) FROM `+tc.table).Scan(ctx, &retained); err != nil || retained != 1 {
				t.Fatalf("retained %s rows = %d, %v", tc.table, retained, err)
			}
			var intact bool
			if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM bun_migrations WHERE name=?)
				AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='public'
					AND table_name='incoming_match_evaluation' AND column_name='canonical_dependencies')`,
				initialSchemaMigration).Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("rollback was not atomic: intact=%v err=%v", intact, err)
			}
		})
	}
}
