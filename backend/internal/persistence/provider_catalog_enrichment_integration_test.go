//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

var errEnrichmentInsert = errors.New("injected enrichment insert failure")

type failSecondEnrichmentInsert struct {
	RiverInserter
	calls   int
	firstID int64
}

func (inserter *failSecondEnrichmentInsert) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	inserter.calls++
	if inserter.calls == 2 {
		return nil, errEnrichmentInsert
	}
	result, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	if err == nil {
		inserter.firstID = result.Job.ID
	}
	return result, err
}

type enrichmentInsertFinalDuplicate struct {
	RiverInserter
	jobID int64
}

func (inserter *enrichmentInsertFinalDuplicate) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	first, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, err
	}
	inserter.jobID = first.Job.ID
	if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=max_attempts,attempted_at=now() WHERE id=$1`, inserter.jobID); err != nil {
		return nil, err
	}
	return inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
}

func TestProviderCatalogEnrichmentDispatchRollsBackPagePostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	const release = "10000000-0000-4000-8000-000000000001"
	// Resume a partially delivered page. The remaining individual inserts
	// must still roll back together when the second insertion fails.
	const fields = `{"media":[{"tracks":[
		{"recording":{"id":"20000000-0000-4000-8000-000000000005"}},
		{"recording":{"id":"20000000-0000-4000-8000-000000000001"}},
		{"recording":{"id":"20000000-0000-4000-8000-000000000002"}},
		{"recording":{"id":"20000000-0000-4000-8000-000000000003"}}]}],"normalized_tracks":[{"recording_provider_key":"20000000-0000-4000-8000-000000000005"},{"recording_provider_key":"20000000-0000-4000-8000-000000000001"},{"recording_provider_key":"20000000-0000-4000-8000-000000000002"},{"recording_provider_key":"20000000-0000-4000-8000-000000000003"}]}`
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,fields,field_evidence,authority,complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,?::jsonb,'{"__tracks":{"authority":3,"fetch_order":1},"media":{"authority":3,"fetch_order":1},"normalized_tracks":{"authority":3,"fetch_order":1}}',3,true,1,1,now())`,
		source.ID, provider.ID, release, fields); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
		(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision,next_offset)
		VALUES (?,'config','release',?,1,1)`, source.ID, release); err != nil {
		t.Fatal(err)
	}
	failing := &failSecondEnrichmentInsert{RiverInserter: client}
	n, err := repo.DispatchMusicBrainzEnrichmentPage(ctx, failing, source, 2)
	if n != 0 || !errors.Is(err, errEnrichmentInsert) || failing.calls != 2 || failing.firstID == 0 {
		t.Fatalf("failed dispatch: inserted=%d calls=%d first job=%d err=%v", n, failing.calls, failing.firstID, err)
	}
	var offset, jobs, predecessors int
	var settled bool
	if err := db.NewRaw(`SELECT next_offset, settled_at IS NOT NULL FROM provider_musicbrainz_enrichment
		WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=? AND content_revision=1`, source.ID, release).Scan(ctx, &offset, &settled); err != nil || offset != 1 || settled {
		t.Fatalf("rolled-back intent: offset=%d settled=%v err=%v", offset, settled, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=? AND complete AND content_revision=1 AND fields=?::jsonb`, source.ID, release, fields).Scan(ctx, &predecessors); err != nil || predecessors != 1 {
		t.Fatalf("accepted predecessor count=%d err=%v", predecessors, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &jobs); err != nil || jobs != 0 {
		t.Fatalf("rolled-back jobs=%d err=%v", jobs, err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 2 {
		t.Fatalf("retry dispatch: inserted=%d err=%v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset, settled_at IS NOT NULL FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID).Scan(ctx, &offset, &settled); err != nil || offset != 3 || settled {
		t.Fatalf("retried intent: offset=%d settled=%v err=%v", offset, settled, err)
	}
	var keys []string
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? ORDER BY args->>'mbid'`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &keys); err != nil || fmt.Sprint(keys) != "[20000000-0000-4000-8000-000000000001 20000000-0000-4000-8000-000000000002]" {
		t.Fatalf("retried page keys=%v err=%v", keys, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE kind=?`, (MusicBrainzCatalogEntityArgs{}).Kind()); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 1 {
		t.Fatalf("final dispatch: inserted=%d err=%v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset, settled_at IS NOT NULL FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID).Scan(ctx, &offset, &settled); err != nil || offset != 4 || !settled {
		t.Fatalf("final intent: offset=%d settled=%v err=%v", offset, settled, err)
	}
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? AND state='available'`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &keys); err != nil || fmt.Sprint(keys) != "[20000000-0000-4000-8000-000000000003]" {
		t.Fatalf("final page keys=%v err=%v", keys, err)
	}
	var lostJobID int64
	if err := db.NewRaw(`DELETE FROM river_job WHERE kind=? AND state='available' RETURNING id`,
		(MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &lostJobID); err != nil {
		t.Fatal(err)
	}
	finalDuplicate := &enrichmentInsertFinalDuplicate{RiverInserter: client}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, finalDuplicate, source, 2)
	if err != nil || n != 0 || finalDuplicate.jobID == 0 {
		t.Fatalf("race with a final attempt: inserted=%d competing job=%d err=%v", n, finalDuplicate.jobID, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, finalDuplicate.jobID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 1 {
		t.Fatalf("recover deleted delivery from the settled cursor: inserted=%d err=%v", n, err)
	}
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? AND state='available' AND id<>?`,
		(MusicBrainzCatalogEntityArgs{}).Kind(), lostJobID).Scan(ctx, &keys); err != nil || fmt.Sprint(keys) != "[20000000-0000-4000-8000-000000000003]" {
		t.Fatalf("recovered keys=%v err=%v", keys, err)
	}

	// A newer predecessor request must redeliver the entity after discard
	// without sacrificing the failed delivery's history.
	prior := MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: "config", EntityKind: "recording", MBID: "20000000-0000-4000-8000-000000000004"}
	opts := prior.InsertOpts()
	old, err := client.Insert(ctx, prior, &opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=max_attempts,attempted_at=now() WHERE id=?`, old.Job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET fields=?::jsonb,content_revision=2
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		fmt.Sprintf(`{"media":[{"tracks":[{"recording":{"id":"%[1]s"}}]}],"normalized_tracks":[{"recording_provider_key":"%[1]s"}]}`, prior.MBID), source.ID, release); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET content_revision=2,next_offset=0,settled_at=NULL
		WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=?`, source.ID, release); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 3)
	if err != nil || n != 0 {
		t.Fatalf("new request during last attempt: inserted=%d err=%v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset, settled_at IS NOT NULL FROM provider_musicbrainz_enrichment
		WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=?`, source.ID, release).
		Scan(ctx, &offset, &settled); err != nil || offset != 0 || settled {
		t.Fatalf("request during final attempt lost: offset=%d settled=%v err=%v", offset, settled, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, old.Job.ID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 1 {
		t.Fatalf("new request after discard: inserted=%d err=%v", n, err)
	}
	var oldDiscarded, newAvailable bool
	if err := db.NewRaw(`SELECT bool_or(id=? AND state='discarded'), bool_or(id<>? AND state='available')
		FROM river_job WHERE kind=? AND args->>'mbid'=?`, old.Job.ID, old.Job.ID, prior.Kind(), prior.MBID).
		Scan(ctx, &oldDiscarded, &newAvailable); err != nil || !oldDiscarded || !newAvailable {
		t.Fatalf("old delivery retained=%v, replacement available=%v: %v", oldDiscarded, newAvailable, err)
	}

	// A new complete layout should admit one River delivery for all four IDs.
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE state='available'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET fields=?::jsonb,content_revision=3
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fields, source.ID, release); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET content_revision=3,next_offset=0,settled_at=NULL
		WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID); err != nil {
		t.Fatal(err)
	}
	// With the first position already in flight and no free slot, the cursor
	// must not skip the full-layout decision on the next dispatch.
	first := prior
	first.MBID = "20000000-0000-4000-8000-000000000005"
	busy, err := client.Insert(ctx, first, &opts)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1); err != nil || n != 0 {
		t.Fatalf("saturated dispatch: inserted=%d err=%v", n, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, busy.Job.ID); err != nil {
		t.Fatal(err)
	}
	dispatch := func(want int) {
		t.Helper()
		if n, err := repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2); err != nil || n != want {
			t.Fatalf("dispatch: inserted=%d want=%d err=%v", n, want, err)
		}
	}
	discard := func(reason string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',attempt=max_attempts,finalized_at=now(),
			errors=ARRAY[jsonb_build_object('error',?::text)] WHERE kind=? AND state='available'`, reason, prior.Kind()); err != nil {
			t.Fatal(err)
		}
	}
	dispatch(1)
	var batchID int64
	var targets int
	if err := db.NewRaw(`SELECT id,jsonb_array_length(args->'recording_ids') FROM river_job
		WHERE kind=? AND args->>'mbid'=? AND state='available'`, prior.Kind(), release).Scan(ctx, &batchID, &targets); err != nil || targets != 4 {
		t.Fatalf("batch targets=%d err=%v", targets, err)
	}

	// The larger MBID leaves the first release in charge of all four direct retries.
	const secondRelease = "10000000-0000-4000-8000-000000000002"
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,fields,field_evidence,authority,complete,fetch_order,content_revision,last_successful_check_at)
		SELECT provider_source_id,provider_id,entity_kind,?,fields,field_evidence,authority,complete,fetch_order,content_revision,last_successful_check_at
		FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		secondRelease, source.ID, release); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
		(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision,next_offset,settled_at,outstanding_deliveries)
		SELECT provider_source_id,configuration_identity,predecessor_kind,?,content_revision,next_offset,settled_at,outstanding_deliveries
		FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=?`,
		secondRelease, source.ID, release); err != nil {
		t.Fatal(err)
	}

	// Exhausted browse retries allow one direct probe at a time, even with two slots.
	discard("unavailable")
	policy := NewSetupManagerRepository(db)
	if err := policy.SetCatalogPolicy(ctx, "musicbrainz", 10, false); err != nil {
		t.Fatal(err)
	}
	dispatch(0)
	if err := policy.SetCatalogPolicy(ctx, "musicbrainz", 10, true); err != nil {
		t.Fatal(err)
	}
	for range targets {
		dispatch(1)
		dispatch(0)
		discard("unavailable")
	}
	dispatch(0) // Close the first release's last direct delivery.
	dispatch(0) // The second release must reuse the exhausted retry budget.
	if err := db.NewRaw(`DELETE FROM provider_musicbrainz_enrichment
		WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=?
		RETURNING settled_at IS NOT NULL AND outstanding_deliveries='{}'::jsonb`, source.ID, secondRelease).Scan(ctx, &settled); err != nil || !settled {
		t.Fatalf("shared browse: second release settled with empty ledger=%v err=%v", settled, err)
	}
	var distinct int
	if err := db.NewRaw(`SELECT count(*),count(DISTINCT args->>'mbid') FILTER (WHERE args->'recording_ids' IS NULL
			AND jsonb_exists((SELECT args->'recording_ids' FROM river_job WHERE id=?),args->>'mbid'))
		FROM river_job WHERE kind=? AND id>?`, batchID, prior.Kind(), batchID).Scan(ctx, &jobs, &distinct); err != nil || jobs != targets || distinct != targets {
		t.Fatalf("direct jobs=%d distinct targets=%d err=%v", jobs, distinct, err)
	}

	resetCursor := func() {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET next_offset=0,settled_at=NULL
			WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID); err != nil {
			t.Fatal(err)
		}
	}
	// River records the exact worker output while running, before JobCancel.
	// Only the matching execution can transfer outstanding direct obligations.
	for _, stale := range []bool{true, false} {
		resetCursor()
		dispatch(1)
		var stamp deliverydiagnostic.ExecutionStamp
		if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now()
			WHERE kind=? AND state='available' AND args->>'mbid'=? RETURNING id,attempt,attempted_at`,
			prior.Kind(), release).Scan(ctx, &stamp.JobID, &stamp.Attempt, &stamp.AttemptedAt); err != nil {
			t.Fatal(err)
		}
		status := 429
		if !stale {
			// The active-only River key, the release ledger and the private page
			// checkpoint must move together, even across a lost completion ACK.
			row, err := client.JobGet(ctx, stamp.JobID)
			if err != nil {
				t.Fatal(err)
			}
			var args MusicBrainzCatalogEntityArgs
			if err := json.Unmarshal(row.EncodedArgs, &args); err != nil {
				t.Fatal(err)
			}
			first := musicbrainz.DeliveryRequest{Fingerprint: strings.Repeat("a", 64), MaxAttempts: 3}
			second := musicbrainz.DeliveryRequest{Fingerprint: strings.Repeat("b", 64), MaxAttempts: 3}
			inject := &failSecondEnrichmentInsert{RiverInserter: client, calls: 1}
			executor := NewMusicBrainzDelivery(db, inject, row, &args)
			if n, err := executor.ReserveAttempt(ctx, first); err != nil || n != 1 {
				t.Fatalf("reserve first page: %d %v", n, err)
			}
			if _, err := executor.Replay(ctx, second); !errors.Is(err, ErrMusicBrainzDeliveryJournal) {
				t.Fatalf("unsettled reservation must not allow a continuation: %v", err)
			}
			page := musicbrainz.DeliveryOutcome{Attempt: 1, Status: 200, Reason: "ok", Payload: []byte(`{"recording-offset":0}`)}
			if err := executor.Complete(ctx, first, page); err != nil {
				t.Fatal(err)
			}
			if _, err := executor.Replay(ctx, second); !errors.Is(err, musicbrainz.ErrDispatchUsed) {
				t.Fatalf("completed page must require a successor: %v", err)
			}
			if _, err := executor.ReserveAttempt(ctx, second); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("second reservation bypassed the delivery fence: %v", err)
			}
			at := time.Now().UTC().Add(-time.Second)
			continuation := musicbrainz.DeliveryOutcome{Reason: "continuation"}
			if err := executor.Retry(ctx, second, continuation, at); !errors.Is(err, errEnrichmentInsert) {
				t.Fatalf("missing successor rollback: %v", err)
			}
			// A completed fingerprint rejects the pending checkpoint after
			// InsertTx and owner transfer. Only the earlier Complete may survive.
			if err := executor.Retry(ctx, first, continuation, at); !errors.Is(err, errMatchingClaimLost) || inject.firstID == 0 {
				t.Fatalf("expected checkpoint conflict after insert %d: %v", inject.firstID, err)
			}
			var intact bool
			if err := db.NewRaw(`SELECT j.state='running' AND j.finalized_at IS NULL AND NOT jsonb_exists(j.metadata,'mb_successor')
				AND NOT EXISTS (SELECT 1 FROM river_job WHERE id=?)
				AND EXISTS (SELECT 1 FROM provider_musicbrainz_enrichment e WHERE e.provider_source_id=?
					AND e.predecessor_mbid=? AND (SELECT bool_and(v=to_jsonb(j.id)) FROM jsonb_each(e.outstanding_deliveries) AS refs(k,v)))
				AND EXISTS (SELECT 1 FROM provider_musicbrainz_delivery WHERE job_id=j.id AND fingerprint=?
					AND state='complete' AND attempts=1 AND payload=?)
				FROM river_job j WHERE j.id=?`, inject.firstID, source.ID, release, first.Fingerprint, page.Payload, row.ID).
				Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("checkpoint rollback left partial handoff: intact=%v err=%v", intact, err)
			}
			if err := executor.Retry(ctx, second, continuation, at); err != nil {
				t.Fatal(err)
			}
			if _, err := executor.Replay(ctx, first); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
				t.Fatalf("superseded delivery retained authority: %v", err)
			}
			if _, err := db.DB.ExecContext(ctx, CompactMusicBrainzDeliverySQL, row.ID, row.Attempt, *row.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
				WHERE id=? AND EXISTS (SELECT 1 FROM provider_musicbrainz_enrichment e
					WHERE e.predecessor_mbid=? AND (SELECT bool_and(v=to_jsonb(?::bigint))
					FROM jsonb_each(e.outstanding_deliveries) AS refs(k,v)))
				RETURNING id,attempt,attempted_at`, inject.firstID, release, inject.firstID).
				Scan(ctx, &stamp.JobID, &stamp.Attempt, &stamp.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			successor, err := client.JobGet(ctx, stamp.JobID)
			if err != nil {
				t.Fatal(err)
			}
			resumed := NewMusicBrainzDelivery(db, client, successor, &args)
			if got, err := resumed.Replay(ctx, first); err != nil || got == nil || string(got.Payload) != string(page.Payload) {
				t.Fatalf("first page lost after ACK: %v %v", got, err)
			}
			if n, err := resumed.ReserveAttempt(ctx, second); err != nil || n != 1 {
				t.Fatalf("continuation spent a send: %d %v", n, err)
			}
			status = 401
			if err := resumed.Fail(ctx, second, musicbrainz.DeliveryOutcome{Attempt: 1, Status: status, Reason: "http_status"}); err != nil {
				t.Fatal(err)
			}
			if got, err := resumed.Replay(ctx, second); err != nil || got == nil || got.Status != status {
				t.Fatalf("terminal page was not replayed: %v %v", got, err)
			}
		}
		saved, err := recordRiverDiagnosticOutput(ctx, db.DB, stamp, deliverydiagnostic.DeliveryOutput{
			Cancelled: true, Facts: deliverydiagnostic.Facts{Reason: "http_status", HTTPStatus: status},
		})
		if err != nil || !saved {
			t.Fatalf("record browse cancellation: saved=%v err=%v", saved, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now(),
			attempt=CASE WHEN ? THEN 2 ELSE 1 END WHERE id=?`, stale, stamp.JobID); err != nil {
			t.Fatal(err)
		}
		if !stale {
			if _, err := db.DB.ExecContext(ctx, CompactMusicBrainzDeliverySQL, stamp.JobID, stamp.Attempt, stamp.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			var remaining int
			if err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_delivery`).Scan(ctx, &remaining); err != nil || remaining != 0 {
				t.Fatalf("private pages left after terminal ACK: %d %v", remaining, err)
			}
			for range targets {
				dispatch(1)
				dispatch(0)
				discard("unavailable")
			}
		}
		dispatch(0)
	}
	for _, reason := range []string{"delivery:deadline_exceeded", "delivery:cancelled"} {
		resetCursor()
		dispatch(1)
		discard(reason)
		dispatch(0)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET fields=fields-'media'
		WHERE provider_source_id=? AND entity_kind='release'`, source.ID); err != nil {
		t.Fatal(err)
	}
	resetCursor()
	dispatch(0)
	if err := db.NewRaw(`SELECT settled_at IS NOT NULL AND outstanding_deliveries='{}'::jsonb
		FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID).Scan(ctx, &settled); err != nil || !settled {
		t.Fatalf("missing media: settled=%v err=%v", settled, err)
	}
	dispatch(0)
}

func TestProviderCatalogEnrichmentReconcilesBoundedAcceptedData(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	release := "10000000-0000-4000-8000-000000000001"
	recording := "20000000-0000-4000-8000-000000000001"
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,'config','30000000-0000-4000-8000-000000000001',1,now(),?::jsonb,'[{}]',1,now())`,
		source.ID, provider.ID, fmt.Sprintf(`["%s"]`, release)); err != nil {
		t.Fatal(err)
	}
	fields := fmt.Sprintf(`{"media":[{"tracks":[{"recording":{"id":"%[1]s"}}]}],"normalized_tracks":[{"recording_provider_key":"%[1]s"}]}`, recording)
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,fields,field_evidence,authority,complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,?::jsonb,'{"__tracks":{"authority":3,"fetch_order":1},"media":{"authority":3,"fetch_order":1},"normalized_tracks":{"authority":3,"fetch_order":1}}',3,true,1,1,now())`,
		source.ID, provider.ID, release, fields); err != nil {
		t.Fatal(err)
	}
	// Accepted data alone is not an implicit authorization to start work.
	n, err := repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 0 {
		t.Fatalf("without intent: inserted %d: %v", n, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
		(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision)
		VALUES (?,'config','discography','30000000-0000-4000-8000-000000000001',1),
		       (?,'config','release',?,1)`, source.ID, source.ID, release); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 1 {
		t.Fatalf("first scan: inserted %d: %v", n, err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 0 {
		t.Fatalf("repeat scan: inserted %d: %v", n, err)
	}
	var mbid string
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=?`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &mbid); err != nil || mbid != recording {
		t.Fatalf("job mbid %q: %v", mbid, err)
	}
	// A saturated budget may skip the existing duplicate, but must not advance
	// past the next missing recording.
	second := "20000000-0000-4000-8000-000000000002"
	updated := fmt.Sprintf(`{"media":[{"tracks":[{"recording":{"id":"%[1]s"}},{"recording":{"id":"%[2]s"}}]}],
		"normalized_tracks":[{"recording_provider_key":"%[1]s"},{"recording_provider_key":"%[2]s"}]}`, recording, second)
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET fields=?::jsonb,content_revision=2 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, updated, source.ID, release); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET content_revision=2,next_offset=0,settled_at=NULL WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1)
	if err != nil || n != 0 {
		t.Fatalf("saturated scan: inserted %d: %v", n, err)
	}
	var offset int
	if err := db.NewRaw(`SELECT next_offset FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID).Scan(ctx, &offset); err != nil || offset != 1 {
		t.Fatalf("saturated cursor = %d: %v", offset, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE kind=?`, (MusicBrainzCatalogEntityArgs{}).Kind()); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1)
	if err != nil || n != 1 {
		t.Fatalf("resumed scan: inserted %d: %v", n, err)
	}
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? AND state='available'`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &mbid); err != nil || mbid != second {
		t.Fatalf("resumed job mbid %q: %v", mbid, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET release_count=70, content_revision=2,
		release_mbids=(SELECT jsonb_agg('10000000-0000-4000-8000-' || lpad(n::text,12,'0') ORDER BY n) FROM generate_series(1,70) n),
		release_hints=(SELECT jsonb_agg('{}'::jsonb ORDER BY n) FROM generate_series(1,70) n)
		WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET content_revision=2,next_offset=0,settled_at=NULL WHERE provider_source_id=? AND predecessor_kind='discography'`, source.ID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 64)
	if err != nil || n != 63 {
		t.Fatalf("bounded page: inserted %d: %v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='discography'`, source.ID).Scan(ctx, &offset); err != nil || offset != 64 {
		t.Fatalf("bounded cursor = %d: %v", offset, err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 64)
	if err != nil || n != 1 {
		t.Fatalf("remaining budget: inserted %d: %v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='discography'`, source.ID).Scan(ctx, &offset); err != nil || offset != 65 {
		t.Fatalf("budget cursor = %d: %v", offset, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET content_revision=3 WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 64)
	if err != nil || n != 0 {
		t.Fatalf("stale predecessor: inserted %d: %v", n, err)
	}
	var settled bool
	if err := db.NewRaw(`SELECT settled_at IS NOT NULL FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='discography'`, source.ID).Scan(ctx, &settled); err != nil || !settled {
		t.Fatalf("stale intent settled = %v: %v", settled, err)
	}
	source.ConfigurationIdentity = "stale"
	if _, err := repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2); err == nil {
		t.Fatal("stale configuration accepted")
	}
}
