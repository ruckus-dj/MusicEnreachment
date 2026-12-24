//go:build integration

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

type matchingInstallAdmissionProbe struct {
	*persistence.SetupManagerRepository
	before    func()
	probe     func(*persistence.OrdinaryPublicationInstallReceipt)
	interrupt bool
}

func (repo *matchingInstallAdmissionProbe) BeginOrdinaryPublicationInstall(
	ctx context.Context, guard persistence.PublicationDeliveryGuard, input persistence.PublicationInputs, receipt persistence.OrdinaryPublicationInstallReceipt,
) (*persistence.OrdinaryPublicationInstallReceipt, error) {
	if repo.before != nil {
		repo.before()
	}
	admitted, err := repo.SetupManagerRepository.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
	if err != nil {
		return nil, err
	}
	repo.probe(admitted)
	if repo.interrupt {
		return nil, context.Canceled
	}
	return admitted, nil
}

type matchingInstallRecoveryProbe struct {
	*persistence.SetupManagerRepository
	probe func()
}

func (repo *matchingInstallRecoveryProbe) FinishOrdinaryPublicationInstall(ctx context.Context, guard persistence.PublicationDeliveryGuard, token uuid.UUID) (bool, error) {
	repo.probe()
	ok, err := repo.SetupManagerRepository.FinishOrdinaryPublicationInstall(ctx, guard, token)
	if err != nil || !ok {
		return ok, err
	}
	return false, context.Canceled // committed; result acknowledgement was lost
}

type matchingInstallAbortAcknowledgementLoss struct {
	*persistence.SetupManagerRepository
}

func (repo *matchingInstallAbortAcknowledgementLoss) AbortUnstartedOrdinaryPublicationInstall(ctx context.Context, guard persistence.PublicationDeliveryGuard, token uuid.UUID) error {
	if err := repo.SetupManagerRepository.AbortUnstartedOrdinaryPublicationInstall(ctx, guard, token); err != nil {
		return err
	}
	return context.Canceled // committed; abort acknowledgement was lost
}

func TestMatchingRecheckNativeInstallAndRecoveryPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("same path", func(t *testing.T) { testMatchingRecheckNativeInstall(t, true, false) })
	t.Run("different path", func(t *testing.T) { testMatchingRecheckNativeInstall(t, false, false) })
	t.Run("ambiguous legacy same-path permit", func(t *testing.T) { testMatchingRecheckNativeInstall(t, true, true) })
}

