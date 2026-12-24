//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestNewGenerationSupersedesOnlyUninstalledFailedProviderRefresh(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := pendingPublicationFixture(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := repo.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	input := publicationProviderTagFixture(t)
	old := input.ProviderTags.Current
	target := "refreshed.mka"
	input.ProviderTags.Refresh = &PublicationProviderTagRefresh{
		ObservedGeneration: 1, TargetRelativePath: target, PathTemplate: "{title}",
		DeltaDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	frozen, err := json.Marshal(input)
	if err != nil || input.Validate() != nil {
		t.Fatalf("invalid refresh fixture: %v, %v", err, input.Validate())
	}
	exec(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
		ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,?,'{}','{}','{}','{}',1,now())`, position, epoch, old.Generation, old.RelativePath)
	seedLocalNoopAuthority(t, ctx, repo.db, epoch, position, old.Generation)
	request := func() {
		t.Helper()
		if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{musicbrainzMetadataReconciliationScope})
		}); err != nil {
			t.Fatal(err)
		}
	}
	request()
	operation, candidate := uuid.New(), uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,safe_error,finished_at)
		VALUES (?,'publish_track_v1','failed','failed',
		jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','rewrite'),
		'rewrite fixture failed',now())`, operation, position, epoch)
	exec(`INSERT INTO track_publication_attempt(operation_id,position_id,epoch,expected_generation,
		candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
		VALUES (?,?,?,?,?,'rewrite','preparing',?::jsonb,'{}')`, operation, position, epoch, old.Generation, candidate, string(frozen))
	writeClaim := func(path string, generation uuid.UUID) {
		t.Helper()
		id, digest := uuid.New(), sha256.Sum256([]byte(path))
		exec(`INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
			VALUES (?,?,?,?,?,'file',?)`, id, epoch, digest[:], path, path, position)
		exec(`INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?,?,?)`, id, position, generation)
	}
	writeClaim(old.RelativePath, old.Generation)
	writeClaim(target, candidate)
	read := func() *PendingPublicationUpdate {
		t.Helper()
		pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position)
		if err != nil {
			t.Fatal(err)
		}
		return pending
	}
	if guard := read(); guard != nil {
		t.Fatalf("same-generation failure must not replenish the retry budget: %+v", guard)
	}
	request()
	guard := read()
	if guard == nil || guard.SupersededRefreshID != operation || guard.ObservedGeneration != 2 {
		t.Fatalf("new generation did not wake the supersedable refresh: %+v", guard)
	}
	started := input.Clone()
	started.ProviderTags.Refresh.ObservedGeneration = 2
	exec(`UPDATE track_publication_attempt SET execution_start=?::jsonb WHERE operation_id=?`,
		string(mustPublicationJSON(CurrentPublicationExecutionStart{Version: 1, Inputs: started})), operation)
	if pending := read(); pending != nil {
		t.Fatalf("generation already attempted at worker start must not replenish the retry budget: %+v", pending)
	}
	if facts, err := repo.ReadPublicationReconciliationSnapshot(ctx, *guard); facts != nil || err != nil {
		t.Fatalf("stale hint retired a refresh that already attempted this generation: %+v, %v", facts, err)
	}
	request()
	guard = read()
	if guard == nil || guard.SupersededRefreshID != operation || guard.ObservedGeneration != 3 {
		t.Fatalf("newer generation did not wake failed worker-start plan: %+v", guard)
	}
	exec(`UPDATE track_publication_attempt SET prepared_candidate=jsonb_build_object(
		'output_path','fixture','directory_name',?::text,'file_name','candidate.mka','result','{}'::jsonb,
		'inputs_digest',repeat('0',64)) WHERE operation_id=?`, uuid.New().String(), operation)
	if pending := read(); pending != nil {
		t.Fatalf("a receipt with possible filesystem effects must block new admission: %+v", pending)
	}
	if facts, err := repo.ReadPublicationReconciliationSnapshot(ctx, *guard); facts != nil || err != nil {
		t.Fatalf("stale hint retired a prepared receipt: %+v, %v", facts, err)
	}

	// Restore the no-handoff case, e.g. a preparation that exhausted retries.
	exec(`UPDATE track_publication_attempt SET prepared_candidate=NULL WHERE operation_id=?`, operation)
	facts, err := repo.ReadPublicationReconciliationSnapshot(ctx, *guard)
	if err != nil || facts == nil || !facts.HasCurrentPublication || facts.RequestedGeneration != 3 {
		t.Fatalf("supersession did not expose current facts: %+v, %v", facts, err)
	}
	var currentClaim, candidateClaim bool
	if err := repo.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_namespace_claim WHERE relative_path=?),
		EXISTS(SELECT 1 FROM publication_namespace_claim WHERE relative_path=?)`, old.RelativePath, target).
		Scan(ctx, &currentClaim, &candidateClaim); err != nil || !currentClaim || candidateClaim {
		t.Fatalf("supersession claim ownership: CURRENT=%t obsolete=%t error=%v", currentClaim, candidateClaim, err)
	}
	if pending := read(); pending == nil || pending.SupersededRefreshID != uuid.Nil || pending.ObservedGeneration != 3 {
		t.Fatalf("supersession acknowledged or masked the newer work: %+v", pending)
	}
}
