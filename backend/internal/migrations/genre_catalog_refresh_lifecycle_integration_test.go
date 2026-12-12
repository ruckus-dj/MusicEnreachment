//go:build integration

package migrations_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestGenreCatalogRefreshLifecycleUpgradeAndRollback(t *testing.T) {
	const operation = "70b0c1a8-19b0-41fb-8d16-ef1525d6e5f4"
	const token = "b32ca925-a8ea-409f-8045-fe4f2ee32608"

	for _, tt := range []struct {
		name           string
		status         string
		request        string
		jobID          *int64
		operationID    *string
		token          *string
		pinnedIdentity *string
		startIdentity  *string
	}{
		{
			name: "idle", status: "idle", request: `{"status":"idle"}`,
		},
		{
			name: "queued ordinary", status: "queued",
			request: fmt.Sprintf(`{"status":"queued","job_id":17,"operation_id":%q,"token":%q}`, operation, token),
			jobID:   new(int64(17)), operationID: new(operation), token: new(token),
		},
		{
			name: "running setup", status: "running",
			request: fmt.Sprintf(`{"status":"running","job_id":17,"operation_id":%q,"token":%q,"configuration_identity":"setup-config","started_identity":"started-config"}`, operation, token),
			jobID:   new(int64(17)), operationID: new(operation), token: new(token),
			pinnedIdentity: new("setup-config"), startIdentity: new("started-config"),
		},
		{
			name: "finished with retained fence", status: "finished",
			request: fmt.Sprintf(`{"status":"finished","job_id":17,"operation_id":%q,"token":%q,"started_identity":"started-config"}`, operation, token),
			jobID:   new(int64(17)), operationID: new(operation), token: new(token), startIdentity: new("started-config"),
		},
		{
			name: "finished historical evidence", status: "finished", request: `{"status":"finished"}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.Open(t)
			applyMigrationsThrough(t, db, ordinaryPublicationInstallMigration)
			if _, err := db.ExecContext(ctx, `UPDATE genre_catalog SET refresh_request=?::jsonb,
				items='["retained"]'::jsonb, updated_at='2026-12-10', last_attempt_at='2026-12-11',
				last_error='previous attempt failed', configuration_identity='previous-config',
				published_configuration_identity='published-config', refresh_due_at='2026-12-17'`, tt.request); err != nil {
				t.Fatalf("seed legacy catalog: %v", err)
			}
			applyMigrationsThrough(t, db, genreCatalogRefreshLifecycleMigration)
			if columnExists(t, db, "genre_catalog", "refresh_request") {
				t.Fatal("legacy refresh request still exists after upgrade")
			}
			var intact bool
			if err := db.NewRaw(`SELECT refresh_status=?
				AND refresh_job_id IS NOT DISTINCT FROM ?::bigint
				AND refresh_operation_id IS NOT DISTINCT FROM ?::uuid
				AND refresh_token IS NOT DISTINCT FROM ?::text
				AND refresh_configuration_identity IS NOT DISTINCT FROM ?::text
				AND refresh_started_identity IS NOT DISTINCT FROM ?::text
				AND items='["retained"]'::jsonb AND updated_at='2026-12-10' AND last_attempt_at='2026-12-11'
				AND last_error='previous attempt failed' AND configuration_identity='previous-config'
				AND published_configuration_identity='published-config' AND refresh_due_at='2026-12-17'
				FROM genre_catalog WHERE singleton`, tt.status, tt.jobID, tt.operationID, tt.token, tt.pinnedIdentity, tt.startIdentity).
				Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("lifecycle and retained catalog survived upgrade = %t, %v", intact, err)
			}
			for query, constraint := range map[string]string{
				`UPDATE genre_catalog SET refresh_status='unknown'`:                     "genre_catalog_refresh_status_check",
				`UPDATE genre_catalog SET refresh_status='running', refresh_token=NULL`: "genre_catalog_refresh_delivery_check",
			} {
				if _, err := db.ExecContext(ctx, query); err == nil || !strings.Contains(err.Error(), constraint) {
					t.Fatalf("%s error = %v, want %s violation", query, err, constraint)
				}
			}
			group, err := migrations.RollbackLastGroup(ctx, db)
			if err != nil {
				t.Fatalf("roll back refresh lifecycle: %v", err)
			}
			assertMigrationGroup(t, group, []string{genreCatalogRefreshLifecycleMigration}, "rolled back refresh lifecycle")
			if columnExists(t, db, "genre_catalog", "refresh_status") {
				t.Fatal("relational refresh status still exists after rollback")
			}
			if err := db.NewRaw(`SELECT refresh_request=?::jsonb FROM genre_catalog WHERE singleton`, tt.request).
				Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("legacy refresh request round-tripped = %t, %v", intact, err)
			}
		})
	}
}
