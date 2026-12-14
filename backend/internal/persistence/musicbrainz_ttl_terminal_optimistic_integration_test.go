//go:build integration

package persistence_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type ttlRecoveryRaceHook struct {
	change      func(context.Context) error
	changed     bool
	err         error
	lockingRead string
}

func (h *ttlRecoveryRaceHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	q := strings.ToUpper(strings.Join(strings.Fields(event.Query), " "))
	if strings.HasPrefix(q, "SELECT ") && (strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") ||
		strings.Contains(q, "FOR NO KEY UPDATE") || strings.Contains(q, "FOR KEY SHARE")) {
		h.lockingRead = event.Query
	}
	if !h.changed && strings.HasPrefix(q, "UPDATE RIVER_JOB SET METADATA=") {
		h.changed = true
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		h.err = h.change(ctx)
	}
	return ctx
}

func (*ttlRecoveryRaceHook) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestMusicBrainzTTLTerminalRecoveryRejectsChangedRiverStamp(t *testing.T) {
	for _, tc := range []struct {
		name      string
		update    string
		stillDead bool
	}{
		{
			name:      "new finalization of same terminal job",
			update:    `UPDATE river_job SET finalized_at=finalized_at+interval '1 second' WHERE id=?`,
			stillDead: true,
		},
		{
			name:   "terminal job returns to live",
			update: `UPDATE river_job SET state='available', finalized_at=NULL WHERE id=?`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := t.Context()
			cache := persistence.NewProviderCacheRepository(db)
			provider := persistence.Provider{ID: uuid.New(), Code: "musicbrainz"}
			if err := cache.CreateProvider(ctx, &provider); err != nil {
				t.Fatal(err)
			}
			source := persistence.ProviderSource{
				ID: uuid.New(), ProviderID: provider.ID, Namespace: "recovery",
				Endpoint: "https://example.invalid", ConfigurationIdentity: "recovery",
			}
			if err := cache.CreateProviderSource(ctx, &source); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
				VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity); err != nil {
				t.Fatal(err)
			}

			opID := uuid.New()
			var jobID int64
			if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at,finalized_at,metadata)
				VALUES ('provider_fetch_v1',?,jsonb_build_object('operation_id',?::text),
					'discarded',1,now(),now(),'{"other":"preserved"}') RETURNING id`,
				persistence.MusicBrainzFetchQueue, opID.String()).Scan(ctx, &jobID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,
				provider_source_id,provider_configuration_identity,provider_cache_key,river_job_id,provider_execution_epoch)
				VALUES (?,'provider_release_lookup','queued','queued','{"ttl_refresh":true}'::jsonb,?,?,?, ?, 7)`,
				opID, source.ID, source.ConfigurationIdentity, "release-lookup:"+uuid.NewString(), jobID); err != nil {
				t.Fatal(err)
			}

			hook := &ttlRecoveryRaceHook{change: func(ctx context.Context) error {
				// This connection commits between the operation CAS and River CAS.
				_, err := db.ExecContext(ctx, tc.update, jobID)
				return err
			}}
			repo := persistence.NewSetupManagerRepository(db.WithQueryHook(hook))
			ids, err := repo.RecoverTerminalMusicBrainzTTL(ctx, &jobID)
			if err != nil || len(ids) != 0 {
				t.Fatalf("stale recovery: ids=%v err=%v", ids, err)
			}
			if !hook.changed || hook.err != nil || hook.lockingRead != "" {
				t.Fatalf("concurrent change: ran=%v err=%v locking read=%q", hook.changed, hook.err, hook.lockingRead)
			}

			assertOutcome := func(state string, cooldowns int, metadata string) {
				t.Helper()
				op, err := repo.GetOperation(ctx, opID)
				if err != nil || op.State != state {
					t.Fatalf("operation after recovery: %+v, %v; want state=%s", op, err, state)
				}
				var count int
				if err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_ttl_cooldown WHERE provider_source_id=?`,
					source.ID).Scan(ctx, &count); err != nil || count != cooldowns {
					t.Fatalf("cooldowns=%d err=%v, want %d", count, err, cooldowns)
				}
				var matches bool
				if err := db.NewRaw(`SELECT metadata=?::jsonb FROM river_job WHERE id=?`, metadata, jobID).
					Scan(ctx, &matches); err != nil || !matches {
					t.Fatalf("River metadata matches %s: %v, %v", metadata, matches, err)
				}
			}
			assertOutcome("queued", 0, `{"other":"preserved"}`)
			ids, err = repo.RecoverTerminalMusicBrainzTTL(ctx, &jobID)
			if tc.stillDead {
				if err != nil || len(ids) != 1 || ids[0] != opID {
					t.Fatalf("fresh terminal recovery: ids=%v err=%v", ids, err)
				}
				assertOutcome("failed", 1, `{"other":"preserved","melotrove_provider_recovery_epoch":7}`)
			} else {
				if err != nil || len(ids) != 0 {
					t.Fatalf("live delivery recovery: ids=%v err=%v", ids, err)
				}
				assertOutcome("queued", 0, `{"other":"preserved"}`)
			}
		})
	}
}
