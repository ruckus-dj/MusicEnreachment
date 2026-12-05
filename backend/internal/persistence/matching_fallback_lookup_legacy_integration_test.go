//go:build integration

package persistence_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

func TestFallbackHydrationRejectsInvalidLookupReceiptPostgreSQL(t *testing.T) {
	testAutomaticFallbackFiniteFlowWithDatabase(t, false, false, false, false, nil, nil, nil,
		func(t *testing.T, ctx context.Context, db *bun.DB, repository *persistence.SetupManagerRepository,
			acquisition *service.MatchingAcquisitionService, runID, requestID uuid.UUID, wakeID int64, claim persistence.MatchingDeliveryClaim) {
			receipt, err := repository.GetMatchingFallbackLookupReceipt(ctx, runID, requestID)
			if err != nil || receipt == nil {
				t.Fatalf("read valid scoped receipt: receipt=%+v err=%v", receipt, err)
			}
			operation, err := repository.GetOperation(ctx, requestID)
			if err != nil || operation.State != "succeeded" {
				t.Fatalf("lookup child is not succeeded: operation=%+v err=%v", operation, err)
			}

			// Corrupt a receipt: preserve all scope and change only
			// the raw media shape and its mirrored projection, with valid hashes.
			decode := func(raw []byte) map[string]any {
				t.Helper()
				var value map[string]any
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.UseNumber()
				if err := decoder.Decode(&value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			payload := decode(receipt.Payload)
			medium := payload["media"].([]any)[0].(map[string]any)
			delete(medium, "tracks")
			invalidPayload, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			projection := decode(receipt.AcceptedProjection)
			responses := projection["Responses"].(map[string]any)
			responses[receipt.CacheKey].(map[string]any)["Payload"] = payload
			invalidProjection, err := json.Marshal(projection)
			if err != nil {
				t.Fatal(err)
			}
			payloadHash, projectionHash := sha256.Sum256(invalidPayload), sha256.Sum256(invalidProjection)
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE matching_fallback_lookup_receipt DISABLE TRIGGER matching_fallback_lookup_receipt_immutable`); err != nil {
					return err
				}
				if _, err := tx.NewRaw(`UPDATE matching_fallback_lookup_receipt SET payload=?::jsonb,payload_sha256=?,accepted_projection=?::jsonb,projection_sha256=? WHERE run_id=? AND request_id=?`,
					string(invalidPayload), payloadHash[:], string(invalidProjection), projectionHash[:], runID, requestID).Exec(ctx); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `ALTER TABLE matching_fallback_lookup_receipt ENABLE TRIGGER matching_fallback_lookup_receipt_immutable`)
				return err
			}); err != nil {
				t.Fatalf("seed corrupt immutable receipt: %v", err)
			}
			readRow := func() string {
				t.Helper()
				var row string
				if err := db.NewRaw(`SELECT row_to_json(receipt)::text FROM matching_fallback_lookup_receipt receipt WHERE run_id=? AND request_id=?`, runID, requestID).Scan(ctx, &row); err != nil {
					t.Fatal(err)
				}
				return row
			}
			before := readRow()
			got, err := repository.GetMatchingFallbackLookupReceipt(ctx, runID, requestID)
			if got != nil || err == nil || !strings.Contains(err.Error(), "accepted payload is invalid") {
				t.Fatalf("parent receipt read = %+v, %v; want invalid payload error", got, err)
			}
			beforePhase, exists, err := repository.GetMatchingAcquisition(ctx, runID)
			if err != nil || !exists {
				t.Fatalf("read hydration phase: exists=%v err=%v", exists, err)
			}
			changed, handled, err := acquisition.Advance(ctx, runID, 1, wakeID, claim)
			if changed || !handled || err == nil || !strings.Contains(err.Error(), "accepted payload is invalid") {
				t.Fatalf("parent hydration: changed=%v handled=%v err=%v", changed, handled, err)
			}
			afterPhase, exists, err := repository.GetMatchingAcquisition(ctx, runID)
			if err != nil || !exists || afterPhase.Phase != beforePhase.Phase || afterPhase.Revision != beforePhase.Revision {
				t.Fatalf("hydration phase changed: before=%+v after=%+v exists=%v err=%v", beforePhase, afterPhase, exists, err)
			}
			// A redelivery is fenced as running; model that delivery separately
			// after exercising the succeeded-child parent path.
			var fence persistence.ProviderDeliveryFence
			fence.OperationID = requestID
			if err := db.NewRaw(`UPDATE operation SET state='running',finished_at=NULL WHERE id=? RETURNING attempt,river_job_id,provider_execution_epoch`,
				requestID).Scan(ctx, &fence.Attempt, &fence.RiverJobID, &fence.ExecutionEpoch); err != nil {
				t.Fatalf("simulate redelivery: %v", err)
			}
			replayed, err := persistence.NewProviderCacheRepository(db).ReplayAutomaticFallbackLookupReceipt(ctx, fence)
			if replayed != nil || err == nil || !strings.Contains(err.Error(), "accepted payload is invalid") {
				t.Fatalf("redelivery receipt = %+v, %v; want invalid payload error", replayed, err)
			}
			if after := readRow(); after != before {
				t.Fatal("reading invalid receipt mutated its immutable authority")
			}
		}, false)
}