func testMatchingRecheckNativeInstall(t *testing.T, samePath, legacyAmbiguousPermit bool) {
	t.Helper()
	testPublicationSourceExecution(t, publicationDeliveryScenario{
		skipStagedPreparation: true,
		run: func(ctx, deliveryCtx context.Context, db *bun.DB, manager *persistence.SetupManagerRepository, executor *PublicationExecutor, operationID uuid.UUID, jobID int64, source, output, target string, original []byte) {
			client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
			if err != nil {
				t.Fatal(err)
			}
			manager.SetRiverInserter(client)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			encode := func(value any) string {
				t.Helper()
				data, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			attempt, err := manager.ReadPublicationAttempt(ctx, operationID)
			if err != nil || attempt == nil {
				t.Fatalf("read admitted publication: %v", err)
			}
			input, err := persistence.DecodePublicationInputs(attempt.FrozenInputs)
			if err != nil || input.Audio == nil || input.SourceAuthorityMode != "automatic" {
				t.Fatalf("read admitted automatic source: %v", err)
			}
			// This fixture constructs the matching move admission from the
			// FIRST attempt's source/namespace leases. Real matching moves
			// are serial and never have a standalone FIRST grant.
			var approvedAssociation uuid.UUID
			if err := db.NewRaw(`SELECT s.id FROM track_source s JOIN release_track p ON p.track_id=s.track_id
				WHERE p.id=? AND s.media_variant_id=? AND s.selected`, attempt.PositionID, input.Audio.MediaVariantID).
				Scan(ctx, &approvedAssociation); err != nil {
				t.Fatal(err)
			}
			input.Audio.ApprovedAssociationID = &approvedAssociation
			applied, recheck := uuid.New(), uuid.New()
			input.Audio.MatchingRecheckID = &recheck
			exec(`UPDATE track_publication_attempt SET current_first_scope=NULL,frozen_inputs=?::jsonb WHERE operation_id=?`, encode(input), operationID)
			exec(`UPDATE track_source SET decision_method='automatic',decision_origin=?
				WHERE media_variant_id=? AND track_id=(SELECT track_id FROM release_track WHERE id=?)`,
				persistence.DecisionOriginLocalFallback, input.Audio.MediaVariantID, attempt.PositionID)
			track, release, artist, position, generation := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
			exec(`WITH release AS (INSERT INTO local_release(id,title) VALUES (?,'Old release') RETURNING id),
				artist AS (INSERT INTO local_artist(id,name) VALUES (?,'Artist') RETURNING id)
				INSERT INTO release_artist(release_id,artist_id,position,name) SELECT release.id,artist.id,0,'Artist' FROM release,artist`, release, artist)
			exec(`INSERT INTO local_track(id,title) VALUES (?,'Old track')`, track)
			exec(`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, position, release, track)
			association := uuid.New()
			exec(`INSERT INTO track_source(id,track_id,media_variant_id,decision_method,decision_origin,compatible,selected,metadata)
				VALUES (?,?,?,'automatic',?,true,true,'{}')`, association, track, input.Audio.MediaVariantID, persistence.DecisionOriginLocalFallback)
			destination := filepath.Join(output, filepath.FromSlash(target))
			predecessorPath := target
			if !samePath {
				predecessorPath = "Local.flac"
			}
			predecessor := filepath.Join(output, filepath.FromSlash(predecessorPath))
			if err := os.WriteFile(predecessor, original, 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(predecessor)
			if err != nil {
				t.Fatal(err)
			}
			capture, err := (metadata.Reader{}).Read(ctx, predecessor, metadata.ReadRequest{CoverInspection: true})
			if err != nil {
				t.Fatal(err)
			}
			assets, err := ObservePublicationAssets(capture)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(original)
			size, mtime := info.Size(), info.ModTime().UnixMicro()
			identity := persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(digest[:])}
			exec(`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES (?,?,?,?,?,?,?::jsonb,?::jsonb,?::jsonb,?::jsonb,?,now())`, input.Audio.MediaVariantID, input.Audio.ProbeResultID, position, attempt.Epoch, generation, predecessorPath,
				encode(persistence.PublicationCurrentOwnership{Version: 1, Identity: identity}),
				encode(persistence.PublicationCurrentAudio{Version: 1, Facts: input.Audio.AudioFacts}),
				encode(persistence.PublicationCommitMetadata{Version: 1, Tags: capture.Tags}), encode(assets), input.QualityPolicyVersion)
			var claim uuid.UUID
			if err := db.NewRaw(`SELECT id FROM publication_namespace_claim WHERE epoch=? AND owner_position_id=? AND node_kind='file'`,
				attempt.Epoch, attempt.PositionID).Scan(ctx, &claim); err != nil {
				t.Fatal(err)
			}
			if samePath {
				exec(`UPDATE publication_namespace_claim SET owner_position_id=? WHERE id=?`, position, claim)
			} else {
				claim = uuid.New()
				key := strings.ToLower(predecessorPath)
				hash := sha256.Sum256([]byte(key))
				exec(`INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
					VALUES (?,?,?,?,?,'file',?)`, claim, attempt.Epoch, hash[:], key, predecessorPath, position)
			}
			exec(`INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?,?,?)`, claim, position, generation)
			exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,'matching_apply_v1','succeeded','succeeded','{}',now())`, applied)
			exec(`INSERT INTO matching_local_recheck(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot)
				VALUES (?,?,'publishing',now(),jsonb_build_object('version',1,'sources',jsonb_build_array(jsonb_build_object(
					'release_track_id',?::uuid,'local_track_id',?::uuid,'track_source_id',?::uuid,'media_variant_id',encode(?::bytea,'hex'),'track_source_inserted',true))))`,
				recheck, applied, position, track, association, input.Audio.MediaVariantID)
			witness := persistence.PublicationCurrentWitness{Generation: generation, RelativePath: predecessorPath,
				Ownership: identity, AudioFacts: input.Audio.AudioFacts, Assets: assets, Tags: capture.Tags}
			var protection string
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				var release uuid.UUID
				if err := tx.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, attempt.PositionID).Scan(ctx, &release); err != nil {
					return err
				}
				var err error
				protection, err = persistence.ReadMatchingRecheckMoveProtectionForTest(ctx, tx, release, attempt.PositionID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			delivery := 1
			if !samePath {
				if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
					t.Fatalf("marked move without a receipt did not fail closed: %v", err)
				}
				if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("move without a receipt exposed a destination: %v", err)
				}
				delivery++
			}
			exec(`INSERT INTO matching_local_recheck_publication(operation_id,recheck_id,output_epoch,position_id,candidate_generation,
				predecessor_position_id,predecessor_generation,predecessor_claim_id,same_path,predecessor_snapshot)
				VALUES (?,?,?,?,?,?,?,?,?,jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,
					'generation',?::uuid,'namespace_claim_id',?::uuid,'relative_path',?::text,'current',?::jsonb,'local_protection_digest',?::text))`,
				operationID, recheck, attempt.Epoch, attempt.PositionID, attempt.CandidateGeneration,
				position, generation, claim, samePath, position, attempt.Epoch, generation, claim, predecessorPath, encode(witness), protection)

			if !samePath {
				if err := os.WriteFile(destination, original, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := (metadata.Writer{}).Write(ctx, destination, input.DesiredTags, nil); err != nil {
					t.Fatal(err)
				}
				foreign, err := os.ReadFile(destination)
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, jobID, delivery)
					if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); err == nil {
						t.Fatal("adopted an occupied different-path destination")
					}
					delivery++
				}
				if data, err := os.ReadFile(destination); err != nil || !bytes.Equal(data, foreign) {
					t.Fatalf("different-path conflict modified the foreign output: %v", err)
				}
				if err := os.Remove(destination); err != nil {
					t.Fatal(err)
				}
			}
			const freshAlbum = "Updated after the move was admitted"
			exec(`UPDATE local_release SET title=? WHERE id=(SELECT release_id FROM release_track WHERE id=?)`, freshAlbum, attempt.PositionID)
			const manualGenre = `{"local_metadata":{"version":1,"scope":"track","desired":{"genre":{
				"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}}}}`
			setTrackMetadata := func(raw string) {
				exec(`UPDATE local_track SET metadata=?::jsonb,metadata_revision=metadata_revision+1
					WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, raw, attempt.PositionID)
			}
			if !samePath {
				var originalMetadata string
				if err := db.NewRaw(`SELECT t.metadata::text FROM local_track t JOIN release_track p ON p.track_id=t.id WHERE p.id=?`,
					attempt.PositionID).Scan(ctx, &originalMetadata); err != nil {
					t.Fatal(err)
				}
				executor.repository = &matchingInstallAdmissionProbe{
					SetupManagerRepository: manager,
					before:                 func() { setTrackMetadata(manualGenre) },
					probe:                  func(*persistence.OrdinaryPublicationInstallReceipt) { t.Error("manual genre change was permitted") },
				}
				deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, jobID, delivery)
				if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
					t.Fatalf("changed manual genre did not reject a fresh install: %v", err)
				}
				if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("manual-change refusal exposed a destination: %v", err)
				}
				setTrackMetadata(originalMetadata)
				delivery++
				executor.repository = manager
			}
			targetNode, _, err := publicationTarget(attempt.NamespaceManifest)
			if err != nil {
				t.Fatal(err)
			}
			oldKey, err := manager.ReadPublicationFileCanonicalKey(ctx, attempt.Epoch, position, generation, predecessorPath)
			if err != nil || oldKey == "" {
				t.Fatalf("read fixture predecessor namespace: %q, %v", oldKey, err)
			}
			assertWriterKeys := func(coordinator *publication.Coordinator) {
				t.Helper()
				for _, resources := range [][]publication.ResourceLock{
					publicationWriterResources(attempt.Epoch, uuid.New(), targetNode.CanonicalKey),
					publicationWriterResources(attempt.Epoch, uuid.New(), oldKey),
					{{Key: publicationPositionResource(position), Mode: publication.Exclusive}},
					{{Key: OutputResetResource, Mode: publication.Exclusive}},
				} {
					waitCtx, stop := context.WithTimeout(ctx, 20*time.Millisecond)
					unlock, err := coordinator.Acquire(waitCtx, resources)
					stop()
					if unlock != nil {
						unlock()
					}
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("conflicting writer keys %v were not fenced: %v", resources, err)
					}
				}
				waitCtx, stop := context.WithTimeout(ctx, time.Second)
				defer stop()
				unlock, err := coordinator.Acquire(waitCtx, publicationWriterResources(
					attempt.Epoch, uuid.New(), path.Join(path.Dir(targetNode.CanonicalKey), "unrelated.flac"),
				))
				if err != nil {
					t.Errorf("sibling target blocked by native publication: %v", err)
				} else {
					unlock()
				}
			}
			var permit *persistence.OrdinaryPublicationInstallReceipt
			if samePath {
				executor.repository = &matchingInstallAdmissionProbe{
					SetupManagerRepository: manager,
					interrupt:              true,
					probe: func(admitted *persistence.OrdinaryPublicationInstallReceipt) {
						assertWriterKeys(executor.coordinator)
						permit = admitted
						if admitted == nil {
							t.Error("native admission returned no permit")
						}
						for _, endpoint := range []uuid.UUID{position, attempt.PositionID} {
							if _, err := db.NewRaw(`SELECT id FROM release_track WHERE id=? FOR UPDATE NOWAIT`, endpoint).Exec(ctx); err != nil {
								t.Errorf("native move holds endpoint %s locked: %v", endpoint, err)
							}
						}
						var predecessorReserved bool
						err := db.NewRaw(`SELECT EXISTS (
							SELECT 1 FROM publication_install_endpoint WHERE operation_id=? AND epoch=? AND permit_kind='ordinary'
								AND endpoint_kind='position' AND endpoint_value=?::text
						)`, operationID, attempt.Epoch, position).Scan(ctx, &predecessorReserved)
						if err != nil || !predecessorReserved {
							t.Errorf("native move did not retain predecessor position custody: %t, %v", predecessorReserved, err)
						}
						contender := *executor
						contender.repository, contender.coordinator, contender.bootUUID = manager, publication.NewCoordinator(), uuid.New()
						if err := contender.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); !errors.Is(err, errSimplePublicationStagingBusy) {
							t.Errorf("competing process did not defer to native lease: %v", err)
						}
					},
				}
				if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupted native move before rename: %v", err)
				}
				if data, err := os.ReadFile(destination); err != nil || !bytes.Equal(data, original) {
					t.Fatalf("interrupted delivery changed predecessor: %v", err)
				}
				executor.repository = &matchingInstallAbortAcknowledgementLoss{manager}
				delivery++
				deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, jobID, delivery)
				if legacyAmbiguousPermit {
					assertMatchingAmbiguousPermitRemainsPending(t, deliveryCtx, db, executor, operationID, jobID, delivery, destination, permit)
					return
				}
				var snooze *river.JobSnoozeError
				if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); !errors.As(err, &snooze) {
					t.Fatalf("unmoved permit was not retired for fresh admission: %v", err)
				}
				delivery++
			}
			exec(`CREATE FUNCTION reject_matching_permit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected matching admission rollback'; END $$`)
			exec(`CREATE TRIGGER reject_matching_permit BEFORE INSERT ON publication_ordinary_install_permit FOR EACH ROW EXECUTE FUNCTION reject_matching_permit()`)
			deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, jobID, delivery)
			executor.repository = manager
			if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); !errors.Is(err, persistence.ErrOrdinaryPublicationInstallNotAdmitted) {
				t.Fatalf("permit rollback did not reject permission: %v", err)
			}
			rolledBack, err := manager.ReadPublicationAttempt(ctx, operationID)
			if err != nil || rolledBack == nil || rolledBack.ExecutionStart == nil || rolledBack.ExecutionStart.NativeResult != nil {
				t.Fatalf("rolled-back permit manufactured a legacy native candidate: %+v, %v", rolledBack, err)
			}
			if samePath {
				if got, err := os.ReadFile(destination); err != nil || !bytes.Equal(got, original) {
					t.Fatalf("rolled-back permit changed the predecessor: %v", err)
				}
			} else if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rolled-back permit exposed the destination: %v", err)
			}
			exec(`DROP TRIGGER reject_matching_permit ON publication_ordinary_install_permit`)
			delivery++
			exec(`CREATE FUNCTION reject_matching_install() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected matching settlement failure'; END $$`)
			exec(`CREATE TRIGGER reject_matching_install BEFORE INSERT ON track_publication FOR EACH ROW EXECUTE FUNCTION reject_matching_install()`)
			deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, jobID, delivery)
			executor.repository = &matchingInstallAdmissionProbe{
				SetupManagerRepository: manager,
				probe: func(admitted *persistence.OrdinaryPublicationInstallReceipt) {
					assertWriterKeys(executor.coordinator)
					if permit != nil && (admitted.Token == permit.Token || admitted.StagingName == permit.StagingName) {
						t.Error("fresh admission reused the unstarted permit or its workspace")
					}
				},
			}
			if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); err == nil || !strings.Contains(err.Error(), "injected matching settlement failure") {
				t.Fatalf("replacement did not reach injected result failure: %v", err)
			}
			executor.repository = manager
			replaced, err := os.ReadFile(destination)
			if err != nil || bytes.Equal(replaced, original) {
				t.Fatalf("native replacement did not happen: %v", err)
			}
			installedInfo, err := os.Stat(destination)
			if err != nil {
				t.Fatal(err)
			}
			projected, err := manager.ReadPublicationAttempt(ctx, operationID)
			if err != nil || projected == nil || projected.ExecutionStart == nil ||
				!reflect.DeepEqual(projected.ExecutionStart.Inputs.DesiredTags, input.DesiredTags) {
				t.Fatalf("retained receipt did not keep the admitted tag projection: %+v, %v", projected, err)
			}
			var pending int
			if err := db.NewRaw(`SELECT count(*) FROM publication_ordinary_install_permit WHERE operation_id=?`, operationID).Scan(ctx, &pending); err != nil || pending != 1 {
				t.Fatalf("durable permit after rename = %d, %v; want one", pending, err)
			}
			if !samePath {
				retained := destination + ".retained-test-file"
				if err := os.Rename(destination, retained); err != nil {
					t.Fatal(err)
				}
				foreign := bytes.Clone(replaced)
				foreign[0] ^= 0xff
				writeOrdinaryVersionTestFile(t, destination, string(foreign), installedInfo.ModTime())
				delivery++
				deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, jobID, delivery)
				holdOld, err := executor.coordinator.Acquire(ctx, publicationWriterResources(attempt.Epoch, uuid.New(), oldKey))
				if err != nil {
					t.Fatal(err)
				}
				waitCtx, stop := context.WithTimeout(deliveryCtx, time.Second)
				blocked := executor.ExecutePublicationDelivery(waitCtx, operationID, jobID, delivery)
				stop()
				holdOld()
				if !errors.Is(blocked, context.DeadlineExceeded) {
					t.Fatalf("recovery inspected the wrong target bytes before acquiring the old-path fence: %v", blocked)
				}
				delivery++
				deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, jobID, delivery)
				if err := executor.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) {
					t.Fatalf("different bytes at the retained version did not remain unresolved: %v", err)
				}
				if data, err := os.ReadFile(destination); err != nil || !bytes.Equal(data, foreign) {
					t.Fatalf("recovery modified foreign destination: %v", err)
				}
				if err := os.Rename(retained, destination); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE local_release SET title='Changed after the rename' WHERE id=(SELECT release_id FROM release_track WHERE id=?)`, attempt.PositionID)
			setTrackMetadata(manualGenre)
			exec(`UPDATE track_source SET selected=false WHERE id=?`, approvedAssociation)
			if samePath {
				// A user protected the predecessor association after rename.
				// The old bytes cannot be restored by refusing settlement.
				exec(`UPDATE track_source SET decision_method='manual',decision_origin=NULL WHERE id=?`, association)
			}
			exec(`DROP TRIGGER reject_matching_install ON track_publication`)
			delivery++
			deliveryCtx = startStampedPublicationTestDelivery(t, ctx, db, jobID, delivery)
			// A successor process has no in-memory evidence from the first delivery.
			freshManager := persistence.NewSetupManagerRepository(db)
			freshManager.SetRiverInserter(client)
			fresh := NewPublicationExecutor(freshManager,
				settings.New(persistence.NewSettingsRepository(db), nil),
				tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, publication.NewCoordinator(), uuid.New(), audioDeliveryTestCommands{}).
				WithPreparedCandidateInserter(libraryPublicationTestInserter{})
			writer := &countingPublicationMetadataWriter{delegate: metadata.Writer{}}
			fresh.metadata = writer
			recoveryChecks := 0
			fresh.repository = &matchingInstallRecoveryProbe{
				SetupManagerRepository: freshManager,
				probe: func() {
					recoveryChecks++
					assertWriterKeys(fresh.coordinator)
				},
			}
			if err := fresh.ExecutePublicationDelivery(deliveryCtx, operationID, jobID, delivery); err != nil {
				t.Fatalf("recover replaced matching output: %v", err)
			}
			if recoveryChecks != 1 {
				t.Fatalf("ordinary recovery settlements = %d, want one", recoveryChecks)
			}
			recoveredInfo, err := os.Stat(destination)
			if err != nil || !os.SameFile(installedInfo, recoveredInfo) || writer.calls != 0 {
				t.Fatalf("recovery rebuilt or replaced installed file: metadata calls=%d, err=%v", writer.calls, err)
			}
			if data, err := os.ReadFile(destination); err != nil || !bytes.Equal(data, replaced) {
				t.Fatalf("recovery applied new inputs instead of settling the recorded bytes: %v", err)
			}
			var settled bool
			owner := position
			if samePath {
				owner = attempt.PositionID
			}
			if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND generation=?)
				AND EXISTS(SELECT 1 FROM track_publication WHERE position_id=?)=?
				AND EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)=?
				AND EXISTS(SELECT 1 FROM publication_namespace_claim WHERE id=? AND owner_position_id=?)`,
				attempt.PositionID, attempt.CandidateGeneration, position, !samePath, recheck, !samePath, claim, owner).Scan(ctx, &settled); err != nil || !settled {
				t.Fatalf("recovered matching output did not settle: %v, %v", settled, err)
			}
			if data, err := os.ReadFile(source); err != nil || !bytes.Equal(data, original) {
				t.Fatalf("matching publication modified its source: %v", err)
			}
			if samePath {
				var protected bool
				if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_source WHERE id=? AND track_id=? AND decision_method='manual')`,
					association, track).Scan(ctx, &protected); err != nil || !protected {
					t.Fatalf("recovery lost protected predecessor association: %t, %v", protected, err)
				}
			}
			if !samePath {
				if data, err := os.ReadFile(predecessor); err != nil || !bytes.Equal(data, original) {
					t.Fatalf("different-path move modified the predecessor before batch settlement: %v", err)
				}
				var finalizers int
				if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'recheck_id'=? AND args->>'output_epoch'=?`,
					persistence.MatchingRecheckMovedFinalizeJobKind, recheck.String(), attempt.Epoch.String()).Scan(ctx, &finalizers); err != nil || finalizers != 1 {
					t.Fatalf("different-path finalizers=%d err=%v; want one exact job", finalizers, err)
				}
			}
		},
	})
}

