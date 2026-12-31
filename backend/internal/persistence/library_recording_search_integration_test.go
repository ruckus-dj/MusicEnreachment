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
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestLibraryRecordingSearchSnapshotsSurviveHistoryCleanup(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	cache := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "test"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','test')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	const key = "recording-search:0:10:same"
	ticket := ProviderRefreshTicket{ProviderID: provider.ID, ProviderSourceID: source.ID, ConfigurationIdentity: "test", CacheKey: key}
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for i, id := range ids {
		if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,river_job_id,provider_execution_epoch,provider_source_id,provider_configuration_identity,provider_cache_key)
			VALUES (?,'provider_recording_search','running','running','{"schema_version":1,"query":"same","offset":0,"limit":10}'::jsonb,?,1,?,'test',?)`, id, i+1, source.ID, key).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	capture := func(index int, title string, epoch int64) error {
		body := json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-000000000001","title":%q,"length":120000,"artist-credit":[{"name":"Search credit","artist":{"id":"00000000-0000-4000-8000-000000000002","name":"Artist"}}],"extra":"not retained"}],"extra":"not retained"}`, title))
		return db.RunInTx(ctx, &sql.TxOptions{}, func(ctx context.Context, tx bun.Tx) error {
			delivery, err := observeProviderDelivery(ctx, tx, ticket, ProviderDeliveryFence{OperationID: ids[index], Attempt: 1, RiverJobID: int64(index + 1), ExecutionEpoch: epoch})
			if err != nil {
				return err
			}
			return captureLibraryRecordingSearchResult(ctx, tx, delivery, ticket, body)
		})
	}
	for i, title := range []string{"First", "Second"} {
		if err := capture(i, title, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := capture(2, "wrong owner", 2); err == nil {
		t.Fatal("stale delivery captured a result")
	}
	if err := capture(0, "Replay must not overwrite", 1); err != nil {
		t.Fatal(err)
	}
	// Force the configuration change between the preliminary replay lookup and
	// the terminal transaction. The latter must independently recheck the gate.
	fence := ProviderDeliveryFence{OperationID: ids[0], Attempt: 1, RiverJobID: 1, ExecutionEpoch: 1}
	if ok, err := cache.HasCapturedLibraryRecordingSearchResult(ctx, fence); err != nil || !ok {
		t.Fatalf("capture missing before rotation: %v %v", ok, err)
	}
	// Simulate a historical contradictory result between capture and ACK.
	// Both the preliminary check and the final transaction must reject it.
	var original string
	if err := db.NewRaw(`SELECT payload::text FROM library_recording_search_result JOIN library_recording_search USING(request_id)
		WHERE operation_id=?`, ids[0]).Scan(ctx, &original); err != nil {
		t.Fatal(err)
	}
	setPage := func(payload string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE library_recording_search_result SET payload=?::jsonb
			WHERE request_id=(SELECT request_id FROM library_recording_search WHERE operation_id=?)`, payload, ids[0]); err != nil {
			t.Fatal(err)
		}
	}
	if err := capture(2, " \ufeff ", 1); err == nil {
		t.Fatal("blank title captured")
	}
	invalidPages := []string{
		`{"count":1,"offset":0,"recordings":[{"id":"00000000-0000-4000-8000-000000000001","title":" "}]}`,
		`{"count":2,"offset":0,"recordings":[{"id":"abcdef01-2345-4678-9abc-def012345678","title":"A"},{"id":"ABCDEF01-2345-4678-9ABC-DEF012345678","title":"B"}]}`,
		`{"count":1,"offset":0,"recordings":[]}`,
		strings.Replace(original, "00000000-0000-4000-8000-000000000001", uuid.Nil.String(), 1),
	}
	for _, invalid := range invalidPages {
		setPage(invalid)
		if ok, err := cache.HasCapturedLibraryRecordingSearchResult(ctx, fence); ok || !errors.Is(err, ErrLibraryRecordingSearchCacheUnavailable) {
			t.Fatalf("invalid capture became a hit or a cache miss: %v %v", ok, err)
		}
		if changed, err := NewSetupManagerRepository(db).TransitionLibraryRecordingSearchReplay(ctx, ids[0], 1, 1, 1, nil, func(op *Operation) error {
			op.State = "succeeded"
			return nil
		}); changed || !errors.Is(err, ErrLibraryRecordingSearchCacheUnavailable) {
			t.Fatalf("invalid replay committed: changed=%v err=%v", changed, err)
		}
	}
	setPage(original)
	// A valid nonempty page must reach the transition. Stop there so the
	// same running delivery can still exercise both configuration fences.
	stopAfterValidation := errors.New("stop after recording replay validation")
	if changed, err := NewSetupManagerRepository(db).TransitionLibraryRecordingSearchReplay(ctx, ids[0], 1, 1, 1, nil, func(*Operation) error {
		return stopAfterValidation
	}); changed || !errors.Is(err, stopAfterValidation) {
		t.Fatalf("valid replay did not reach transition: changed=%v err=%v", changed, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value='rotated' WHERE setting_name='musicbrainz_config_identity'`); err != nil {
		t.Fatal(err)
	}
	changed, err := NewSetupManagerRepository(db).TransitionLibraryRecordingSearchReplay(ctx, ids[0], 1, 1, 1, nil, func(op *Operation) error {
		op.State = "succeeded"
		return nil
	})
	if changed || !errors.Is(err, ErrLibraryRecordingSearchConfigurationChanged) {
		t.Fatalf("rotated replay committed: changed=%v err=%v", changed, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value='test' WHERE setting_name='musicbrainz_config_identity'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE provider_source SET configuration_identity='rotated' WHERE id=?`, source.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	changed, err = NewSetupManagerRepository(db).TransitionLibraryRecordingSearchReplay(ctx, ids[0], 1, 1, 1, nil, func(op *Operation) error {
		op.State = "succeeded"
		return nil
	})
	if changed || !errors.Is(err, ErrLibraryRecordingSearchConfigurationChanged) {
		t.Fatalf("changed source replay committed: changed=%v err=%v", changed, err)
	}
	if _, err := db.NewRaw(`UPDATE provider_source SET configuration_identity='test' WHERE id=?`, source.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	repository := NewSetupManagerRepository(db)
	var requests [2]LibraryRecordingSearchRequest
	for i, title := range []string{"First", "Second"} {
		fence := ProviderDeliveryFence{OperationID: ids[i], Attempt: 1, RiverJobID: int64(i + 1), ExecutionEpoch: 1}
		if ok, err := cache.HasCapturedLibraryRecordingSearchResult(ctx, fence); err != nil || !ok {
			t.Fatalf("capture missing: %v %v", ok, err)
		}
		if _, err := repository.ReadLibraryRecordingSearchRequest(ctx, ids[i]); !errors.Is(err, ErrLibraryRecordingSearchCacheUnavailable) {
			t.Fatalf("unfinished search authorized: %v", err)
		}
		if _, err := db.NewRaw(`UPDATE operation SET state='succeeded',finished_at=now() WHERE id=?`, ids[i]).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		request, err := repository.ReadLibraryRecordingSearchRequest(ctx, ids[i])
		if err != nil || request.RequestID == uuid.Nil || request.RequestID == ids[i] || request.CacheKey != key {
			t.Fatalf("resolve search %d: %+v err=%v", i, request, err)
		}
		requests[i] = *request
		result, err := NewLibraryRepository(db).ReadLibraryRecordingSearchResult(ctx, *request)
		if err != nil || len(result.Items) != 1 || result.Items[0].Title != title ||
			result.Items[0].DurationMS == nil || *result.Items[0].DurationMS != 120000 ||
			len(result.Items[0].Artists) != 1 || result.Items[0].Artists[0].Name != "Search credit" {
			t.Fatalf("operation %d: result=%+v err=%v", i, result, err)
		}
		var payload string
		if err := db.NewRaw(`SELECT payload::text FROM library_recording_search_result WHERE request_id=?`, request.RequestID).Scan(ctx, &payload); err != nil || strings.Contains(payload, "not retained") {
			t.Fatalf("unnecessary payload retained: %s (%v)", payload, err)
		}
	}
	if _, err := db.NewRaw(`UPDATE operation SET state='succeeded',finished_at=now() WHERE id=?`, ids[2]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ReadLibraryRecordingSearchRequest(ctx, ids[2]); !errors.Is(err, ErrLibraryRecordingSearchCacheUnavailable) {
		t.Fatalf("missing result fell back to another operation: %v", err)
	}

	if err := repository.DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i, title := range []string{"First", "Second"} {
		if _, err := repository.GetOperation(ctx, ids[i]); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("search history still present: %v", err)
		}
		request, err := repository.ReadLibraryRecordingSearchRequest(ctx, ids[i])
		if err != nil || *request != requests[i] {
			t.Fatalf("retained request: %+v err=%v", request, err)
		}
		page, err := NewLibraryRepository(db).ReadLibraryRecordingSearchResult(ctx, *request)
		if err != nil || len(page.Items) != 1 || page.Items[0].Title != title {
			t.Fatalf("retained page %d: %+v err=%v", i, page, err)
		}
	}
	for _, invalid := range invalidPages {
		setPage(invalid)
		if _, err := NewLibraryRepository(db).ReadLibraryRecordingSearchResult(ctx, requests[0]); !errors.Is(err, ErrLibraryRecordingSearchCacheUnavailable) {
			t.Fatalf("invalid retained page: %v", err)
		}
	}
	setPage(original)
	if _, err := db.NewRaw(`UPDATE operation_completion_receipt SET kind='provider_artist_search' WHERE operation_id=?`, ids[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLibraryRepository(db).ReadLibraryRecordingSearchResult(ctx, requests[0]); !errors.Is(err, ErrLibraryRecordingSearchCacheUnavailable) {
		t.Fatalf("wrong receipt authorized page: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value='rotated' WHERE setting_name='musicbrainz_config_identity'`); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLibraryRepository(db).ReadLibraryRecordingSearchResult(ctx, requests[1]); !errors.Is(err, ErrLibraryRecordingSearchConfigurationChanged) {
		t.Fatalf("rotated page: %v", err)
	}
}
