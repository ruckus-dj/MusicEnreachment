//go:build integration

package persistence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzMergeAllowsOwnerPositionAttemptAndSourceChangesPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	owner, release, track, position := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	variant, otherVariant, standalone := uuid.New(), uuid.New(), uuid.New()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
			{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{position, release, track}},
		} {
			if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
				return err
			}
		}
		if err := seedRecordingCreditBaselineTx(ctx, tx, position, track, "Recording", "Artist"); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT recording_id FROM release_track WHERE id=?`, position).Scan(ctx, &owner)
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO media_variant(id,size_bytes) VALUES (?,1),(?,2),(?,3)`, variant, otherVariant, standalone)
	const insertSource = `INSERT INTO track_source(id,track_id,media_variant_id,decision_method) VALUES (?,?,?,'manual')`
	association := uuid.New()
	exec(insertSource, association, track, variant)
	primary := seedMusicBrainzRecordingMerge(t, ctx, db, source, owner)
	unrelated := seedMusicBrainzRecordingMerge(t, ctx, db, source, uuid.Nil)
	writeOne := func(ctx context.Context, tx bun.Tx, query string, args ...any) error {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("wrote %d rows, want 1: %s", n, query)
		}
		return nil
	}
	const updateVariantSize = `UPDATE media_variant SET size_bytes=? WHERE id=? AND size_bytes=1`

	// Pause after the variant validation statement, before admission resumes.
	// Deleting the unreferenced variant would block even on a validation key
	// share lock. Keep the affected variant write open through the merge.
	injected := errors.New("roll back binding move")
	rollbackSource := errors.New("roll back provisional source writes")
	var ran bool
	var mergeErr error
	validation := db.WithQueryHook(mergeHoldVariantValidationHook{after: func(ctx context.Context) {
		ran = true
		mergeCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		err := db.RunInTx(mergeCtx, nil, func(ctx context.Context, tx bun.Tx) error {
			var deleted uuid.UUID
			if err := tx.NewRaw(`DELETE FROM media_variant WHERE id=? AND size_bytes=3 RETURNING id`, standalone).
				Scan(ctx, &deleted); err != nil || deleted != standalone {
				return fmt.Errorf("delete unreferenced variant during validation: id=%s, err=%w", deleted, err)
			}
			if err := writeOne(ctx, tx, updateVariantSize, 4, variant); err != nil {
				return fmt.Errorf("update associated variant during validation: %w", err)
			}
			conflict, err := repo.acceptMusicBrainzMerge(ctx, primary, func(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
				if conflict, err := moveMusicBrainzRecordingBinding(ctx, tx, merge); conflict != "" || err != nil {
					return conflict, err
				}
				return "", injected
			})
			if conflict != "" || !errors.Is(err, injected) {
				return fmt.Errorf("merge during variant validation: conflict=%q, err=%w", conflict, err)
			}
			return rollbackSource
		})
		if !errors.Is(err, rollbackSource) {
			mergeErr = fmt.Errorf("source writer did not reach rollback during variant validation: %w", err)
		}
	}})
	if err := validation.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		return validateMatchingLocalRecheckHoldVariants(ctx, tx, []uuid.UUID{variant, variant, otherVariant, standalone})
	}); err != nil {
		t.Fatal(err)
	}
	if !ran || mergeErr != nil {
		t.Fatalf("merge did not reach rollback during variant validation: ran=%v, err=%v", ran, mergeErr)
	}
	var restored bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM media_variant WHERE id=? AND size_bytes=3)`, standalone).
		Scan(ctx, &restored); err != nil || !restored {
		t.Fatalf("standalone variant deletion escaped rollback: restored=%v, err=%v", restored, err)
	}
	var oldBound, redirectUnchanged, aliased bool
	if err := db.NewRaw(`SELECT
		EXISTS (SELECT 1 FROM provider_local_recording b JOIN provider_recording r ON r.id=b.provider_recording_id
			WHERE b.provider_id=? AND b.local_recording_id=? AND r.provider_key=?),
		EXISTS (SELECT 1 FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=?
			AND status='replacement_pending' AND merge_conflict_reason IS NULL),
		EXISTS (SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='recording' AND old_mbid=?)`,
		source.ProviderID, owner, primary.OldMBID, source.ID, primary.OldMBID, source.ProviderID, primary.OldMBID).
		Scan(ctx, &oldBound, &redirectUnchanged, &aliased); err != nil || !oldBound || !redirectUnchanged || aliased {
		t.Fatalf("failed merge escaped rollback: old bound=%v redirect unchanged=%v alias=%v err=%v",
			oldBound, redirectUnchanged, aliased, err)
	}

	// This position shares the recording owner, not a provider track.
	// Neither its first attempt nor an unrelated merge on the same provider
	// source should wait for this merge to finish.
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	operation := uuid.New()
	insertFirstAttempt := func(ctx context.Context) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='300ms'`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'publish_track_v1','queued','queued',
				jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'))`, operation, position, epoch); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
				(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
				VALUES (?,?,?,?,'audio','queued','{}','{}')`, operation, position, epoch, uuid.New())
			return err
		})
	}
	if conflict, err := repo.acceptMusicBrainzMerge(ctx, primary, func(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
		otherCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		if conflict, err := repo.acceptMusicBrainzMerge(otherCtx, unrelated, moveMusicBrainzRecordingBinding); err != nil || conflict != "" {
			return "", fmt.Errorf("unrelated merge while first merge is open: conflict=%q, err=%w", conflict, err)
		}
		if err := insertFirstAttempt(otherCtx); err != nil {
			return "", fmt.Errorf("first attempt while affected merge is open: %w", err)
		}
		// In the reverse order, a source writer can update an existing association
		// and variant, add another source, and validate both variants.
		if err := db.RunInTx(otherCtx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := writeOne(ctx, tx, `UPDATE track_source SET compatible=false WHERE id=? AND compatible`, association); err != nil {
				return err
			}
			if err := writeOne(ctx, tx, updateVariantSize, 5, variant); err != nil {
				return err
			}
			if err := writeOne(ctx, tx, insertSource, uuid.New(), track, otherVariant); err != nil {
				return err
			}
			return validateMatchingLocalRecheckHoldVariants(ctx, tx, []uuid.UUID{variant, otherVariant})
		}); err != nil {
			return "", fmt.Errorf("source writer while affected merge is open: %w", err)
		}
		return moveMusicBrainzRecordingBinding(ctx, tx, merge)
	}); err != nil || conflict != "" {
		t.Fatalf("accept fenced merge: conflict=%q, err=%v", conflict, err)
	}
	var retained bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM track_publication_attempt a
		JOIN publication_reconciliation_request r ON r.output_epoch=a.epoch AND r.position_id=a.position_id
		JOIN publication_reconciliation_dirty_scope d ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id
		WHERE a.operation_id=? AND a.position_id=? AND a.epoch=? AND a.phase='queued'
		  AND d.scope='binding_change' AND d.generation=r.requested_generation
		  AND r.requested_generation>r.reconciled_generation
	)`, operation, position, epoch).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("merge lost concurrent first attempt or newer demand: retained=%v err=%v", retained, err)
	}
}

