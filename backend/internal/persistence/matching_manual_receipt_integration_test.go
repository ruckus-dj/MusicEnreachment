//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestLibraryDeletionRetiresOnlyFrozenManualMatchingReceiptsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := NewSetupManagerRepository(db)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}

	target, foreign, artist := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,'fixture artist')`, artist).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title,primary_artist_id) VALUES (?,'target',?),(?,'foreign',?)`,
			target, artist, foreign, artist).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name)
			VALUES (?,0,?,'fixture artist'),(?,0,?,'fixture artist')`, target, artist, foreign, artist).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	request, foreignRequest := uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO manual_matching_receipt
		(request_id,group_id,local_release_id,original_local_release_id,intent_hash,preview_digest,response)
		VALUES (?,?,?,?,repeat('a',64),repeat('b',64),'{"proof":"target"}'),
		       (?,?,?,?,repeat('a',64),repeat('b',64),'{"proof":"foreign"}')`,
		request, uuid.New(), target, target, foreignRequest, uuid.New(), foreign, foreign).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	preview, err := repository.PreviewLibraryDeletion(ctx, "release", target, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(preview.Scope.ManualReceiptRequestIDs, []uuid.UUID{request}) {
		t.Fatalf("unexpected frozen receipts: %v", preview.Scope.ManualReceiptRequestIDs)
	}
	digest := preview.ScopeDigest
	operationID, err := LibraryDeletionOperationID(digest)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := repository.AdmitLibraryDeletionOperation(ctx, operationID, digest, time.Now().Add(time.Minute),
		preview, []json.RawMessage{}, client, nil)
	if err != nil || operation == nil || operation.RiverJobID == nil {
		t.Fatalf("admit release deletion: operation=%+v err=%v", operation, err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *operation.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	guard := LibraryDeletionDeliveryGuard{
		OperationID: operationID, ApplicationAttempt: operation.Attempt, RiverJobID: *operation.RiverJobID,
		RiverAttempt: 1, ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: uuid.NewString(),
	}
	if ok, err := repository.FinalizeLibraryDeletion(ctx, guard); err != nil || ok {
		t.Fatalf("finalize without claimed authority: ok=%t err=%v", ok, err)
	}
	var live bool
	if err := db.NewRaw(`SELECT local_release_id=original_local_release_id AND retired_by_operation_id IS NULL
		FROM manual_matching_receipt WHERE request_id=?`, request).Scan(ctx, &live); err != nil || !live {
		t.Fatalf("unclaimed deletion changed the receipt: live=%t err=%v", live, err)
	}
	if outcome, err := repository.ClaimLibraryDeletionDelivery(ctx, guard); err != nil || outcome != LibraryDeletionDeliveryAcquired {
		t.Fatalf("claim deletion: outcome=%q err=%v", outcome, err)
	}
	if finalized, err := repository.FinalizeLibraryDeletion(ctx, guard); err != nil || !finalized {
		t.Fatalf("finalize claimed deletion: finalized=%t err=%v", finalized, err)
	}
	var retainedProof, retainedForeign bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM manual_matching_receipt receipt JOIN operation owner ON owner.id=receipt.retired_by_operation_id
		WHERE receipt.request_id=? AND receipt.original_local_release_id=? AND receipt.local_release_id IS NULL
		AND receipt.response='{"proof":"target"}'::jsonb AND owner.id=? AND owner.state='succeeded'
	) AND NOT EXISTS (SELECT 1 FROM local_release WHERE id=?), EXISTS (
		SELECT 1 FROM manual_matching_receipt WHERE request_id=? AND local_release_id=?
		AND retired_by_operation_id IS NULL AND response='{"proof":"foreign"}'::jsonb
	)`, request, target, operationID, target, foreignRequest, foreign).
		Scan(ctx, &retainedProof, &retainedForeign); err != nil || !retainedProof || !retainedForeign {
		t.Fatalf("retirement retained target proof=%t retained foreign receipt=%t err=%v", retainedProof, retainedForeign, err)
	}
}
