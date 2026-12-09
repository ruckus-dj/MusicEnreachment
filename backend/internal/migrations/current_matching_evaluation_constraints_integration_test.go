//go:build integration

package migrations_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCurrentMatchingEvaluationConstraintsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	if _, err := db.ExecContext(ctx, `CREATE TABLE current_result_shape
		(LIKE incoming_match_evaluation INCLUDING DEFAULTS INCLUDING CONSTRAINTS)`); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	artist := `{"active_group_revision":"group","release_ids":[],"target_sha256":"` + digest + `",
		"effective_graph_sha256":"` + digest + `"}`
	fallback := `{"active_group_revision":"group","scored_stages":[],"selected_stage_index":null,"target_sha256":"` + digest + `",
		"plan_sha256":"` + digest + `","completion":"no_query","terminal_inventory":null}`
	for _, tc := range []struct {
		name, kind, revision string
		order                int
		artist, fallback     any
		valid                bool
	}{
		{name: "artist", kind: "artist_current_v1", revision: "result", order: 1, artist: artist, valid: true},
		{name: "fallback", kind: "fallback_current_v1", revision: "result", order: 1, fallback: fallback, valid: true},
		{name: "wrong kind", kind: "artist_current_v1", revision: "result", order: 1, fallback: fallback},
		{name: "mixed inputs", kind: "fallback_current_v1", revision: "result", order: 1, artist: artist, fallback: fallback},
		{name: "missing revision", kind: "artist_current_v1", order: 1, artist: artist},
		{name: "invalid start order", kind: "fallback_current_v1", revision: "result", fallback: fallback},
		{name: "unproven exhaustion", kind: "fallback_current_v1", revision: "result", order: 1,
			fallback: strings.Replace(fallback, `"no_query"`, `"exhausted"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, `INSERT INTO current_result_shape
				(group_id,group_revision,groups_revision,grouping_epoch,policy_version,provider_source_id,provider_id,
				 provider_configuration_identity,evaluation_revision,target_run_id,fence_version,result_kind,calc_order,
				 current_artist_input,current_fallback_input)
				VALUES (?,'group','groups',0,'policy',?,?,'configuration',?,?,3,?,?,?::jsonb,?::jsonb)`,
				uuid.New(), uuid.New(), uuid.New(), tc.revision, uuid.New(), tc.kind, tc.order, tc.artist, tc.fallback)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.ConstraintName != "incoming_match_evaluation_result_kind_check" {
				t.Fatalf("insert result: got %v, want result-kind constraint violation", err)
			}
		})
	}
}