type mergeHoldVariantValidationHook struct {
	after func(context.Context)
}

func (mergeHoldVariantValidationHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook mergeHoldVariantValidationHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if event.Err == nil && strings.Contains(event.Query, "FROM media_variant WHERE id=ANY(") {
		hook.after(ctx)
	}
}

// A retained first attempt owns its frozen output, not the underlying binding.
// The merge must leave that attempt alone and persist catch-up demand atomically.
func TestMusicBrainzRecordingMergeWithRetainedFirstAttemptPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	release, track, position := uuid.New(), uuid.New(), uuid.New()
	var owner uuid.UUID
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
			{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{position, release, track}},
		} {
			if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
				return err
			}
		}
		if err := seedRecordingCreditBaselineTx(ctx, tx, position, track, "Recording", "Artist"); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT recording_id FROM release_track WHERE id=?`, position).Scan(ctx, &owner)
	}); err != nil {
		t.Fatal(err)
	}
	merge := seedMusicBrainzRecordingMerge(t, ctx, db, source, owner)
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	operation, candidate := uuid.New(), uuid.New()
	client := newSourceRepublishRiverClient(t, ctx, db)
	var jobID int64
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		job, err := client.InsertTx(ctx, tx.Tx, publication.TrackArgs{OperationID: operation}, nil)
		if err != nil {
			return err
		}
		jobID = job.Job.ID
		if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, jobID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,river_job_id,attempt,input_snapshot)
			VALUES (?,'publish_track_v1','running','running',?,1,
			jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'))`,
			operation, jobID, position, epoch); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			VALUES (?,?,?,?,'audio','queued','{}','{}')`, operation, position, epoch, candidate)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var operationBefore, jobBefore string
	if err := db.NewRaw(`SELECT to_jsonb(o)::text,to_jsonb(j)::text FROM operation o JOIN river_job j ON j.id=o.river_job_id WHERE o.id=?`,
		operation).Scan(ctx, &operationBefore, &jobBefore); err != nil {
		t.Fatal(err)
	}

	// Force failure after the binding move, and verify that neither the binding
	// nor reconciliation demand escapes its transaction.
	injected := errors.New("rollback after binding move")
	_, err := repo.acceptMusicBrainzMerge(ctx, merge, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
		conflict, err := moveMusicBrainzRecordingBinding(ctx, tx, state)
		if err != nil || conflict != "" {
			return conflict, err
		}
		return "", injected
	})
	if !errors.Is(err, injected) {
		t.Fatalf("merge with retained attempt did not reach binding move: %v", err)
	}
	var oldBound bool
	var requests int
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_local_recording b JOIN provider_recording r ON r.id=b.provider_recording_id
		WHERE b.provider_id=? AND b.local_recording_id=? AND r.provider_key=?),
		(SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?)`,
		source.ProviderID, owner, merge.OldMBID, epoch, position).Scan(ctx, &oldBound, &requests); err != nil || !oldBound || requests != 0 {
		t.Fatalf("failed merge escaped transaction: old binding=%v requests=%d err=%v", oldBound, requests, err)
	}

	writerCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if conflict, err := repo.acceptMusicBrainzMerge(writerCtx, merge, moveMusicBrainzRecordingBinding); err != nil || conflict != "" {
		t.Fatalf("merge while first attempt is retained: conflict=%q err=%v", conflict, err)
	}
	var generation, dirtyGeneration int64
	var requiresCurrent bool
	if err := db.NewRaw(`SELECT r.requested_generation,r.requires_current,d.generation
		FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d
		ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id AND d.scope='binding_change'
		WHERE r.output_epoch=? AND r.position_id=?`, epoch, position).
		Scan(ctx, &generation, &requiresCurrent, &dirtyGeneration); err != nil || generation != 1 || dirtyGeneration != generation || requiresCurrent {
		t.Fatalf("missing visible binding demand: generation=%d dirty=%d requires_current=%v err=%v", generation, dirtyGeneration, requiresCurrent, err)
	}
	var operations, attempts int
	var retainedCandidate uuid.UUID
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM operation), count(*), min(candidate_generation::text)::uuid
		FROM track_publication_attempt WHERE operation_id=? AND position_id=? AND epoch=?`,
		operation, position, epoch).Scan(ctx, &operations, &attempts, &retainedCandidate); err != nil || operations != 1 || attempts != 1 || retainedCandidate != candidate {
		t.Fatalf("merge changed retained operation: operations=%d attempts=%d candidate=%s err=%v", operations, attempts, retainedCandidate, err)
	}
	var operationAfter, jobAfter string
	if err := db.NewRaw(`SELECT to_jsonb(o)::text,to_jsonb(j)::text FROM operation o JOIN river_job j ON j.id=o.river_job_id WHERE o.id=?`,
		operation).Scan(ctx, &operationAfter, &jobAfter); err != nil || operationAfter != operationBefore || jobAfter != jobBefore {
		t.Fatalf("merge changed running operation or River delivery: operation unchanged=%v job unchanged=%v err=%v",
			operationAfter == operationBefore, jobAfter == jobBefore, err)
	}
	// An already accepted merge must not signal the same change a second time.
	_, _ = repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding)
	var replayGeneration int64
	if err := db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`,
		epoch, position).Scan(ctx, &replayGeneration); err != nil || replayGeneration != generation {
		t.Fatalf("unchanged replay signaled work: generation=%d err=%v", replayGeneration, err)
	}
}

