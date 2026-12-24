//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestLibraryDeletionSettlementLocksExactDependenciesPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	initializeRiver(t, ctx, db)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	repository := NewSetupManagerRepository(db)
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	sharedRecording, unrelatedRecording := uuid.New(), uuid.New()
	type target struct {
		release  uuid.UUID
		position uuid.UUID
		guard    LibraryDeletionDeliveryGuard
	}
	root := t.TempDir()
	seed := func(recording uuid.UUID) target {
		t.Helper()
		release, artist, track := uuid.New(), uuid.New(), uuid.New()
		position, generation, claim := uuid.New(), uuid.New(), uuid.New()
		relativePath := position.String() + ".flac"
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			for _, statement := range []struct {
				query string
				args  []any
			}{
				{`INSERT INTO local_recording(id,title) VALUES (?,'recording') ON CONFLICT (id) DO NOTHING`, []any{recording}},
				{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
				{`INSERT INTO release_medium(release_id,medium) VALUES (?,0)`, []any{release}},
				{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
				{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'artist')`, []any{release, artist}},
				{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
				{`INSERT INTO release_track(id,release_id,position,track_id,recording_id) VALUES (?,?,0,?,?)`, []any{position, release, track, recording}},
			} {
				if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		exec(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,?,'{"version":1,"identity":{"size_bytes":11,"mtime":20}}','{}','{}','{}',1,now())`, position, epoch, generation, relativePath)
		exec(`INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
			VALUES (?,?,?::bytea,?,?,'file',?)`, claim, epoch, publicationNamespaceKeyDigest(relativePath), relativePath, relativePath, position)
		exec(`INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?,?,?)`, claim, position, generation)
		return target{release: release, position: position}
	}
	first, second, unrelated := seed(sharedRecording), seed(sharedRecording), seed(unrelatedRecording)
	testpostgres.SeedCatalogRevisions(t, db)
	testpostgres.SeedCatalogRevisions(t, db)
	start := func(target *target) {
		t.Helper()
		preview, err := repository.PreviewLibraryDeletion(ctx, "release", target.release, uuid.Nil)
		if err != nil || len(preview.Publications) != 1 {
			t.Fatalf("preview = %+v, %v", preview, err)
		}
		publication := preview.Publications[0]
		size, mtime := int64(11), int64(20)
		raw, err := json.Marshal(LibraryDeletionPublicationWitness{
			PositionID: target.position, Epoch: epoch, Generation: publication.Generation,
			RelativePath: publication.RelativePath, OutputRoot: root, NativePath: filepath.Join(root, publication.RelativePath),
			FileSize: &size, ModifiedAt: &mtime,
		})
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(preview.ScopeDigest + uuid.NewString()))
		confirmation := hex.EncodeToString(digest[:])
		id, err := LibraryDeletionOperationID(confirmation)
		if err != nil {
			t.Fatal(err)
		}
		operation, err := repository.AdmitLibraryDeletionOperation(ctx, id, confirmation, time.Now().Add(time.Minute), preview, []json.RawMessage{raw}, client, nil)
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *operation.RiverJobID)
		target.guard = LibraryDeletionDeliveryGuard{
			OperationID: operation.ID, ApplicationAttempt: operation.Attempt, RiverJobID: *operation.RiverJobID,
			RiverAttempt: 1, ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: uuid.NewString(),
		}
		outcome, err := repository.ClaimLibraryDeletionDelivery(ctx, target.guard)
		if err != nil || outcome != LibraryDeletionDeliveryAcquired {
			t.Fatalf("claim = %q, %v", outcome, err)
		}
	}
	start(&first)
	start(&second)

	// Force both overlapping settlements to wait for the same recording. Their
	// own positions must still be free; locking either one first can deadlock
	// after the winner on the recording tries to lock the other's survivor.
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Commit below normally releases this transaction; a test failure must
		// also release it so any in-flight database calls can finish.
		_ = holder.Rollback()
	}()
	if _, err := holder.ExecContext(ctx, `SELECT id FROM local_recording WHERE id=? FOR UPDATE`, sharedRecording); err != nil {
		t.Fatal(err)
	}
	entered := make(chan uuid.UUID, 2)
	releaseCallbacks := make(chan struct{})
	settle := func(target target, callback func(context.Context, json.RawMessage) error) error {
		ok, err := repository.SettleLibraryDeletionPublication(ctx, target.guard, target.position, callback)
		if err != nil {
			return fmt.Errorf("settle %s: %w", target.position, err)
		}
		if !ok {
			return fmt.Errorf("settle %s: delivery did not settle", target.position)
		}
		return nil
	}
	done := make(chan error, 2)
	for _, target := range []target{first, second} {
		go func() {
			done <- settle(target, func(ctx context.Context, _ json.RawMessage) error {
				entered <- target.position
				select {
				case <-releaseCallbacks:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}()
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting int
		if err := db.NewRaw(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE ?`,
			`SELECT id FROM local_recording WHERE id IN (%`+sharedRecording.String()+`%`).Scan(ctx, &waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		select {
		case <-ticker.C:
		case err := <-done:
			t.Fatalf("settlement returned before recording lock was released: %v", err)
		case <-ctx.Done():
			t.Fatalf("wait for two recording lock waiters: %v", ctx.Err())
		}
	}
	exec(`SELECT id FROM release_track WHERE id IN (?,?) ORDER BY id FOR UPDATE NOWAIT`, first.position, second.position)
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("settlement returned without entering callback: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	start(&unrelated)
	if err := settle(unrelated, func(context.Context, json.RawMessage) error { return nil }); err != nil {
		t.Fatalf("unrelated settlement could not finish while the first callback was held: %v", err)
	}
	select {
	case position := <-entered:
		t.Fatalf("overlapping callback entered concurrently: %s", position)
	default:
	}
	close(releaseCallbacks)
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if finalized, err := repository.FinalizeLibraryDeletion(ctx, first.guard); err != nil || !finalized {
		t.Fatalf("finalize first release = %t, %v", finalized, err)
	}
	if finalized, err := repository.FinalizeLibraryDeletion(ctx, second.guard); !errors.Is(err, ErrLibraryDeletionConflict) || finalized {
		t.Fatalf("finalize second release with a changed survivor set = %t, %v", finalized, err)
	}
	var positions []uuid.UUID
	if err := db.NewRaw(`SELECT p.id FROM release_track p JOIN local_recording r ON r.id=p.recording_id
		WHERE r.id=?`, sharedRecording).Scan(ctx, &positions); err != nil || len(positions) != 1 || positions[0] != second.position {
		t.Fatalf("shared recording did not retain its last position: positions=%v, err=%v", positions, err)
	}
	preview, err := repository.PreviewLibraryDeletion(ctx, "release", second.release, uuid.Nil)
	if err != nil || len(preview.RecordingIDs) != 1 || preview.RecordingIDs[0] != sharedRecording {
		t.Fatalf("fresh preview did not include the newly orphanable recording: recordings=%v, err=%v", preview.RecordingIDs, err)
	}
}