func assertMatchingAmbiguousPermitRemainsPending(t *testing.T, ctx context.Context, db *bun.DB, executor *PublicationExecutor,
	operationID uuid.UUID, jobID int64, delivery int, destination string, permit *persistence.OrdinaryPublicationInstallReceipt,
) {
	t.Helper()
	if permit == nil || permit.Token == uuid.Nil || permit.PreviousTarget == nil {
		t.Fatal("expected a durable same-path permit")
	}
	private := filepath.Join(filepath.Dir(destination), simplePublicationStagingPrefix+permit.StagingName, filepath.Base(destination))
	staged, err := os.ReadFile(private)
	if err != nil || len(staged) == 0 {
		t.Fatalf("read private candidate: %v", err)
	}
	info, err := os.Stat(private)
	if err != nil {
		t.Fatal(err)
	}
	previous := bytes.Clone(staged)
	previous[0] ^= 0xff
	writeOrdinaryVersionTestFile(t, destination, string(previous), info.ModTime())
	previousInfo, err := os.Stat(destination)
	if err != nil || !matchesOrdinaryPublicationVersion(previousInfo, permit.Result.InstalledOwnership.Identity) {
		t.Fatalf("predecessor and candidate differ in file version: %v", err)
	}
	digest := sha256.Sum256(previous)
	identity, err := json.Marshal(ordinaryFileMeasurement(permit.PreviousTarget.RelativePath, previousInfo,
		hex.EncodeToString(digest[:])).Identity)
	if err != nil {
		t.Fatal(err)
	}
	// Emulate corrupted legacy evidence directly; production writers cannot edit
	// the receipt. Recovery must not infer ownership from this version alone.
	if _, err := db.ExecContext(ctx, `UPDATE publication_ordinary_install_permit
			SET receipt=jsonb_set(receipt,'{Receipt,PreviousTarget,Identity}',?::jsonb)
			WHERE operation_id=? AND token=?`, string(identity), operationID, permit.Token); err != nil {
		t.Fatal(err)
	}
	readPermit := func() (uuid.UUID, string) {
		t.Helper()
		var token uuid.UUID
		var receipt string
		if err := db.NewRaw(`SELECT token,receipt::text FROM publication_ordinary_install_permit WHERE operation_id=?`, operationID).
			Scan(ctx, &token, &receipt); err != nil {
			t.Fatalf("read durable permit: %v", err)
		}
		return token, receipt
	}
	token, receipt := readPermit()
	if token != permit.Token || !strings.Contains(receipt, hex.EncodeToString(digest[:])) {
		t.Fatal("legacy receipt fixture was not saved")
	}
	if err := executor.ExecutePublicationDelivery(ctx, operationID, jobID, delivery); !errors.Is(err, persistence.ErrOrdinaryPublicationInstallPending) || deliverydiagnostic.FactsOf(err).Action != deliverydiagnostic.ActionInstallFile {
		t.Fatalf("legacy same-path permit did not reach ambiguous recovery: %v", err)
	}
	if gotToken, gotReceipt := readPermit(); gotToken != token || gotReceipt != receipt {
		t.Fatal("ambiguous recovery changed the durable permit ID or receipt")
	}
	assertOrdinaryVersionTestBytes(t, private, string(staged))
	assertOrdinaryVersionTestBytes(t, destination, string(previous))
}
