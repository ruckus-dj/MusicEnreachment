//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type libraryDeletionInsertThenFail struct {
	RiverInserter
	err error
}

func (inserter libraryDeletionInsertThenFail) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, options *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if _, err := inserter.RiverInserter.InsertTx(ctx, tx, args, options); err != nil {
		return nil, err
	}
	return nil, inserter.err
}

func TestLibraryDeletionPreservesSharedNamespaceAndPublicationScopePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := NewSetupManagerRepository(db)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatalf("create real River client: %v", err)
	}

	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	targetRelease, foreignRelease := uuid.New(), uuid.New()
	targetPosition, targetSharedPosition, foreignPosition := uuid.New(), uuid.New(), uuid.New()
	survivorPosition := uuid.New()
	targetTrack, foreignTrack := uuid.New(), uuid.New()
	targetRecording, sharedRecording := uuid.New(), uuid.New()
	artistID, foreignPrimaryArtistID := uuid.New(), uuid.New()
	providerID, providerReleaseID, providerRecordingID, providerTrackID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	targetVariant, sharedVariant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	targetSourceID, sharedSourceID := uuid.New(), uuid.New()
	targetGeneration, foreignGeneration := uuid.New(), uuid.New()
	sharedDirectoryClaim, targetFileClaim, foreignFileClaim := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, query := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO local_release(id,title) VALUES (?,?)`, []any{targetRelease, "deletion target"}},
			{`INSERT INTO local_release(id,title) VALUES (?,?)`, []any{foreignRelease, "foreign release"}},
			{`INSERT INTO release_medium(release_id,medium) VALUES (?,0),(?,0)`, []any{targetRelease, foreignRelease}},
			{`INSERT INTO local_track(id,title) VALUES (?,?)`, []any{targetTrack, "target track"}},
			{`INSERT INTO local_track(id,title) VALUES (?,?)`, []any{foreignTrack, "foreign track"}},
			{`INSERT INTO local_recording(id,title) VALUES (?,?)`, []any{targetRecording, "target recording"}},
			{`INSERT INTO local_recording(id,title) VALUES (?,?)`, []any{sharedRecording, "shared recording"}},
			{`INSERT INTO release_track(id,release_id,position,track_id,recording_id) VALUES (?,?,0,?,?)`, []any{targetPosition, targetRelease, targetTrack, targetRecording}},
			{`INSERT INTO release_track(id,release_id,position,track_id,recording_id) VALUES (?,?,1,?,?)`, []any{targetSharedPosition, targetRelease, foreignTrack, sharedRecording}},
			{`INSERT INTO release_track(id,release_id,position,track_id,recording_id) VALUES (?,?,0,?,?)`, []any{foreignPosition, foreignRelease, foreignTrack, sharedRecording}},
			{`INSERT INTO local_artist(id,name) VALUES (?, 'retained artist')`, []any{artistID}},
			{`INSERT INTO local_artist(id,name) VALUES (?, 'foreign primary artist')`, []any{foreignPrimaryArtistID}},
			{`UPDATE local_release SET primary_artist_id=? WHERE id=?`, []any{foreignPrimaryArtistID, foreignRelease}},
			{`INSERT INTO track_artist(track_id,position,artist_id,name) VALUES (?,0,?,'retained artist')`, []any{foreignTrack, artistID}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'retained artist')`, []any{targetRelease, artistID}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'retained artist')`, []any{foreignRelease, artistID}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,1,?,'foreign primary artist')`, []any{foreignRelease, foreignPrimaryArtistID}},
			{`INSERT INTO provider(id,code) VALUES (?, 'deletion-test')`, []any{providerID}},
			{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?, 'release-key','provider release')`, []any{providerReleaseID, providerID}},
			{`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?, 'recording-key','provider recording')`, []any{providerRecordingID, providerID}},
			{`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,0,0,'1')`, []any{providerTrackID, providerID, providerReleaseID, providerRecordingID}},
			{testpostgres.ManualBindingSQL("track", 1), []any{providerID, providerTrackID, targetTrack}},
			{testpostgres.ManualBindingSQL("recording", 1), []any{providerID, providerRecordingID, targetRecording}},
			{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256')`, []any{targetVariant}},
			{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256')`, []any{sharedVariant}},
			{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata) VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, []any{targetSourceID, targetTrack, targetVariant}},
			{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata) VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, []any{sharedSourceID, foreignTrack, sharedVariant}},
			{testpostgres.PublicationSourceCTE + `INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'root/target.flac','{"version":1,"identity":{"size_bytes":11,"mtime":20}}','{}','{}','{}',1,now())`, []any{targetPosition, epoch, targetGeneration}},
			{testpostgres.PublicationSourceCTE + `INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'root/foreign.flac','{"version":1,"identity":{"size_bytes":12,"mtime":20}}','{}','{}','{}',1,now())`, []any{foreignPosition, epoch, foreignGeneration}},
		} {
			if _, err := tx.ExecContext(ctx, query.sql, query.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed deletion fixture: %v", err)
	}
	insertNamespaceClaim := func(id uuid.UUID, key, relative, kind string, owner *uuid.UUID, scope *string) {
		t.Helper()
		var ownerValue, scopeValue any
		if owner != nil {
			ownerValue = *owner
		}
		if scope != nil {
			scopeValue = *scope
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id,directory_scope_key)
			VALUES (?,?,?::bytea,?,?,?, ?,?)`, id, epoch, publicationNamespaceKeyDigest(key), key, relative, kind, ownerValue, scopeValue); err != nil {
			t.Fatalf("seed namespace claim %q: %v", key, err)
		}
	}
	insertReservation := func(claimID, positionID, generation uuid.UUID) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?,?,?)`, claimID, positionID, generation); err != nil {
			t.Fatalf("seed namespace reservation: %v", err)
		}
	}
	directoryScope := "root"
	insertNamespaceClaim(sharedDirectoryClaim, "root", "root", "dir", nil, &directoryScope)
	insertReservation(sharedDirectoryClaim, targetPosition, targetGeneration)
	insertReservation(sharedDirectoryClaim, foreignPosition, foreignGeneration)
	insertNamespaceClaim(targetFileClaim, "root/target.flac", "root/target.flac", "file", &targetPosition, nil)
	insertReservation(targetFileClaim, targetPosition, targetGeneration)
	insertNamespaceClaim(foreignFileClaim, "root/foreign.flac", "root/foreign.flac", "file", &foreignPosition, nil)
	insertReservation(foreignFileClaim, foreignPosition, foreignGeneration)

	admitAndClaim := func(kind string, releaseID, positionID uuid.UUID, rollbackInsert bool) LibraryDeletionDeliveryGuard {
		t.Helper()
		testpostgres.SeedCatalogRevisions(t, db)
		preview, err := repository.PreviewLibraryDeletion(ctx, kind, releaseID, positionID)
		if err != nil {
			t.Fatalf("preview %s deletion: %v", kind, err)
		}
		if kind == "release" && (preview.RecordingCount != 1 || len(preview.RecordingIDs) != 1 || preview.RecordingIDs[0] != targetRecording) {
			t.Fatalf("release preview orphan recordings = %v (%d), want only %s", preview.RecordingIDs, preview.RecordingCount, targetRecording)
		}
		publications := make([]TrackPublication, 0, 1)
		if len(preview.Scope.PublicationIDs) > 0 {
			if err := db.NewSelect().Model(&publications).Where("position_id IN (?)", bun.In(preview.Scope.PublicationIDs)).Order("position_id").Scan(ctx); err != nil {
				t.Fatalf("read deletion witness source: %v", err)
			}
		}
		witnesses := make([]json.RawMessage, 0, len(publications))
		root := t.TempDir()
		for _, publication := range publications {
			var ownership PublicationCurrentOwnership
			if err := decodeStrictJSON(publication.Ownership, &ownership); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(LibraryDeletionPublicationWitness{
				PositionID: publication.PositionID, Epoch: publication.Epoch, Generation: publication.Generation,
				RelativePath: publication.RelativePath, OutputRoot: root, NativePath: filepath.Join(root, filepath.FromSlash(publication.RelativePath)),
				FileSize: ownership.Identity.SizeBytes, ModifiedAt: ownership.Identity.MTime,
			})
			if err != nil {
				t.Fatal(err)
			}
			witnesses = append(witnesses, raw)
		}
		nonce := uuid.NewString()
		digestBytes := sha256.Sum256([]byte(preview.ScopeDigest + nonce))
		confirmationDigest := hex.EncodeToString(digestBytes[:])
		operationID, err := LibraryDeletionOperationID(confirmationDigest)
		if err != nil {
			t.Fatal(err)
		}
		expiresAt := time.Now().Add(time.Minute)
		if rollbackInsert {
			insertFailure := errors.New("injected failure after real River insert")
			if _, err := repository.AdmitLibraryDeletionOperation(ctx, operationID, confirmationDigest, expiresAt, preview, witnesses,
				libraryDeletionInsertThenFail{RiverInserter: client, err: insertFailure}, nil); !errors.Is(err, insertFailure) {
				t.Fatalf("admission with post-insert failure returned %v", err)
			}
			var operationRows, jobRows int
			if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id=?`, operationID).Scan(ctx, &operationRows); err != nil {
				t.Fatal(err)
			}
			if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?`, LibraryDeletionOperationKind, operationID.String()).Scan(ctx, &jobRows); err != nil {
				t.Fatal(err)
			}
			if operationRows != 0 || jobRows != 0 {
				t.Fatalf("failed admission left operation/job rows: %d/%d", operationRows, jobRows)
			}
		}
		operation, err := repository.AdmitLibraryDeletionOperation(ctx, operationID, confirmationDigest, expiresAt, preview, witnesses, client, nil)
		if err != nil {
			t.Fatalf("admit %s deletion: %v", kind, err)
		}
		jobID := operation.RiverJobID
		if kind == "release" {
			if _, err := db.ExecContext(ctx, `WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,position,track_id,recording_id) VALUES (?,?,1,?,?) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, survivorPosition, foreignRelease, targetTrack, targetRecording); err != nil {
				t.Fatalf("add a survivor reference after admission: %v", err)
			}
			changedPreview, err := repository.PreviewLibraryDeletion(ctx, kind, releaseID, positionID)
			if err != nil {
				t.Fatalf("preview changed release scope: %v", err)
			}
			if changedPreview.ScopeDigest == preview.ScopeDigest {
				t.Fatal("survivor-set change did not change the deletion scope digest")
			}
			repeated, err := repository.AdmitLibraryDeletionOperation(ctx, operationID, confirmationDigest, expiresAt, changedPreview, witnesses, client, nil)
			if err != nil || repeated == nil || repeated.ID != operation.ID || repeated.RiverJobID == nil || jobID == nil || *repeated.RiverJobID != *jobID {
				t.Fatalf("resolve repeated admission after scope change: operation=%v err=%v", repeated, err)
			}
			result, err := db.ExecContext(ctx, `DELETE FROM release_track WHERE id=?`, survivorPosition)
			if err != nil {
				t.Fatalf("restore survivor reference: %v", err)
			}
			if rows, err := result.RowsAffected(); err != nil || rows != 1 {
				t.Fatalf("restore survivor reference rows=%d err=%v, want one", rows, err)
			}
		}
		repeated, err := repository.AdmitLibraryDeletionOperation(ctx, operationID, confirmationDigest, expiresAt, preview, witnesses, client, nil)
		if err != nil || repeated.ID != operation.ID || repeated.RiverJobID == nil || jobID == nil || *repeated.RiverJobID != *jobID {
			t.Fatalf("repeat %s admission: operation=%v err=%v", kind, repeated, err)
		}
		var jobsForOperation int
		if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=?`, LibraryDeletionOperationKind, operationID.String()).Scan(ctx, &jobsForOperation); err != nil {
			t.Fatal(err)
		}
		if jobsForOperation != 1 {
			t.Fatalf("repeat admission created %d River jobs, want one", jobsForOperation)
		}
		resolved, err := repository.FindLibraryDeletionConfirmation(ctx, operationID, confirmationDigest)
		if err != nil || resolved == nil || resolved.ID != operationID || resolved.RiverJobID == nil || *resolved.RiverJobID != *jobID {
			t.Fatalf("resolve repeated admission: operation=%v err=%v", resolved, err)
		}
		if operation.RiverJobID == nil {
			t.Fatal("admission did not retain the inserted River job identity")
		}
		var rawArgs []byte
		if err := db.NewRaw(`SELECT args FROM river_job WHERE id=?`, *operation.RiverJobID).Scan(ctx, &rawArgs); err != nil {
			t.Fatalf("read inserted River args: %v", err)
		}
		var jobArgs map[string]json.RawMessage
		if err := json.Unmarshal(rawArgs, &jobArgs); err != nil {
			t.Fatalf("decode inserted River args: %v", err)
		}
		if len(jobArgs) != 1 || json.Unmarshal(jobArgs["operation_id"], new(uuid.UUID)) != nil {
			t.Fatalf("River args are not the ID-only deletion payload: %s", rawArgs)
		}
		var argOperationID uuid.UUID
		if err := json.Unmarshal(jobArgs["operation_id"], &argOperationID); err != nil || argOperationID != operation.ID {
			t.Fatalf("River args operation ID = %s, want %s (err %v)", argOperationID, operation.ID, err)
		}
		if rollbackInsert {
			old, err := repository.GetOperation(ctx, operation.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *old.RiverJobID); err != nil {
				t.Fatal(err)
			}
			repository.SetRiverInserter(client)
			if changed, err := repository.RestoreMissingMaintenanceDelivery(ctx, old); err != nil || !changed {
				t.Fatalf("restore deletion delivery: changed=%t err=%v", changed, err)
			}
			operation, err = repository.GetOperation(ctx, old.ID)
			if err != nil || operation.RiverJobID == nil {
				t.Fatalf("read replacement deletion delivery: %v", err)
			}
			if *operation.RiverJobID == *old.RiverJobID || operation.Attempt != old.Attempt+1 || string(operation.InputSnapshot) != string(old.InputSnapshot) {
				t.Fatalf("replacement deletion job=%d old=%d attempt=%d old=%d same snapshot=%t",
					*operation.RiverJobID, *old.RiverJobID, operation.Attempt, old.Attempt, string(operation.InputSnapshot) == string(old.InputSnapshot))
			}
			if changed, err := repository.RestoreMissingMaintenanceDelivery(ctx, old); err != nil || changed {
				t.Fatalf("stale deletion delivery restored: changed=%t err=%v", changed, err)
			}
		}
		if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *operation.RiverJobID).Exec(ctx); err != nil {
			t.Fatalf("mark inserted River delivery running: %v", err)
		}
		guard := LibraryDeletionDeliveryGuard{
			OperationID: operation.ID, ApplicationAttempt: operation.Attempt, RiverJobID: *operation.RiverJobID,
			RiverAttempt: 1, ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: uuid.NewString(),
		}
		outcome, err := repository.ClaimLibraryDeletionDelivery(ctx, guard)
		if err != nil || outcome != LibraryDeletionDeliveryAcquired {
			t.Fatalf("claim %s deletion: outcome=%q err=%v", kind, outcome, err)
		}
		var claim PublicationExecutionClaim
		if err := db.NewSelect().Model(&claim).Where("operation_id=? AND application_attempt=?", operation.ID, operation.Attempt).Scan(ctx); err != nil {
			t.Fatalf("read inserted deletion claim: %v", err)
		}
		if !libraryDeletionClaimMatches(claim, guard) || claim.RiverJobID != *operation.RiverJobID {
			t.Fatalf("delivery claim does not bind inserted job and operation: %+v", claim)
		}
		duplicate := guard
		duplicate.ClaimUUID, duplicate.DeliveryToken = uuid.New(), uuid.NewString()
		if outcome, err := repository.ClaimLibraryDeletionDelivery(ctx, duplicate); err != nil || outcome != LibraryDeletionDeliveryAlreadyOwned {
			t.Fatalf("duplicate delivery changed a running owner: outcome=%q err=%v", outcome, err)
		}
		return guard
	}

	releaseGuard := admitAndClaim("release", targetRelease, uuid.Nil, true)
	writer := newPublicationExecutionFixtureWithDatabase(t, db, "deletion-custody")
	for _, scenario := range []struct {
		name     string
		prepared bool
		path     string
	}{
		{name: "ordinary predecessor path", path: "root/target.flac"},
		{name: "prepared predecessor canonical alias", prepared: true, path: "Root/Target.flac"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			release, want := seedDestructiveConsumerPermit(t, db, writer.guard, scenario.prepared, publicationInstallScope{
				Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: "incoming.flac", RelativePath: "incoming.flac"},
				Predecessor: &publicationInstallPredecessor{publicationInstallEndpoint: publicationInstallEndpoint{
					PositionID: writer.guard.ExpectedPositionID, CanonicalKey: "root/target.flac", RelativePath: scenario.path,
				}},
			})
			defer release()
			settled, err := repository.SettleLibraryDeletionPublication(ctx, releaseGuard, targetPosition,
				func(context.Context, json.RawMessage) error {
					t.Error("library deletion invoked native removal despite in-flight custody")
					return nil
				})
			if settled || !errors.Is(err, want) {
				t.Fatalf("settle against install custody: settled=%t err=%v", settled, err)
			}
		})
	}
	t.Run("prepared install on scoped position", func(t *testing.T) {
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE track_publication_attempt SET position_id=?, expected_generation=? WHERE operation_id=?`,
				targetPosition, targetGeneration, writer.guard.OperationID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{position_id}',to_jsonb(?::text)) WHERE id=?`,
				targetPosition.String(), writer.guard.OperationID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		guard := writer.guard
		guard.ExpectedPositionID = targetPosition
		release, want := seedDestructiveConsumerPermit(t, db, guard, true, publicationInstallScope{
			Target: publicationInstallEndpoint{PositionID: targetPosition, CanonicalKey: "incoming.flac", RelativePath: "incoming.flac"},
		})
		settled, err := repository.SettleLibraryDeletionPublication(ctx, releaseGuard, targetPosition,
			func(context.Context, json.RawMessage) error {
				t.Error("library deletion invoked native removal despite in-flight custody")
				return nil
			})
		release()
		if settled || !errors.Is(err, want) {
			t.Fatalf("settle against blocked position with prepared custody: settled=%t err=%v", settled, err)
		}
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM track_publication_attempt WHERE operation_id=?`, guard.OperationID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM operation WHERE id=?`, guard.OperationID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
	if settled, err := repository.SettleLibraryDeletionPublication(ctx, releaseGuard, targetPosition, func(context.Context, json.RawMessage) error { return nil }); err != nil || !settled {
		t.Fatalf("settle release publication: settled=%t err=%v", settled, err)
	}
	testpostgres.SeedCatalogRevisions(t, db)
	if finalized, err := repository.FinalizeLibraryDeletion(ctx, releaseGuard); err != nil || !finalized {
		t.Fatalf("finalize release deletion: finalized=%t err=%v", finalized, err)
	}
	var sharedClaims, foreignReservations, targetPositions, sharedTargetPositions, targetTracks, targetRecordings, sharedTracks, sharedRecordings int
	if err := db.NewRaw(`SELECT count(*) FROM publication_namespace_claim WHERE id=?`, sharedDirectoryClaim).Scan(ctx, &sharedClaims); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM publication_namespace_reservation WHERE namespace_claim_id=? AND position_id=? AND generation=?`, sharedDirectoryClaim, foreignPosition, foreignGeneration).Scan(ctx, &foreignReservations); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM release_track WHERE id=?`, targetPosition).Scan(ctx, &targetPositions); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM release_track WHERE id=?`, targetSharedPosition).Scan(ctx, &sharedTargetPositions); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM local_track WHERE id=?`, targetTrack).Scan(ctx, &targetTracks); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM local_recording WHERE id=?`, targetRecording).Scan(ctx, &targetRecordings); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM local_track WHERE id=?`, foreignTrack).Scan(ctx, &sharedTracks); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM local_recording WHERE id=?`, sharedRecording).Scan(ctx, &sharedRecordings); err != nil {
		t.Fatal(err)
	}
	if sharedClaims != 1 || foreignReservations != 1 || targetPositions != 0 || sharedTargetPositions != 0 || targetTracks != 0 || targetRecordings != 0 || sharedTracks != 1 || sharedRecordings != 1 {
		t.Fatalf("release deletion: shared claims=%d foreign reservations=%d target positions=%d/%d target track/recording=%d/%d shared track/recording=%d/%d", sharedClaims, foreignReservations, targetPositions, sharedTargetPositions, targetTracks, targetRecordings, sharedTracks, sharedRecordings)
	}
	var orphanTrackMappings, orphanRecordingMappings, orphanSources, retainedSource, retainedMediaVariant, retainedProviderRows, retainedProviderRecording int
	for _, check := range []struct {
		query       string
		args        []any
		destination *int
	}{
		{`SELECT count(*) FROM provider_local_track WHERE local_track_id=?`, []any{targetTrack}, &orphanTrackMappings},
		{`SELECT count(*) FROM provider_local_recording WHERE local_recording_id=?`, []any{targetRecording}, &orphanRecordingMappings},
		{`SELECT count(*) FROM track_source WHERE id=?`, []any{targetSourceID}, &orphanSources},
		{`SELECT count(*) FROM track_source WHERE id=?`, []any{sharedSourceID}, &retainedSource},
		{`SELECT count(*) FROM media_variant WHERE source_sha256 IN (?,?)`, []any{targetVariant, sharedVariant}, &retainedMediaVariant},
		{`SELECT count(*) FROM provider_release_track WHERE id=?`, []any{providerTrackID}, &retainedProviderRows},
		{`SELECT count(*) FROM provider_recording WHERE id=?`, []any{providerRecordingID}, &retainedProviderRecording},
	} {
		if err := db.NewRaw(check.query, check.args...).Scan(ctx, check.destination); err != nil {
			t.Fatal(err)
		}
	}
	if orphanTrackMappings != 0 || orphanRecordingMappings != 0 || orphanSources != 0 || retainedSource != 1 || retainedMediaVariant != 2 || retainedProviderRows != 1 || retainedProviderRecording != 1 {
		t.Fatalf("orphan cleanup/preservation: track mappings=%d recording mappings=%d orphan sources=%d retained source=%d media variants=%d provider track/recording entities=%d/%d", orphanTrackMappings, orphanRecordingMappings, orphanSources, retainedSource, retainedMediaVariant, retainedProviderRows, retainedProviderRecording)
	}

	checkReview := seedPublicationArtistReview(t, db, foreignPosition)
	publicationGuard := admitAndClaim("publication", foreignRelease, foreignPosition, false)
	checkReview(false)
	if settled, err := repository.SettleLibraryDeletionPublication(ctx, publicationGuard, foreignPosition, func(context.Context, json.RawMessage) error { return nil }); err != nil || !settled {
		t.Fatalf("settle publication-only deletion: settled=%t err=%v", settled, err)
	}
	checkReview(true)
	if finalized, err := repository.FinalizeLibraryDeletion(ctx, publicationGuard); err != nil || !finalized {
		t.Fatalf("finalize publication-only deletion: finalized=%t err=%v", finalized, err)
	}
	var retainedPositions, retainedTrackArtists, retainedReleaseArtists int
	for query, destination := range map[string]*int{
		`SELECT count(*) FROM release_track WHERE id=? AND release_id=? AND track_id=?`: &retainedPositions,
		`SELECT count(*) FROM track_artist WHERE track_id=? AND artist_id=?`:            &retainedTrackArtists,
		`SELECT count(*) FROM release_artist WHERE release_id=? AND artist_id=?`:        &retainedReleaseArtists,
	} {
		var args []any
		switch query {
		case `SELECT count(*) FROM release_track WHERE id=? AND release_id=? AND track_id=?`:
			args = []any{foreignPosition, foreignRelease, foreignTrack}
		case `SELECT count(*) FROM track_artist WHERE track_id=? AND artist_id=?`:
			args = []any{foreignTrack, artistID}
		case `SELECT count(*) FROM release_artist WHERE release_id=? AND artist_id=?`:
			args = []any{foreignRelease, artistID}
		}
		if err := db.NewRaw(query, args...).Scan(ctx, destination); err != nil {
			t.Fatal(err)
		}
	}
	if retainedPositions != 1 || retainedTrackArtists != 1 || retainedReleaseArtists != 1 {
		t.Fatalf("publication-only deletion removed library associations: position=%d track_artist=%d release_artist=%d",
			retainedPositions, retainedTrackArtists, retainedReleaseArtists)
	}

	providerOnlyArtist, guestEntity, providerOnlyEntity := uuid.New(), uuid.New(), uuid.New()
	_, artistSource := seedMusicBrainzMergeSource(t, ctx, db)
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'artist with only a provider credit')`, providerOnlyArtist)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name)
		VALUES (?,?,?,'retained artist'),(?,?,?,'artist with only a provider credit')`,
		guestEntity, artistSource.ProviderID, uuid.NewString(), providerOnlyEntity, artistSource.ProviderID, uuid.NewString())
	exec(testpostgres.ManualBindingSQL("artist", 2),
		artistSource.ProviderID, guestEntity, artistID, artistSource.ProviderID, providerOnlyEntity, providerOnlyArtist)
	creditedRelease := uuid.New()
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'credited foreign release')`,
		creditedRelease, artistSource.ProviderID, uuid.NewString())
	exec(testpostgres.ManualBindingSQL("release", 1), artistSource.ProviderID, creditedRelease, foreignRelease)
	exec(`INSERT INTO provider_source_release_artist_credit
		(provider_source_id,provider_id,release_id,position,artist_id,authority,fetch_order)
		VALUES (?,?,?,0,?,3,1),(?,?,?,1,?,3,1)`,
		artistSource.ID, artistSource.ProviderID, creditedRelease, guestEntity,
		artistSource.ID, artistSource.ProviderID, creditedRelease, providerOnlyEntity)
	artistTargetRelease, artistTargetPosition, artistTargetPosition2 := uuid.New(), uuid.New(), uuid.New()
	artistTargetGeneration, artistTargetGeneration2 := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, query := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO local_release(id,title,primary_artist_id) VALUES (?,'artist deletion target',?)`, []any{artistTargetRelease, artistID}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,position,track_id,recording_id) VALUES (?,?,0,?,?) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{artistTargetPosition, artistTargetRelease, foreignTrack, sharedRecording}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,position,track_id,recording_id) VALUES (?,?,1,?,?) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{artistTargetPosition2, artistTargetRelease, foreignTrack, sharedRecording}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'retained artist')`, []any{artistTargetRelease, artistID}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,1,?,'coartist')`, []any{artistTargetRelease, foreignPrimaryArtistID}},
		} {
			if _, err := tx.ExecContext(ctx, query.sql, query.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed artist deletion target: %v", err)
	}
	testpostgres.SeedCatalogRevisions(t, db)
	artistPreview, err := repository.PreviewLibraryDeletion(ctx, "artist", artistID, uuid.Nil)
	if err != nil {
		t.Fatalf("preview artist deletion: %v", err)
	}
	if !slices.Equal(artistPreview.Scope.ArtistReleaseIDs, []uuid.UUID{artistTargetRelease}) ||
		!slices.Equal(artistPreview.Scope.WarningReleaseIDs, []uuid.UUID{artistTargetRelease}) ||
		len(artistPreview.Scope.PublicationIDs) != 2 || !slices.Contains(artistPreview.Scope.PublicationIDs, artistTargetPosition) ||
		!slices.Contains(artistPreview.Scope.PublicationIDs, artistTargetPosition2) ||
		len(artistPreview.RecordingIDs) != 0 {
		t.Fatalf("artist preview target/warning/position/recordings = %v/%v/%v/%v", artistPreview.Scope.ArtistReleaseIDs,
			artistPreview.Scope.WarningReleaseIDs, artistPreview.Scope.PublicationIDs, artistPreview.RecordingIDs)
	}

	staleRelease, stalePosition := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title,primary_artist_id) VALUES (?,'scope expansion',?)`, staleRelease, artistID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,position,track_id,recording_id) VALUES (?,?,0,?,?) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, stalePosition, staleRelease, foreignTrack, sharedRecording).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'retained artist')`, staleRelease, artistID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatalf("seed post-preview artist release: %v", err)
	}
	staleHash := sha256.Sum256([]byte(artistPreview.ScopeDigest + uuid.NewString()))
	staleConfirmation := hex.EncodeToString(staleHash[:])
	staleOperationID, err := LibraryDeletionOperationID(staleConfirmation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdmitLibraryDeletionOperation(ctx, staleOperationID, staleConfirmation, time.Now().Add(time.Minute), artistPreview, nil, client, nil); !errors.Is(err, ErrLibraryDeletionConflict) {
		t.Fatalf("admit stale artist scope = %v, want scope conflict", err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`DELETE FROM release_artist WHERE release_id=?`, staleRelease).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`DELETE FROM release_track WHERE id=?`, stalePosition).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`DELETE FROM release_medium WHERE release_id=?`, staleRelease).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`DELETE FROM local_release WHERE id=?`, staleRelease).Exec(ctx)
		return err
	}); err != nil {
		t.Fatalf("remove post-preview artist release: %v", err)
	}
	artistRootClaim, artistFileClaim, artistFileClaim2 := uuid.New(), uuid.New(), uuid.New()
	artistRoot := "artist-root"
	insertNamespaceClaim(artistRootClaim, artistRoot, artistRoot, "dir", nil, &artistRoot)
	insertReservation(artistRootClaim, artistTargetPosition, artistTargetGeneration)
	insertReservation(artistRootClaim, artistTargetPosition2, artistTargetGeneration2)
	insertNamespaceClaim(artistFileClaim, "artist-root/one.flac", "artist-root/one.flac", "file", &artistTargetPosition, nil)
	insertReservation(artistFileClaim, artistTargetPosition, artistTargetGeneration)
	insertNamespaceClaim(artistFileClaim2, "artist-root/two.flac", "artist-root/two.flac", "file", &artistTargetPosition2, nil)
	insertReservation(artistFileClaim2, artistTargetPosition2, artistTargetGeneration2)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repository.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{artistTargetPosition}, []string{"deletion_regression"})
	}); err != nil {
		t.Fatalf("request latent reconciliation for deletion target: %v", err)
	}
	var requiresCurrent bool
	if err := db.NewRaw(`SELECT requires_current FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`,
		epoch, artistTargetPosition).Scan(ctx, &requiresCurrent); err != nil || !requiresCurrent {
		t.Fatalf("latent reconciliation requires CURRENT=%t err=%v", requiresCurrent, err)
	}
	blocked, err := libraryDeletionPositionBlocked(ctx, db, artistTargetPosition, epoch, artistTargetGeneration)
	if err != nil || blocked {
		t.Fatalf("latent reconciliation without CURRENT blocked deletion=%t err=%v", blocked, err)
	}
	for _, publication := range []struct {
		positionID uuid.UUID
		generation uuid.UUID
		path       string
		bytes      int
	}{
		{artistTargetPosition, artistTargetGeneration, "artist-root/one.flac", 13},
		{artistTargetPosition2, artistTargetGeneration2, "artist-root/two.flac", 14},
	} {
		if _, err := db.NewRaw(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,?::text,jsonb_build_object('version',1,'identity',jsonb_build_object('size_bytes',?::bigint,'mtime',20)), '{}','{}','{}',1,now())`, publication.positionID, epoch,
			publication.generation, publication.path, publication.bytes).Exec(ctx); err != nil {
			t.Fatalf("seed artist CURRENT publication %s: %v", publication.positionID, err)
		}
	}
	latentGuard, err := repository.ReadPendingPublicationUpdate(ctx, epoch, artistTargetPosition)
	if err != nil || latentGuard == nil {
		t.Fatalf("read reconciliation after CURRENT appears: %+v err=%v", latentGuard, err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		acknowledged, err := repository.AcknowledgePendingPublicationUpdateWith(ctx, tx, *latentGuard)
		if err == nil && !acknowledged {
			return errors.New("latent reconciliation was not acknowledged")
		}
		return err
	}); err != nil {
		t.Fatalf("acknowledge reconciliation after CURRENT appears: %v", err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repository.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{artistTargetPosition2}, []string{"deletion_regression"})
	}); err != nil {
		t.Fatalf("request reconciliation for deletion target: %v", err)
	}
	blocked, err = libraryDeletionPositionBlocked(ctx, db, artistTargetPosition2, epoch, artistTargetGeneration2)
	if err != nil || !blocked {
		t.Fatalf("outstanding reconciliation blocked deletion=%t err=%v", blocked, err)
	}
	oldGuard, err := repository.ReadPendingPublicationUpdate(ctx, epoch, artistTargetPosition2)
	if err != nil || oldGuard == nil {
		t.Fatalf("read deletion-target pending update=%+v err=%v", oldGuard, err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repository.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{artistTargetPosition2}, []string{"deletion_regression"})
	}); err != nil {
		t.Fatalf("request successor reconciliation: %v", err)
	}
	reconciliationGuard, err := repository.ReadPendingPublicationUpdate(ctx, epoch, artistTargetPosition2)
	if err != nil || reconciliationGuard == nil || reconciliationGuard.ObservedGeneration <= oldGuard.ObservedGeneration {
		t.Fatalf("read successor pending update=%+v err=%v", reconciliationGuard, err)
	}
	ack := func(guard PendingPublicationUpdate) bool {
		t.Helper()
		var acknowledged bool
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var err error
			acknowledged, err = repository.AcknowledgePendingPublicationUpdateWith(ctx, tx, guard)
			return err
		}); err != nil {
			t.Fatalf("acknowledge deletion-target reconciliation: %v", err)
		}
		return acknowledged
	}
	if ack(*oldGuard) || !ack(*reconciliationGuard) {
		t.Fatal("only the current pending generation may unblock deletion")
	}
	artistGuard := admitAndClaim("artist", artistID, uuid.Nil, false)
	beforeSettlement, err := repository.GetOperation(ctx, artistGuard.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct {
		name  string
		query string
	}{
		{"premature success", `UPDATE operation SET state='succeeded',finished_at=now() WHERE id=?`},
		{"residual outside confirmed scope", `UPDATE operation SET input_snapshot=jsonb_set(
			input_snapshot,'{residual_publication_ids}',jsonb_build_array('ffffffff-ffff-ffff-ffff-ffffffffffff'::text)) WHERE id=?`},
	} {
		_, err := db.ExecContext(ctx, invalid.query, artistGuard.OperationID)
		var constraint *pgconn.PgError
		if !errors.As(err, &constraint) || constraint.ConstraintName != "operation_library_deletion_residual_subset" {
			t.Fatalf("%s: expected residual scope constraint, got %v", invalid.name, err)
		}
	}
	if settled, err := repository.SettleLibraryDeletionPublication(ctx, artistGuard, artistTargetPosition, func(context.Context, json.RawMessage) error { return nil }); err != nil || !settled {
		t.Fatalf("settle first artist CURRENT publication: settled=%t err=%v", settled, err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return settleLibraryDeletionResidual(ctx, tx, artistGuard, beforeSettlement.InputSnapshot, 0)
	}); err == nil {
		t.Fatal("stale snapshot advanced residual settlement")
	}
	interrupted, err := repository.GetOperation(ctx, artistGuard.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	var sameFrozenAuthority bool
	if err := db.NewRaw(`SELECT (?::jsonb - 'residual_publication_ids') = (?::jsonb - 'residual_publication_ids')`,
		string(beforeSettlement.InputSnapshot), string(interrupted.InputSnapshot)).Scan(ctx, &sameFrozenAuthority); err != nil || !sameFrozenAuthority {
		t.Fatalf("settlement changed frozen authority: same=%t err=%v", sameFrozenAuthority, err)
	}
	if err := repository.RecoverInterruptedLibraryDeletionAtStartup(ctx, interrupted); err != nil {
		t.Fatalf("recover partially settled artist deletion: %v", err)
	}
	failedOperation, err := repository.GetOperation(ctx, artistGuard.OperationID)
	if err != nil || failedOperation.State != "failed" || failedOperation.Stage != "deletion_recovery_required" {
		t.Fatalf("read interrupted artist deletion: %+v, %v", failedOperation, err)
	}
	var retainedClaim PublicationExecutionClaim
	if err := db.NewSelect().Model(&retainedClaim).Where("operation_id=?", artistGuard.OperationID).Scan(ctx); err != nil ||
		!libraryDeletionClaimMatches(retainedClaim, artistGuard) || retainedClaim.State != "recovery_required" {
		t.Fatalf("startup recovery lost captured claim: %+v, %v", retainedClaim, err)
	}
	var failedSnapshot LibraryDeletionOperationSnapshot
	if err := decodeStrictJSON(failedOperation.InputSnapshot, &failedSnapshot); err != nil || !slices.Equal(failedSnapshot.ResidualPublicationIDs, []uuid.UUID{artistTargetPosition2}) {
		t.Fatalf("failed artist deletion residual = %v (decode error %v), want second position only", failedSnapshot.ResidualPublicationIDs, err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=? AND state='running'`, artistGuard.RiverJobID).Exec(ctx); err != nil {
		t.Fatalf("finalize failed artist River delivery: %v", err)
	}
	retriedArtistOperation, err := repository.RetryLibraryDeletionOperationAndEnqueue(ctx, artistGuard.OperationID, client)
	if err != nil {
		t.Fatalf("retry partially settled artist deletion: %v", err)
	}
	var retriedSnapshot LibraryDeletionOperationSnapshot
	if err := decodeStrictJSON(retriedArtistOperation.InputSnapshot, &retriedSnapshot); err != nil || !slices.Equal(retriedSnapshot.ResidualPublicationIDs, []uuid.UUID{artistTargetPosition2}) {
		t.Fatalf("retried artist deletion residual = %v (decode error %v), want second position only", retriedSnapshot.ResidualPublicationIDs, err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *retriedArtistOperation.RiverJobID).Exec(ctx); err != nil {
		t.Fatalf("start retried artist River delivery: %v", err)
	}
	retriedArtistGuard := LibraryDeletionDeliveryGuard{
		OperationID: retriedArtistOperation.ID, ApplicationAttempt: retriedArtistOperation.Attempt, RiverJobID: *retriedArtistOperation.RiverJobID,
		RiverAttempt: 1, ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: uuid.NewString(),
	}
	if outcome, err := repository.ClaimLibraryDeletionDelivery(ctx, retriedArtistGuard); err != nil || outcome != LibraryDeletionDeliveryAcquired {
		t.Fatalf("claim retried artist deletion: outcome=%q err=%v", outcome, err)
	}
	if settled, err := repository.SettleLibraryDeletionPublication(ctx, retriedArtistGuard, artistTargetPosition2, func(context.Context, json.RawMessage) error { return nil }); err != nil || !settled {
		t.Fatalf("settle remaining artist CURRENT publication: settled=%t err=%v", settled, err)
	}
	testpostgres.SeedCatalogRevisions(t, db)
	if finalized, err := repository.FinalizeLibraryDeletion(ctx, retriedArtistGuard); err != nil || !finalized {
		t.Fatalf("finalize artist deletion: finalized=%t err=%v", finalized, err)
	}
	var reconciliationRequests int
	if err := db.NewRaw(`SELECT count(*) FROM publication_reconciliation_request WHERE position_id IN (?,?)`, artistTargetPosition, artistTargetPosition2).Scan(ctx, &reconciliationRequests); err != nil {
		t.Fatal(err)
	}
	if reconciliationRequests != 0 {
		t.Fatalf("settled reconciliation retirement: requests=%d", reconciliationRequests)
	}
	var artistVisible, artistExists bool
	var artistTargetReleases, retainedForeignReleases, retainedForeignPositions int
	if err := db.NewRaw(`SELECT catalog_visible FROM local_artist WHERE id=?`, artistID).Scan(ctx, &artistVisible); err != nil {
		t.Fatalf("read retained technical artist: %v", err)
	}
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM local_artist WHERE id=?)`, artistID).Scan(ctx, &artistExists); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM local_release WHERE id=?`, artistTargetRelease).Scan(ctx, &artistTargetReleases); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM local_release WHERE id=? AND primary_artist_id=?`, foreignRelease, foreignPrimaryArtistID).Scan(ctx, &retainedForeignReleases); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM release_track WHERE id=? AND release_id=? AND recording_id=?`, foreignPosition, foreignRelease, sharedRecording).Scan(ctx, &retainedForeignPositions); err != nil {
		t.Fatal(err)
	}
	if !artistExists || artistVisible || artistTargetReleases != 0 || retainedForeignReleases != 1 || retainedForeignPositions != 1 {
		t.Fatalf("artist deletion result: exists=%t visible=%t target releases=%d retained foreign release/position=%d/%d",
			artistExists, artistVisible, artistTargetReleases, retainedForeignReleases, retainedForeignPositions)
	}

	var guestBindings, foreignRequests int
	if err := db.NewRaw(`SELECT count(*) FROM provider_local_artist
		WHERE provider_id=? AND provider_artist_id=? AND local_artist_id=?`,
		artistSource.ProviderID, guestEntity, artistID).Scan(ctx, &guestBindings); err != nil || guestBindings != 1 {
		t.Fatalf("hiding the guest retained %d provider bindings, want one (error %v)", guestBindings, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM publication_reconciliation_request
		WHERE position_id=?`, foreignPosition).Scan(ctx, &foreignRequests); err != nil || foreignRequests != 0 {
		t.Fatalf("hiding the guest requested %d survivor checks, want none (error %v)", foreignRequests, err)
	}
	emptyPreview, err := repository.PreviewLibraryDeletion(ctx, "artist", providerOnlyArtist, uuid.Nil)
	if err != nil {
		t.Fatalf("preview unreferenced artist deletion: %v", err)
	}
	if emptyPreview.Scope.ArtistReleaseIDs == nil || emptyPreview.Scope.ArtistReferenceReleaseIDs == nil || emptyPreview.Scope.WarningReleaseIDs == nil ||
		len(emptyPreview.Scope.ArtistReleaseIDs) != 0 || len(emptyPreview.Scope.ArtistReferenceReleaseIDs) != 0 || len(emptyPreview.Scope.WarningReleaseIDs) != 0 {
		t.Fatalf("unreferenced artist scope arrays = targets:%v references:%v warnings:%v, want present empty arrays",
			emptyPreview.Scope.ArtistReleaseIDs, emptyPreview.Scope.ArtistReferenceReleaseIDs, emptyPreview.Scope.WarningReleaseIDs)
	}
	removedRelease, removedPosition := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title,primary_artist_id)
			VALUES (?,'release owned by deleted artist',?)`, removedRelease, providerOnlyArtist); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name)
			VALUES (?,0,?,'artist to delete')`, removedRelease, providerOnlyArtist); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,position,track_id,recording_id)
			VALUES (?,?,0,?,?) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, removedPosition, removedRelease, foreignTrack, sharedRecording)
		return err
	}); err != nil {
		t.Fatalf("seed release owned by deleted artist: %v", err)
	}
	providerOnlyGuard := admitAndClaim("artist", providerOnlyArtist, uuid.Nil, false)
	testpostgres.SeedCatalogRevisions(t, db)
	if finalized, err := repository.FinalizeLibraryDeletion(ctx, providerOnlyGuard); err != nil || !finalized {
		t.Fatalf("finalize deletion of artist with provider-only surviving credits: finalized=%t err=%v", finalized, err)
	}
	var artistBindings int
	if err := db.NewRaw(`SELECT count(*) FROM provider_local_artist
		WHERE provider_id=? AND provider_artist_id=?`, artistSource.ProviderID, providerOnlyEntity).
		Scan(ctx, &artistBindings); err != nil || artistBindings != 0 {
		t.Fatalf("artist deletion retained %d provider bindings, want none (error %v)", artistBindings, err)
	}
	var checks []string
	if err := db.NewRaw(`SELECT scope FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? ORDER BY generation,scope`, epoch, foreignPosition).
		Scan(ctx, &checks); err != nil || !slices.Equal(checks, []string{publicationBindingChangeScope}) {
		t.Fatalf("surviving provider-only credit checks = %v, want one binding-only check (error %v)", checks, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM publication_reconciliation_request
		WHERE position_id IN (?,?)`, writer.guard.ExpectedPositionID, removedPosition).
		Scan(ctx, &reconciliationRequests); err != nil || reconciliationRequests != 0 {
		t.Fatalf("unrelated and deleted positions got %d checks, want none (error %v)", reconciliationRequests, err)
	}
}
