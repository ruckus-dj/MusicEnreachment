//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

func TestMandatoryArtistSearchBudgetOwnsOnlyFrozenInitialRequestPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	ctx := run.ctx

	foreign := *run.operation
	foreign.ID, foreign.RiverJobID = uuid.New(), nil
	if err := run.repository.CreateOperationAndEnqueue(ctx, &foreign, run.client,
		service.ProviderFetchOperationArgs{OperationID: foreign.ID}, nil); err != nil {
		t.Fatal(err)
	}
	epoch, claimed, err := run.repository.ClaimProviderOperationDelivery(ctx, foreign.ID, 1, *foreign.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim same-key interactive operation: %v, %v", claimed, err)
	}
	fence := persistence.ProviderDeliveryFence{OperationID: foreign.ID, Attempt: 1, RiverJobID: *foreign.RiverJobID, ExecutionEpoch: epoch}
	assertUnrelated := func() {
		t.Helper()
		if got, err := run.cache.ReadMandatoryArtistSearchBudget(ctx, fence); got != nil || err != nil {
			t.Fatalf("read same-key interactive budget: %+v, %v", got, err)
		}
		if got, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); got != 0 || !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
			t.Fatalf("reserve same-key interactive budget: %d, %v", got, err)
		}
		if got, err := run.cache.DeferMandatoryArtistSearch(ctx, fence, 0, time.Now().Add(time.Hour)); got || err != nil {
			t.Fatalf("defer same-key interactive budget: %v, %v", got, err)
		}
	}
	assertUnrelated()
	// Even a same-key pending dependency cannot replace the frozen request ID.
	run.exec(t, `INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`,
		run.admission.OriginalRunID, foreign.ID, *foreign.ProviderCacheKey)
	assertUnrelated()
	assertMandatoryArtistSearchBudget(t, run, run.fence, 0, nil)
}

func TestMandatoryArtistSearchBudgetFencesCurrentAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	ctx := run.ctx
	assertRefused := func(fence persistence.ProviderDeliveryFence, want error) {
		t.Helper()
		if got, err := run.cache.ReadMandatoryArtistSearchBudget(ctx, fence); got != nil || !errors.Is(err, want) {
			t.Fatalf("read refused delivery: %+v, %v; want %v", got, err, want)
		}
		if got, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); got != 0 || !errors.Is(err, want) {
			t.Fatalf("reserve refused delivery: %d, %v; want %v", got, err, want)
		}
		if got, err := run.cache.DeferMandatoryArtistSearch(ctx, fence, 0, time.Now().Add(time.Hour)); got || !errors.Is(err, want) {
			t.Fatalf("defer refused delivery: %v, %v; want %v", got, err, want)
		}
	}
	stale := run.fence
	stale.ExecutionEpoch++
	assertRefused(stale, persistence.ErrMandatoryArtistSearchStale)
	stale = run.fence
	stale.Attempt++
	assertRefused(stale, persistence.ErrMandatoryArtistSearchStale)
	stale = run.fence
	stale.RiverJobID++
	assertRefused(stale, persistence.ErrMandatoryArtistSearchStale)

	run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, run.operation.ID)
	assertRefused(run.fence, persistence.ErrMandatoryArtistSearchExpired)
	run.fence = run.claim(t, run.fence.RiverJobID)

	run.exec(t, `UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, uuid.NewString())
	assertRefused(run.fence, persistence.ErrMandatoryArtistSearchStale)
	run.exec(t, `UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, *run.operation.ProviderConfigurationIdentity)
	run.exec(t, `UPDATE provider_source SET endpoint='https://other.invalid' WHERE id=?`, *run.operation.ProviderSourceID)
	assertRefused(run.fence, persistence.ErrMandatoryArtistSearchStale)
	run.exec(t, `UPDATE provider_source SET endpoint=? WHERE id=?`, run.operation.ProviderEndpoint, *run.operation.ProviderSourceID)
	assertMandatoryArtistSearchBudget(t, run, run.fence, 0, nil)

	run.exec(t, `UPDATE operation SET input_snapshot=input_snapshot || '{"limit":9}' WHERE id=?`, run.operation.ID)
	assertRefused(run.fence, persistence.ErrMandatoryArtistSearchStale)
	run.exec(t, `UPDATE operation SET input_snapshot=?::jsonb WHERE id=?`, string(run.operation.InputSnapshot), run.operation.ID)
	run.exec(t, `UPDATE matching_provider_dependency SET terminal_outcome='failed',settled_at=now() WHERE request_id=?`, run.operation.ID)
	assertRefused(run.fence, persistence.ErrMandatoryArtistSearchStale)
	run.exec(t, `DELETE FROM matching_provider_dependency WHERE request_id=?`, run.operation.ID)
	assertRefused(run.fence, persistence.ErrMandatoryArtistSearchStale)
}