func musicBrainzMergeTestExec(t *testing.T, ctx context.Context, db *bun.DB) func(string, ...any) {
	t.Helper()
	return func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func seedMusicBrainzMergeSource(t *testing.T, ctx context.Context, db *bun.DB) (*ProviderCacheRepository, ProviderSource) {
	t.Helper()
	repo := NewProviderCacheRepository(db)
	source := ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "merge-fence",
		Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "merge-fence"}
	if err := repo.CreateProvider(ctx, &Provider{ID: source.ProviderID, Code: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	musicBrainzMergeTestExec(t, ctx, db)(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	return repo, source
}

func seedMusicBrainzRecordingMerge(t *testing.T, ctx context.Context, db *bun.DB, source ProviderSource, owner uuid.UUID) musicBrainzMerge {
	t.Helper()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	old, target, oldID := uuid.NewString(), uuid.NewString(), uuid.New()
	hash := bytes.Repeat([]byte{1}, 32)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'old'),(?,?,?,'target')`,
		oldID, source.ProviderID, old, uuid.New(), source.ProviderID, target)
	if owner != uuid.Nil {
		exec(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method)
			VALUES (?,?,?,'manual')`, source.ProviderID, oldID, owner)
	}
	exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,
		replacement_mbid,generation,fetch_order,observed_at) VALUES (?,?,'recording',?,'replacement_pending',?,1,1,now())`,
		source.ID, source.ConfigurationIdentity, old, target)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,raw_source,authority,
		complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'recording',?,'target',jsonb_build_object('id',?::text),3,true,1,1,now())`, source.ID, source.ProviderID, target, target)
	exec(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order,
		accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
		VALUES (?,?,?,jsonb_build_object('id',?::text),now(),1,1,1,?,?)`, source.ID, source.ProviderID, "recording-lookup:"+target, target, hash, source.ConfigurationIdentity)
	return musicBrainzMerge{Source: source, Kind: "recording", OldMBID: old, TargetMBID: target,
		IssueFetchOrder: 1, TargetContentRevision: 1, TargetAcceptedGeneration: 1, TargetPayloadSHA256: hash}
}
