//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReadPositionTagComparisonUsesBoundProviderAndExplicitOverrides(t *testing.T) {
	ctx := context.Background()
	fixture := preparePendingGraphFixture(t)
	db := fixture.f.db
	exec := func(query string, args ...any) {
		t.Helper()
		result, err := db.NewRaw(query, args...).Exec(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed == 0 {
			t.Fatalf("tag comparison fixture mutation changed %d rows: %v", changed, err)
		}
	}
	assertAcceptedRefreshWakesPendingGraph(t, ctx, fixture)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','self-hosted'),('musicbrainz_base_url',?),('musicbrainz_config_identity',?)
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, pendingGraphMusicBrainzWebsite, pendingGraphTestIdentity)
	repo := NewLibraryRepository(db)
	read := func() LibraryTagComparison {
		t.Helper()
		got, err := repo.ReadPositionTagComparison(ctx, fixture.release, fixture.position)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if baseline := read(); baseline.Provider.Name != "MusicBrainz" || baseline.Provider.Status != "saved" ||
		!slices.Equal(baseline.Provider.Tags["ALBUM"], []string{"Refreshed provider release"}) {
		t.Fatalf("read accepted exact MusicBrainz baseline = %+v", baseline)
	}

	native := NewLocalProviderRepository(db,
		local.NewRepository(db), mbprovider.NewRecordingRepository(db, CatalogMusicBrainzSource))
	localPosition := uuid.New()
	seedGroup := func() uuid.UUID {
		id := uuid.New()
		exec(`WITH added AS (INSERT INTO incoming_group(id,revision) VALUES (?,?) RETURNING id)
			INSERT INTO incoming_group_member(group_id,variant_id) SELECT id,uuid_send(id)||uuid_send(id) FROM added`, id, id.String())
		exec(`INSERT INTO incoming_matching_generation(group_id,requested_generation,reconciled_generation) VALUES (?,1,1)`, id)
		return id
	}
	groupID := seedGroup()
	var edition LocalProviderItem
	var releaseID uuid.UUID
	if err := native.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		recordingID, err := native.Save(ctx, tx, LocalProviderItem{Kind: "recording", Title: "Local comparison track"}, true)
		if err != nil {
			return err
		}
		edition = LocalProviderItem{
			Kind: "release", Title: "Local comparison release",
			Tracks: []LocalProviderTrack{{ID: localPosition, RecordingID: recordingID}},
		}
		releaseID, err = native.Save(ctx, tx, edition, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	edition.ID = releaseID
	sourceID := seedGroup()
	assertLocalEditionRegistration(t, native, groupID, sourceID, edition)
	// A release can be deleted between registration and hydration.
	exec(`UPDATE incoming_matching_generation SET pending_local_editions=jsonb_build_object(?::text,?::text)
		WHERE group_id=?`, uuid.NewString(), uuid.NewString(), sourceID)
	batch, err := NewIncomingMatchCandidateRepository(db).ReadLocalEditionChanges(ctx, sourceID, 1, true)
	if err != nil || batch == nil || len(batch.IDs) != 0 {
		t.Fatalf("obsolete release key: %+v, %v", batch, err)
	}
	candidates := NewIncomingMatchCandidateRepository(db)
	unbound, err := candidates.ReadLocalEditionChanges(ctx, groupID, 1, true)
	if err != nil || unbound == nil || !unbound.Unpublishable[releaseID] {
		t.Fatalf("new release without credits: %+v, %v", unbound, err)
	}
	// A correction between read and consumption cannot inherit the old
	// automatic batch until an explicit return. Keep the pending ID intact.
	exec(`UPDATE incoming_group SET manual=true WHERE id=?`, groupID)
	if got, err := candidates.ReadLocalEditionChanges(ctx, groupID, 1, true); err != nil || got != nil {
		t.Fatalf("unreturned Local batch: %+v, %v", got, err)
	}
	if err := native.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		return unbound.consumeTx(ctx, tx, groupID)
	}); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("Local batch consumed after correction: %v", err)
	}
	exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'automatic',2)`, groupID)
	exec(testpostgres.ManualBindingSQL("release", 1), localProviderID, releaseID, fixture.release)
	err = native.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		return unbound.consumeTx(ctx, tx, groupID)
	})
	if !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("binding changed during calculation: %v", err)
	}
	bound, err := candidates.ReadLocalEditionChanges(ctx, groupID, 1, true)
	if err != nil || bound == nil || bound.Unpublishable[releaseID] {
		t.Fatalf("bound edition may reuse library credits: %+v, %v", bound, err)
	}
	exec(testpostgres.BindingSQL("track", `SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`), localProviderID, localPosition, fixture.position)
	exec(`UPDATE release_track SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb,true) WHERE id=?`,
		`{"version":1,"scope":"position","desired":{
			"comment":{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}},
			"key":{"state":"value","value":"D minor","authority":"automatic","provenance":{"kind":"source_metadata","source_field":"KEY"}}
		}}`, fixture.position)
	both := read()
	if both.Provider.Name != "MusicBrainz" || both.Provider.Status != "saved" {
		t.Fatalf("provider with exact MusicBrainz and Local bindings = %+v", both.Provider)
	}
	if cleared := both.Overrides["COMMENT"]; cleared == nil || len(cleared) != 0 {
		t.Fatalf("manual clear = %#v, want explicit empty list", cleared)
	}
	if _, exists := both.Overrides["KEY"]; exists {
		t.Fatalf("automatic metadata exposed as override: %#v", both.Overrides)
	}
	exec(`UPDATE provider_source_entity SET field_evidence=field_evidence-'__tracks'
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source.ID, fixture.releaseKey)
	if unavailable := read(); unavailable.Provider.Name != "MusicBrainz" || unavailable.Provider.Status != "unavailable" ||
		len(unavailable.Provider.Tags) != 0 {
		t.Fatalf("provider after withdrawing accepted MusicBrainz edge = %+v, want unavailable without Local fallback", unavailable.Provider)
	}
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND local_track_id=(SELECT track_id FROM release_track WHERE id=?)`,
		fixture.source.ProviderID, fixture.position)
	if local := read(); local.Provider.Name != "Local" || local.Provider.Status != "saved" ||
		!slices.Equal(local.Provider.Tags["ALBUM"], []string{"Local comparison release"}) {
		t.Fatalf("provider with only an exact Local binding = %+v", local.Provider)
	}
	if _, err := repo.ReadPositionTagComparison(ctx, uuid.New(), fixture.position); !errors.Is(err, ErrLibraryPositionNotFound) {
		t.Fatalf("wrong release for exact position returned %v", err)
	}

	// Use two independent ACKed groups to exercise bounded scheduling and retry.
	assertCatalogSchedule(t, db, exec, seedGroup(), seedGroup(), fixture.source)
}

func assertCatalogSchedule(t *testing.T, db *bun.DB, exec func(string, ...any), first, second uuid.UUID, source ProviderSource) {
	t.Helper()
	ctx := t.Context()
	var now time.Time
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, groupID := range []uuid.UUID{first, second} {
			if err := startCatalogClocksTx(ctx, tx, groupID); err != nil {
				return err
			}
		}
		return tx.NewRaw("SELECT now()").Scan(ctx, &now)
	}); err != nil {
		t.Fatal(err)
	}
	// The lock uses PostgreSQL now(), so age the targets before advancing the scheduler clock.
	exec(`UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton`)
	exec(`UPDATE catalog_search_schedule SET first_seen_at=first_seen_at-
		CASE WHEN group_id=? THEN interval '72 hours' ELSE interval '48 hours' END
		WHERE group_id IN (?,?) AND code='local'`, first, first, second)
	settings := NewSetupManagerRepository(db)
	assertIntervals := func(localHours, mbHours int) {
		t.Helper()
		want := []CatalogSearchInterval{
			{Code: "local", SearchIntervalHours: localHours},
			{Code: "musicbrainz", SearchIntervalHours: mbHours},
		}
		if got, err := settings.ReadCatalogSearchIntervals(ctx); err != nil || !slices.Equal(got, want) {
			t.Fatalf("catalog intervals = %+v, %v, want %+v", got, err, want)
		}
	}
	assertIntervals(720, 720)
	if err := settings.SetCatalogPolicy(ctx, "local", 5, true); err != nil {
		t.Fatal(err)
	}

	cache := NewProviderCacheRepository(db)
	type delivery struct {
		GroupID    uuid.UUID
		DeliveryID uuid.UUID
		RetryAfter time.Time
	}
	schedule := func(at time.Time, want uuid.UUID) delivery {
		t.Helper()
		if err := cache.ScheduleIncomingCatalogSearch(ctx, "local", nil, at); err != nil {
			t.Fatal(err)
		}
		var rows []delivery
		if err := db.NewRaw(`SELECT group_id,delivery_id,retry_after FROM catalog_search_schedule
			WHERE group_id IN (?,?) AND code='local' AND delivery_id IS NOT NULL AND retry_after>?`, first, second, at).Scan(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		if want == uuid.Nil && len(rows) == 0 {
			return delivery{}
		}
		if len(rows) != 1 || rows[0].GroupID != want || rows[0].DeliveryID == uuid.Nil || !rows[0].RetryAfter.After(at) {
			t.Fatalf("Local deliveries at %v = %+v, want group %s", at, rows, want)
		}
		return rows[0]
	}
	schedule(now, uuid.Nil)
	if err := settings.SetCatalogPolicy(ctx, "local", 5, false); err != nil {
		t.Fatal(err)
	}
	// Compare all clock and reservation fields before the next sweep can change them.
	scheduleState := func() string {
		t.Helper()
		var state string
		if err := db.NewRaw(`SELECT jsonb_agg(s ORDER BY group_id,code)::text
			FROM catalog_search_schedule s WHERE group_id IN (?,?)`, first, second).Scan(ctx, &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	before := scheduleState()
	if err := settings.SetCatalogSearchInterval(ctx, "musicbrainz", 48, 96); !errors.Is(err, ErrCatalogSearchIntervalConflict) {
		t.Fatalf("stale write against default: %v", err)
	}
	if err := settings.SetCatalogSearchInterval(ctx, "musicbrainz", 720, 96); err != nil {
		t.Fatal(err)
	}
	if err := settings.SetCatalogSearchInterval(ctx, "musicbrainz", 720, 48); !errors.Is(err, ErrCatalogSearchIntervalConflict) {
		t.Fatalf("stale write after interval change: %v", err)
	}
	if err := settings.SetCatalogSearchInterval(ctx, "local", 720, 24); err != nil {
		t.Fatal(err)
	}
	assertIntervals(24, 96)
	wantPolicies := []CatalogPolicy{
		{Code: "local", Priority: 5, Enabled: false},
		{Code: "musicbrainz", Priority: 10, Enabled: true},
	}
	if got, err := settings.ReadCatalogPolicies(ctx); err != nil || !slices.Equal(got, wantPolicies) {
		t.Fatalf("policies after interval writes = %+v, %v, want %+v", got, err, wantPolicies)
	}
	if after := scheduleState(); after != before {
		t.Fatalf("interval writes changed schedule before sweep: %s -> %s", before, after)
	}
	schedule(now, uuid.Nil)
	if err := settings.SetCatalogPolicy(ctx, "local", 5, true); err != nil {
		t.Fatal(err)
	}
	// Even when Local needs an MB answer before it can commit a new
	// candidate, the pending candidate must not block a full search.
	exec(`UPDATE incoming_matching_generation SET pending_local_editions=jsonb_build_object(?::text,?::text) WHERE group_id=?`,
		uuid.NewString(), uuid.NewString(), first)
	lost := schedule(now, first)
	changes, err := NewIncomingMatchCandidateRepository(db).ReadLocalEditionChanges(ctx, first, 1, true)
	if err != nil || changes == nil || !changes.RefreshMiss || changes.scheduled != lost.DeliveryID {
		t.Fatalf("pending edit hid Local reservation: %+v %v", changes, err)
	}
	if got := schedule(now, first); got.DeliveryID != lost.DeliveryID || !got.RetryAfter.Equal(lost.RetryAfter) {
		t.Fatalf("replaced outstanding Local delivery %+v with %+v", lost, got)
	}
	// Lose the wake-up without acknowledging the search or clearing its reservation.
	exec(`DELETE FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`)
	retryAt := lost.RetryAfter.Add(time.Minute)
	// A broken oldest target must not monopolize every delivery.
	schedule(retryAt, second)
	exec(`UPDATE incoming_matching_generation SET requested_generation=2 WHERE group_id=?`, second)
	retry := schedule(retryAt.Add(16*time.Minute), first)
	if retry.DeliveryID == lost.DeliveryID {
		t.Fatal("lost Local delivery reused its token")
	}
	var pending bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT FROM incoming_matching_reconcile_event
		WHERE reason='current' AND state='pending')`).Scan(ctx, &pending); err != nil || !pending {
		t.Fatalf("pending reconciliation after Local retry = %v, %v", pending, err)
	}
	lock := func(token uuid.UUID) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return lockCatalogSearchTx(ctx, tx, first, 1, "local", token)
		})
	}
	if err := lock(lost.DeliveryID); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("superseded Local delivery: %v", err)
	}
	if err := lock(retry.DeliveryID); err != nil {
		t.Fatalf("current Local delivery: %v", err)
	}
	// A previously issued token cannot override a new manual decision.
	exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, first)
	if err := lock(retry.DeliveryID); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("manual authority accepted an outstanding token: %v", err)
	}
	exec(`UPDATE incoming_group_matching_authority SET mode='automatic',revision=2 WHERE group_id=?`, first)
	exec(`UPDATE incoming_matching_generation SET requested_generation=2,reconciled_generation=2 WHERE group_id=?`, first)
	if err := lock(retry.DeliveryID); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("stale Local generation: %v", err)
	}
	exec(`DELETE FROM incoming_group WHERE id=?`, first)
	var remaining bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT FROM catalog_search_schedule WHERE group_id=?)`, first).Scan(ctx, &remaining); err != nil || remaining {
		t.Fatalf("schedule survived group deletion = %v, %v", remaining, err)
	}
	exec(`UPDATE incoming_matching_generation SET reconciled_generation=2 WHERE group_id=?`, second)
	schedule(retryAt.Add(33*time.Minute), second)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return catalogSearchSucceededTx(ctx, tx, second, "local", nil, nil, uuid.Nil)
	}); err != nil {
		t.Fatal(err)
	}
	schedule(retryAt.Add(time.Hour), uuid.Nil)

	// Use the original first_seen_at to exercise the exact 720h boundary.
	mb := AutomaticFallbackProviderSource{ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity}
	if err := settings.SetCatalogSearchInterval(ctx, "musicbrainz", 96, 720); err != nil {
		t.Fatal(err)
	}
	assertIntervals(24, 720)
	at := now.Add(720 * time.Hour)
	for _, tick := range []time.Time{at.Add(-time.Microsecond), at} {
		if err := cache.ScheduleIncomingCatalogSearch(ctx, "musicbrainz", &mb, tick); err != nil {
			t.Fatal(err)
		}
		var due bool
		if err := db.NewRaw(`SELECT delivery_id IS NOT NULL FROM catalog_search_schedule WHERE group_id=? AND code='musicbrainz'`, second).Scan(ctx, &due); err != nil || due != tick.Equal(at) {
			t.Fatalf("MB due at %v: %v, %v", tick, due, err)
		}
	}
	// Align the eligibility fence with the database clock for admission.
	exec(`UPDATE catalog_search_schedule SET first_seen_at=now()-interval '31 days' WHERE group_id=? AND code='musicbrainz'`, second)
	// The earlier MB token and a later Local search must both reach
	// reconciliation. The Local search also covers the intervening edit.
	exec(`UPDATE catalog_search_schedule SET last_success_at=now()-interval '31 days' WHERE group_id=? AND code='local'`, second)
	exec(`UPDATE incoming_matching_generation SET pending_local_editions=jsonb_build_object(?::text,?::text) WHERE group_id=?`,
		uuid.NewString(), uuid.NewString(), second)
	localReservation := schedule(at.Add(time.Minute), second)
	requests, err := NewSourceInventoryRepository(db).ReadPendingCurrentRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, request := range requests {
		if request.GroupID == second {
			codes = append(codes, request.ScheduledCatalog)
		}
	}
	if !slices.Equal(codes, []string{"musicbrainz", "local"}) {
		t.Fatalf("concurrent obligations: %v", codes)
	}
	beforeAdmission, err := NewIncomingMatchCandidateRepository(db).ReadLocalEditionChanges(ctx, second, 2, true)
	if err != nil || beforeAdmission == nil || beforeAdmission.runID != nil || beforeAdmission.scheduled != localReservation.DeliveryID {
		t.Fatalf("read Local before MB admission: %+v, %v", beforeAdmission, err)
	}
	var token uuid.UUID
	if err := db.NewRaw(`SELECT delivery_id FROM catalog_search_schedule WHERE group_id=? AND code='musicbrainz'`, second).Scan(ctx, &token); err != nil {
		t.Fatal(err)
	}
	run := uuid.New()
	claim := func(identity string) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return claimScheduledMusicBrainzTx(ctx, tx, second, 2, token, run, source.ID, identity)
		})
	}
	if err := claim("stale"); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("wrong source accepted: %v", err)
	}
	if err := claim(source.ConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	if err := claim(source.ConfigurationIdentity); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("replayed admission: %v", err)
	}
	var outstanding bool
	if err := db.NewRaw(`SELECT last_success_at IS NULL AND run_id=? AND delivery_id IS NULL
		FROM catalog_search_schedule WHERE group_id=? AND code='musicbrainz'`, run, second).Scan(ctx, &outstanding); err != nil || !outstanding {
		t.Fatalf("MB admission advanced successful search clock: %v, %v", outstanding, err)
	}
	// Retain ownership across the result/apply boundary, but never across
	// generations. A stale background decision must not fan out both catalogs.
	if err := NewSetupManagerRepository(db).CreateOperation(ctx, &Operation{ID: run, Kind: "matching_evaluation_v1",
		State: "queued", Stage: "queued", InputSnapshot: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
		VALUES (?,?,?,?,'{}',1,1,?,?,'queued')`, run, run, run.String(), make([]byte, 32), source.ID, source.ConfigurationIdentity)
	exec(`UPDATE incoming_matching_generation SET current_run_id=? WHERE group_id=?`, run, second)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Another worker can admit MB first. The reserved Local search
		// must still be able to commit on this exact scheduled generation.
		if err := lockCatalogSearchTx(ctx, tx, second, 2, "local", localReservation.DeliveryID); err != nil {
			return err
		}
		ordinary := *beforeAdmission
		ordinary.scheduled = uuid.Nil
		if err := ordinary.consumeTx(ctx, tx, second); !errors.Is(err, ErrIncomingMatchConflict) {
			return errors.New("ordinary edit accepted a different run")
		}
		if err := beforeAdmission.consumeTx(ctx, tx, second); err != nil {
			return err
		}
		if err := catalogSearchSucceededTx(ctx, tx, second, "local", nil, nil, uuid.Nil); err != nil {
			return err
		}
		if err := catalogSearchSucceededTx(ctx, tx, second, "musicbrainz", &source.ID, &source.ConfigurationIdentity, run); err != nil {
			return err
		}
		if err := refreshCatalogChoiceTx(ctx, tx, run, second); err != nil {
			return err
		}
		opts := &river.InsertOpts{Queue: MusicBrainzFetchQueue, MaxAttempts: 3}
		for _, id := range []uuid.UUID{run, uuid.New()} {
			got, err := scheduledMusicBrainzOpts(ctx, tx, id, opts)
			if err != nil {
				return err
			}
			if (got.Priority == 4) != (id == run) || got.Queue != opts.Queue || got.MaxAttempts != 3 || opts.Priority != 0 {
				return errors.New("scheduled priority leaked or lost routing")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE incoming_matching_generation SET requested_generation=3,reconciled_generation=3
		WHERE group_id=? AND requested_generation=2 AND reconciled_generation=2`, second)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		got, err := scheduledMusicBrainzOpts(ctx, tx, run, nil)
		if got != nil {
			return errors.New("scheduled priority crossed a generation")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Exercise JSONB merging and rollback before binding the committed edition.
// The second group arrives after creation and has its own settled generation.
func assertLocalEditionRegistration(t *testing.T, native *LocalProviderRepository, groupID, sourceID uuid.UUID, edition LocalProviderItem) {
	t.Helper()
	ctx := t.Context()
	pending := func(db bun.IDB) map[string]uuid.UUID {
		t.Helper()
		var raw string
		if err := db.NewRaw(`SELECT pending_local_editions::text FROM incoming_matching_generation
			WHERE group_id=? AND requested_generation=1 AND reconciled_generation=1 AND high_water=0
			AND current_run_id IS NULL`, groupID).Scan(ctx, &raw); err != nil {
			t.Fatalf("read Local editions without advancing matching generations: %v", err)
		}
		var revisions map[string]uuid.UUID
		if err := json.Unmarshal([]byte(raw), &revisions); err != nil {
			t.Fatal(err)
		}
		return revisions
	}
	key := edition.ID.String()
	created := pending(native.db)
	if len(created) != 1 || created[key] == uuid.Nil {
		t.Fatalf("create %s: pending = %v", key, created)
	}

	rollback := errors.New("roll back Local edits")
	err := native.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		if _, err := native.Save(ctx, tx, edition, false); err != nil {
			return err
		}
		if got := pending(tx); !maps.Equal(got, created) {
			t.Fatalf("equal save changed pending editions from %v to %v", created, got)
		}

		// M22 registers explicitly, excluding only the originating group.
		second, err := native.save(ctx, tx, LocalProviderItem{Kind: "release", Title: "Second edition"}, true)
		if err != nil {
			return err
		}
		if err := requestLocalEditionMatchingTx(ctx, tx, second, sourceID); err != nil {
			return err
		}
		var registered bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM incoming_matching_generation WHERE group_id=? AND pending_local_editions<>'{}'::jsonb)`,
			sourceID).Scan(ctx, &registered); err != nil {
			return err
		}
		if registered {
			t.Fatal("equal save or M22 registered the source group")
		}
		both := pending(tx)
		if len(both) != 2 || both[key] != created[key] || both[second.String()] == uuid.Nil {
			t.Fatalf("add %s to %v: pending = %v", second, created, both)
		}

		// Even a later ordinary edit must leave the M22 manual group alone.
		if _, err := promoteIncomingGroupMatchingManual(ctx, tx, sourceID); err != nil {
			return err
		}
		var previous string
		if err := tx.NewRaw(`SELECT pending_local_editions::text FROM incoming_matching_generation WHERE group_id=?`,
			groupID).Scan(ctx, &previous); err != nil {
			return err
		}
		title := "Changed position"
		edition.Tracks[0].TitleOverride = &title
		if _, err := native.Save(ctx, tx, edition, false); err != nil {
			return err
		}
		var manual bool
		if err := tx.NewRaw(`SELECT a.mode='manual' AND g.pending_local_editions='{}'::jsonb
			FROM incoming_matching_generation g JOIN incoming_group_matching_authority a USING(group_id)
			WHERE g.group_id=?`, sourceID).Scan(ctx, &manual); err != nil || !manual {
			t.Fatalf("manual group changed after Local edit: %v, %v", manual, err)
		}
		stale := LocalEditionChanges{pending: previous, previous: "null"}
		if err := stale.consumeTx(ctx, tx, groupID); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("older edition revision acknowledged: %v", err)
		}
		got := pending(tx)
		if len(got) != 2 || got[key] == uuid.Nil || got[key] == both[key] || got[second.String()] != both[second.String()] {
			t.Fatalf("edit %s: pending changed from %v to %v", key, both, got)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("Local edit transaction returned %v, want rollback", err)
	}
	if got := pending(native.db); !maps.Equal(got, created) {
		t.Fatalf("rollback left pending editions %v, want %v", got, created)
	}
}