func TestMandatoryArtistSearchBudgetRetainsCountAndDeadlinePostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	ctx := run.ctx
	fence := run.fence
	future := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)

	// Shared provider cooldown can defer even the first, uncharged delivery.
	assertDefer := func(fence persistence.ProviderDeliveryFence, count int, retryAt time.Time) {
		t.Helper()
		if released, err := run.cache.DeferMandatoryArtistSearch(ctx, fence, count, retryAt); !released || err != nil {
			t.Fatalf("defer %d at %v: %v, %v", count, retryAt, released, err)
		}
	}
	assertDefer(fence, 0, future)
	newFence := run.claim(t, fence.RiverJobID)
	if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
		t.Fatalf("released epoch can still reserve: %v", err)
	}
	fence = newFence
	assertMandatoryArtistSearchBudget(t, run, fence, 0, &future)
	if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); !errors.Is(err, persistence.ErrMandatoryArtistSearchTooEarly) {
		t.Fatalf("early epoch can reserve: %v", err)
	}
	// A shorter defer cannot bring the persisted deadline forward.
	assertDefer(fence, 0, future.Add(-time.Minute))
	fence = run.claim(t, fence.RiverJobID)
	assertMandatoryArtistSearchBudget(t, run, fence, 0, &future)

	past := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	run.exec(t, `UPDATE operation SET mandatory_artist_search_retry_at=? WHERE id=?`, past, fence.OperationID)
	if got, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); got != 1 || err != nil {
		t.Fatalf("reserve initial dispatch: %d, %v", got, err)
	}
	if got, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); got != 0 || !errors.Is(err, persistence.ErrMandatoryArtistSearchAlreadyReserved) {
		t.Fatalf("duplicate reservation in the same epoch: %d, %v", got, err)
	}
	assertDefer(fence, 1, future)

	// Replace the River delivery without replacing the matching request.
	replacement, err := openScanEnqueueRiver(t, run.db).Insert(ctx, service.ProviderFetchOperationArgs{OperationID: fence.OperationID}, nil)
	if err != nil || replacement.Job.ID == fence.RiverJobID {
		t.Fatalf("insert replacement River delivery: %+v, %v", replacement, err)
	}
	run.exec(t, `UPDATE operation SET river_job_id=? WHERE id=?`, replacement.Job.ID, fence.OperationID)
	fence = run.claim(t, replacement.Job.ID)
	assertMandatoryArtistSearchBudget(t, run, fence, 1, &future)
	if _, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); !errors.Is(err, persistence.ErrMandatoryArtistSearchTooEarly) {
		t.Fatalf("replacement job can reserve early: %v", err)
	}

	run.exec(t, `UPDATE operation SET mandatory_artist_search_retry_at=? WHERE id=?`, past, fence.OperationID)
	for count := 2; count <= persistence.MandatoryArtistSearchMaxAttempts; count++ {
		if count == persistence.MandatoryArtistSearchMaxAttempts {
			// A policy refusal after the final reservation must leave the
			// last attempt available, without refunding either earlier send.
			before, err := run.cache.ReadMandatoryArtistSearchBudget(ctx, fence)
			if err != nil || before == nil {
				t.Fatalf("read pre-dispatch budget: %v", err)
			}
			reserved, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence)
			if err != nil || reserved != count {
				t.Fatalf("reserve before disable: %d, %v", reserved, err)
			}
			if ok, err := run.cache.PauseMusicBrainzDelivery(ctx, fence, before, reserved, past); !ok || err != nil {
				t.Fatalf("pause before dispatch: %t, %v", ok, err)
			}
			fence = run.claim(t, fence.RiverJobID)
			assertMandatoryArtistSearchBudget(t, run, fence, count-1, &past)
			if ok, err := run.cache.PauseMusicBrainzDelivery(ctx, fence, before, reserved, past); ok || err != nil {
				t.Fatalf("old reservation released a new claim: %t, %v", ok, err)
			}
		}
		if got, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); got != count || err != nil {
			t.Fatalf("reserve dispatch %d: %d, %v", count, got, err)
		}
		// Expiring a claim, including after the last charge, must not give
		// the next epoch another attempt or clear the last deadline.
		run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=now()-interval '6 minutes' WHERE id=?`, fence.OperationID)
		fence = run.claim(t, fence.RiverJobID)
		assertMandatoryArtistSearchBudget(t, run, fence, count, &past)
	}
	if got, err := run.cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); got != 0 || !errors.Is(err, persistence.ErrMandatoryArtistSearchExhausted) {
		t.Fatalf("reserve beyond cap: %d, %v", got, err)
	}
	var pending bool
	var deliveries int
	if err := run.db.NewRaw(`SELECT terminal_outcome IS NULL AND settled_at IS NULL
		FROM matching_provider_dependency WHERE request_id=?`, fence.OperationID).Scan(ctx, &pending); err != nil || !pending {
		t.Fatalf("retry changed pending dependency: pending=%v, err=%v", pending, err)
	}
	if err := run.db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`,
		run.admission.OriginalRunID).Scan(ctx, &deliveries); err != nil || deliveries != 1 {
		t.Fatalf("retry woke matching prematurely: deliveries=%d, err=%v", deliveries, err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, run.db); err == nil || !strings.Contains(err.Error(), "cannot roll back application baseline") {
		t.Fatalf("rollback with consumed budget: %v", err)
	}
	assertMandatoryArtistSearchBudget(t, run, fence, persistence.MandatoryArtistSearchMaxAttempts, &past)
	run.exec(t, `DELETE FROM matching_provider_dependency WHERE request_id=?`, fence.OperationID)
	if got, err := run.cache.ReadMandatoryArtistSearchBudget(ctx, fence); got != nil || !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
		t.Fatalf("charged operation with deleted dependency: %+v, %v", got, err)
	}
}

func prepareMandatoryArtistSearchBudget(t *testing.T) pendingAutomaticArtistDelivery {
	t.Helper()
	run := preparePendingAutomaticArtistDelivery(t, func(ctx context.Context, db *bun.DB, fixture *incomingMatchFixture) {
		identity := uuid.NewString()
		if _, err := db.NewRaw(`UPDATE provider_source SET configuration_identity=? WHERE id=?;
			UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`,
			identity, fixture.source, identity).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	})
	run.exec(t, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	return run
}

// The writers and recovery scans need separate committed transactions. Keep
// the source analysis and real admission once per matrix, then restore just
// the search and its River deliveries between sequential cases. Each parent
// owns a private database. The River sequence keeps advancing across retries.
func mandatoryArtistSearchCases(t *testing.T) func(*testing.T) pendingAutomaticArtistDelivery {
	t.Helper()
	run := prepareMandatoryArtistSearchBudget(t)
	run.exec(t, `CREATE TABLE saved_artist_search AS SELECT
		ARRAY(SELECT o FROM operation o WHERE kind IN ('matching_evaluation_v1','provider_artist_search')) AS operations,
		ARRAY(SELECT j FROM river_job j WHERE id IN (?,?)) AS jobs,
		(SELECT max(id) FROM river_job) AS last_job,
		ARRAY(SELECT r FROM matching_run r) AS runs,
		ARRAY(SELECT g FROM incoming_matching_generation g) AS generations,
		ARRAY(SELECT a FROM scan_pipeline_match_admission a) AS admissions,
		ARRAY(SELECT e FROM incoming_matching_reconcile_event e) AS events,
		ARRAY(SELECT t FROM matching_run_target t) AS targets,
		ARRAY(SELECT a FROM matching_acquisition a) AS acquisitions,
		ARRAY(SELECT p FROM matching_acquisition_phase p) AS phases,
		ARRAY(SELECT d FROM matching_delivery d) AS deliveries,
		ARRAY(SELECT d FROM matching_provider_dependency d) AS dependencies,
		ARRAY(SELECT r FROM artist_search_revision r) AS revisions,
		ARRAY(SELECT c FROM provider_response_cache c WHERE provider_source_id=? AND cache_key=?) AS responses`,
		run.jobID, run.fence.RiverJobID, run.source.source, *run.operation.ProviderCacheKey)
	t.Cleanup(func() { run.exec(t, `DROP TABLE saved_artist_search`) })
	first := true
	return func(t *testing.T) pendingAutomaticArtistDelivery {
		t.Helper()
		if !first {
			// Deleting the run cascades to its targets, acquisition, deliveries,
			// dependencies and revision. Restore the generation after the run.
			run.exec(t, `DELETE FROM scan_pipeline_match_admission;
				DELETE FROM incoming_matching_reconcile_event;
				DELETE FROM incoming_matching_generation;
				DELETE FROM matching_run;
				DELETE FROM scan_pipeline_operation_end WHERE operation_id IN (SELECT id FROM operation
					WHERE kind IN ('matching_evaluation_v1','provider_artist_search'));
				DELETE FROM operation WHERE kind IN ('matching_evaluation_v1','provider_artist_search');
				DELETE FROM river_job WHERE id IN (?,?) OR id > (SELECT last_job FROM saved_artist_search);
				DELETE FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?;
				DELETE FROM catalog_policy WHERE code='musicbrainz';
				UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity';
				UPDATE provider_source SET endpoint=? WHERE id=?;
				INSERT INTO river_job OVERRIDING SYSTEM VALUE SELECT j.* FROM saved_artist_search s, unnest(s.jobs) j;
				INSERT INTO operation SELECT o.* FROM saved_artist_search s, unnest(s.operations) o;
				INSERT INTO matching_run SELECT r.* FROM saved_artist_search s, unnest(s.runs) r;
				INSERT INTO incoming_matching_generation SELECT g.* FROM saved_artist_search s, unnest(s.generations) g;
				INSERT INTO scan_pipeline_match_admission SELECT a.* FROM saved_artist_search s, unnest(s.admissions) a;
				INSERT INTO incoming_matching_reconcile_event SELECT e.* FROM saved_artist_search s, unnest(s.events) e;
				INSERT INTO matching_run_target SELECT t.* FROM saved_artist_search s, unnest(s.targets) t;
				INSERT INTO matching_acquisition SELECT a.* FROM saved_artist_search s, unnest(s.acquisitions) a;
				INSERT INTO matching_acquisition_phase SELECT p.* FROM saved_artist_search s, unnest(s.phases) p;
				INSERT INTO matching_delivery SELECT d.* FROM saved_artist_search s, unnest(s.deliveries) d;
				INSERT INTO matching_provider_dependency SELECT d.* FROM saved_artist_search s, unnest(s.dependencies) d;
				INSERT INTO artist_search_revision SELECT r.* FROM saved_artist_search s, unnest(s.revisions) r;
				INSERT INTO provider_response_cache SELECT c.* FROM saved_artist_search s, unnest(s.responses) c`,
				run.jobID, run.fence.RiverJobID, run.source.source, *run.operation.ProviderCacheKey,
				*run.operation.ProviderConfigurationIdentity, run.operation.ProviderEndpoint, run.source.source)
		}
		first = false
		// A case can replace the inserter or attach a query hook.
		delivery := *run.automaticArtistReviewDelivery
		delivery.repository = persistence.NewSetupManagerRepository(run.db)
		delivery.cache = persistence.NewProviderCacheRepository(run.db)
		child := *run.operation
		current := run
		current.automaticArtistReviewDelivery, current.operation = &delivery, &child
		return current
	}
}

func assertMandatoryArtistSearchBudget(t *testing.T, run pendingAutomaticArtistDelivery, fence persistence.ProviderDeliveryFence, count int, retryAt *time.Time) {
	t.Helper()
	got, err := run.cache.ReadMandatoryArtistSearchBudget(run.ctx, fence)
	if err != nil || got == nil || got.Attempts != count ||
		(got.RetryAt == nil) != (retryAt == nil) || (retryAt != nil && !got.RetryAt.Equal(*retryAt)) {
		t.Fatalf("read durable budget: %+v, %v; want %d at %v", got, err, count, retryAt)
	}
}

func (run pendingAutomaticArtistDelivery) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := run.db.NewRaw(query, args...).Exec(run.ctx); err != nil {
		t.Fatal(err)
	}
}

func (run pendingAutomaticArtistDelivery) claim(t *testing.T, jobID int64) persistence.ProviderDeliveryFence {
	t.Helper()
	epoch, claimed, err := run.repository.ClaimProviderOperationDelivery(run.ctx, run.operation.ID, 1, jobID)
	if err != nil || !claimed {
		t.Fatalf("claim provider redelivery: %v, %v", claimed, err)
	}
	return persistence.ProviderDeliveryFence{OperationID: run.operation.ID, Attempt: 1, RiverJobID: jobID, ExecutionEpoch: epoch}
}
