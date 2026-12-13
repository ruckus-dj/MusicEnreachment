//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestToolsRootUpdateAndInstallEnqueueSerializeWithPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSetupManagerRepository(database)
	settingsRepository := persistence.NewSettingsRepository(database)
	client := openScanEnqueueRiver(t, database)
	fixtureRoot := mustFixturePath(t, t.TempDir())
	rootA := filepath.Join(fixtureRoot, "tools-a")
	rootB := filepath.Join(fixtureRoot, "tools-b")
	outputB := filepath.Join(fixtureRoot, "output-b")
	outputRollback := filepath.Join(fixtureRoot, "output-rollback")
	if err := settingsRepository.Set(ctx, "tools_directory", rootA); err != nil {
		t.Fatalf("set initial tools root: %v", err)
	}

	t.Run("root update commits before stale enqueue", func(t *testing.T) {
		installation, operation := toolsRootRaceInstall()
		err := runQueryRace(t, ctx, database,
			"SELECT pg_advisory_xact_lock(1297371734, 1)", "pg_advisory_xact_lock_shared",
			func(ctx context.Context, tx bun.Tx) error {
				_, err := tx.NewInsert().Model(&persistence.AppSetting{Name: "tools_directory", Value: rootB}).
					On("CONFLICT (setting_name) DO UPDATE").Set("setting_value = EXCLUDED.setting_value").Exec(ctx)
				return err
			},
			func(ctx context.Context) error {
				return repository.CreateInstallationOperationAndEnqueue(ctx, rootA, installation, operation, client, service.OperationJobArgs{OperationID: operation.ID}, nil)
			})
		if err == nil {
			t.Fatal("enqueue with a preflight for the old root succeeded")
		}
		assertToolsRootRaceState(t, ctx, database, rootB, installation.ID, operation.ID, 0)
	})

	if err := settingsRepository.Set(ctx, "tools_directory", rootA); err != nil {
		t.Fatalf("restore initial tools root: %v", err)
	}
	t.Run("enqueue commits before root update", func(t *testing.T) {
		installation, operation := toolsRootRaceInstall()
		err := runQueryRace(t, ctx, database,
			"SELECT pg_advisory_xact_lock_shared(1297371734, 1)", "pg_advisory_xact_lock(",
			func(ctx context.Context, tx bun.Tx) error {
				result, err := client.InsertTx(ctx, tx.Tx, service.OperationJobArgs{OperationID: operation.ID}, nil)
				if err != nil {
					return err
				}
				operation.RiverJobID = &result.Job.ID
				if err := repository.CreateInstallationWith(ctx, tx, installation); err != nil {
					return err
				}
				return repository.CreateOperationWith(ctx, tx, operation)
			},
			func(ctx context.Context) error {
				return settingsRepository.UpdateRuntime(ctx, rootA, "", map[string]string{
					"tools_directory":  rootB,
					"output_directory": outputB,
				})
			})
		if err == nil {
			t.Fatal("root update succeeded after install enqueue")
		}
		assertToolsRootRaceState(t, ctx, database, rootA, installation.ID, operation.ID, 1)
		if _, found, err := settingsRepository.Get(ctx, "output_directory"); err != nil || found {
			t.Fatalf("runtime update partially persisted output directory: found=%t err=%v", found, err)
		}
		if operation.RiverJobID == nil {
			t.Fatal("enqueued installation operation has no River job ID")
		}
		if _, err := database.NewRaw(`DELETE FROM river_job WHERE id=?`, *operation.RiverJobID).Exec(ctx); err != nil {
			t.Fatalf("delete completed race fixture River job: %v", err)
		}
		if _, err := database.NewDelete().Model(operation).WherePK().Exec(ctx); err != nil {
			t.Fatalf("delete completed race fixture operation: %v", err)
		}
		if _, err := database.NewDelete().Model(installation).WherePK().Exec(ctx); err != nil {
			t.Fatalf("delete completed race fixture installation: %v", err)
		}
	})

	t.Run("database error rolls back all runtime values", func(t *testing.T) {
		if _, err := database.ExecContext(ctx, `
			CREATE FUNCTION reject_test_runtime_setting() RETURNS trigger AS $$
			BEGIN
				IF NEW.setting_name = 'publication_format' THEN RAISE EXCEPTION 'test rejection'; END IF;
				RETURN NEW;
			END; $$ LANGUAGE plpgsql;
			CREATE TRIGGER reject_test_runtime_setting BEFORE INSERT OR UPDATE ON app_setting
			FOR EACH ROW EXECUTE FUNCTION reject_test_runtime_setting();`); err != nil {
			t.Fatalf("create rejecting settings trigger: %v", err)
		}
		t.Cleanup(func() {
			_, _ = database.ExecContext(ctx, `DROP TRIGGER IF EXISTS reject_test_runtime_setting ON app_setting`)
			_, _ = database.ExecContext(ctx, `DROP FUNCTION IF EXISTS reject_test_runtime_setting()`)
		})
		// The tools root stays rootA so the install/operation guard is skipped and
		// the rejected key reaches the trigger; otherwise the guard fails first.
		err := settingsRepository.UpdateRuntime(ctx, rootA, "", map[string]string{
			"tools_directory":    rootA,
			"output_directory":   outputRollback,
			"publication_format": "mka",
		})
		if err == nil {
			t.Fatal("runtime settings write with a rejected key succeeded")
		}
		if !strings.Contains(err.Error(), "test rejection") {
			t.Fatalf("runtime settings write error = %v, want the trigger rejection", err)
		}
		assertToolsRootRaceState(t, ctx, database, rootA, uuid.Nil, uuid.Nil, 0)
		if _, found, err := settingsRepository.Get(ctx, "output_directory"); err != nil || found {
			t.Fatalf("failed runtime update persisted output directory: found=%t err=%v", found, err)
		}
	})

	t.Run("move enqueue and install retry reject stale roots", func(t *testing.T) {
		if err := settingsRepository.Set(ctx, "tools_directory", rootB); err != nil {
			t.Fatal(err)
		}
		move := &persistence.Operation{ID: uuid.New(), Kind: "move_tools_root", State: "queued", Stage: "queued",
			InputSnapshot: mustFixtureJSON(t, struct {
				SchemaVersion int    `json:"schema_version"`
				OldRoot       string `json:"old_root"`
				NewRoot       string `json:"new_root"`
			}{1, rootA, filepath.Join(fixtureRoot, "tools-c")})}
		if err := repository.CreateToolsMoveOperationAndEnqueue(ctx, move, client, service.OperationJobArgs{OperationID: move.ID}, nil); err == nil {
			t.Fatal("move enqueue accepted a preflight for the old tools root")
		}

		installation := &persistence.ToolInstallation{
			ID: uuid.New(), PackageKind: "fpcalc", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
			SourceName: "chromaprint", ReleaseIdentity: "1.5.2", RelativePath: "fpcalc/1.5.2", State: "failed",
			ArtifactIdentities: json.RawMessage(`[]`),
		}
		if err := repository.CreateInstallation(ctx, installation); err != nil {
			t.Fatal(err)
		}
		reason := "previous installation failed"
		finished := time.Now().UTC()
		operation := &persistence.Operation{ID: uuid.New(), Kind: "install", State: "failed", Stage: "download", SafeError: &reason, FinishedAt: &finished,
			InputSnapshot: mustFixtureJSON(t, struct {
				TargetIdentity string `json:"target_identity"`
				SchemaVersion  int    `json:"schema_version"`
				ToolsRoot      string `json:"tools_root"`
			}{"fpcalc:chromaprint:1.5.2:linux:amd64", 2, rootA}),
			TargetInstallationID: &installation.ID}
		if err := repository.CreateOperation(ctx, operation); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.RetryOperationAndEnqueue(ctx, operation.ID, client,
			service.OperationJobArgs{OperationID: operation.ID}, (*river.InsertOpts)(nil)); err == nil {
			t.Fatal("retry accepted an installation snapshot pinned to the old tools root")
		}
		stored, err := repository.GetOperation(ctx, operation.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State != "failed" || stored.Attempt != operation.Attempt {
			t.Fatalf("stale retry changed operation state/attempt: %s/%d", stored.State, stored.Attempt)
		}
	})
}

func TestRuntimeRootsRespectActiveMoveAndKeepNonconflictingOutputUpdatesPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	settingsRepository := persistence.NewSettingsRepository(database)
	setupRepository := persistence.NewSetupManagerRepository(database)
	client := openScanEnqueueRiver(t, database)
	fixtureRoot := mustFixturePath(t, t.TempDir())
	oldRoot := filepath.Join(fixtureRoot, "tools")
	newRoot := filepath.Join(fixtureRoot, "tools-next")
	output := filepath.Join(fixtureRoot, "output")
	neutral := filepath.Join(fixtureRoot, "output-neutral")
	archiveOutput := filepath.Join(fixtureRoot, "archive", "output")
	directRoot := filepath.Join(fixtureRoot, "tools-direct")
	filesystemRoot := filepath.VolumeName(fixtureRoot) + string(filepath.Separator)
	if err := settingsRepository.SetMany(ctx, map[string]string{
		"tools_directory": oldRoot, "output_directory": output, "output_case_sensitive": "true",
	}); err != nil {
		t.Fatal(err)
	}
	if err := resetTestOutputDirectory(t, ctx, setupRepository, oldRoot, output, neutral); err != nil {
		t.Fatalf("move output root before testing move overlap: %v", err)
	}

	for name, candidate := range map[string]string{
		"equal":           newRoot,
		"parent":          fixtureRoot,
		"child":           filepath.Join(newRoot, "nested"),
		"filesystem root": filesystemRoot,
	} {
		t.Run(name, func(t *testing.T) {
			if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, neutral); err != nil {
				t.Fatalf("reset output root before move overlap test: %v", err)
			}
			move := &persistence.Operation{ID: uuid.New(), Kind: "move_tools_root", State: "queued", Stage: "queued", Attempt: 1,
				InputSnapshot: mustFixtureJSON(t, struct {
					SchemaVersion int    `json:"schema_version"`
					OldRoot       string `json:"old_root"`
					NewRoot       string `json:"new_root"`
				}{1, oldRoot, newRoot})}
			t.Cleanup(func() {
				_, _ = database.NewDelete().Model(move).WherePK().Exec(ctx)
				_ = settingsRepository.SetMany(ctx, map[string]string{"tools_directory": oldRoot, "output_case_sensitive": "true"})
				if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, output); err != nil {
					t.Errorf("reset output root after move overlap test: %v", err)
				}
				_, _ = database.NewRaw("DELETE FROM app_setting WHERE setting_name = 'output_unicode_normalization'").Exec(ctx)
			})
			if err := settingsRepository.SetMany(ctx, map[string]string{"tools_directory": oldRoot, "output_case_sensitive": "true"}); err != nil {
				t.Fatal(err)
			}
			if _, err := database.NewRaw("DELETE FROM app_setting WHERE setting_name = 'output_unicode_normalization'").Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := database.NewInsert().Model(move).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			err := resetTestOutputDirectory(t, ctx, setupRepository, oldRoot, neutral, candidate)
			if err == nil {
				t.Fatalf("conflicting output %q was accepted during move", candidate)
			}
			assertStoredRuntimeValue(t, ctx, database, "output_directory", neutral)
			assertStoredRuntimeAbsent(t, ctx, database, "output_unicode_normalization")
			if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, archiveOutput); err != nil {
				t.Fatalf("nonconflicting output update during move: %v", err)
			}
			assertStoredRuntimeValue(t, ctx, database, "output_directory", archiveOutput)
			if _, err := database.NewDelete().Model(move).WherePK().Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, neutral); err != nil {
				t.Fatal(err)
			}
		})
	}

	for name, candidate := range map[string]string{"equal": newRoot, "parent": fixtureRoot, "child": filepath.Join(newRoot, "nested"), "filesystem root": filesystemRoot} {
		t.Run("move admission observes output committed first/"+name, func(t *testing.T) {
			if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, neutral); err != nil {
				t.Fatalf("reset output root before move admission race: %v", err)
			}
			move := &persistence.Operation{ID: uuid.New(), Kind: "move_tools_root", State: "queued", Stage: "queued",
				InputSnapshot: mustFixtureJSON(t, struct {
					SchemaVersion int    `json:"schema_version"`
					OldRoot       string `json:"old_root"`
					NewRoot       string `json:"new_root"`
				}{1, oldRoot, newRoot})}
			t.Cleanup(func() {
				_, _ = database.NewRaw("DELETE FROM river_job WHERE args->>'operation_id' = ?", move.ID.String()).Exec(ctx)
				_, _ = database.NewDelete().Model(move).WherePK().Exec(ctx)
				if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, neutral); err != nil {
					t.Errorf("reset output root after move admission race: %v", err)
				}
			})
			err := runQueryRace(t, ctx, database,
				"SELECT pg_advisory_xact_lock(1297371734, 1)", "pg_advisory_xact_lock(",
				func(ctx context.Context, tx bun.Tx) error {
					_, err := tx.NewInsert().Model(&persistence.AppSetting{Name: "output_directory", Value: candidate}).
						On("CONFLICT (setting_name) DO UPDATE").Set("setting_value = EXCLUDED.setting_value").Exec(ctx)
					return err
				},
				func(ctx context.Context) error {
					return setupRepository.CreateToolsMoveOperationAndEnqueue(ctx, move, client, service.OperationJobArgs{OperationID: move.ID}, nil)
				})
			if err == nil {
				t.Fatalf("move admission accepted output %q overlapping its roots", candidate)
			}
			assertNoMoveAdmission(t, ctx, database, move.ID)
			assertStoredRuntimeValue(t, ctx, database, "output_case_sensitive", "true")
			assertStoredRuntimeAbsent(t, ctx, database, "output_unicode_normalization")
			if err := resetTestOutputDirectory(t, ctx, setupRepository, oldRoot, candidate, neutral); err != nil {
				t.Fatal(err)
			}
		})
	}

	for name, candidate := range map[string]string{"equal": newRoot, "parent": fixtureRoot, "child": filepath.Join(newRoot, "nested"), "filesystem root": filesystemRoot} {
		t.Run("output update observes move admission committed first/"+name, func(t *testing.T) {
			if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, neutral); err != nil {
				t.Fatalf("reset output root before output update race: %v", err)
			}
			move := &persistence.Operation{ID: uuid.New(), Kind: "move_tools_root", State: "queued", Stage: "queued",
				InputSnapshot: mustFixtureJSON(t, struct {
					SchemaVersion int    `json:"schema_version"`
					OldRoot       string `json:"old_root"`
					NewRoot       string `json:"new_root"`
				}{1, oldRoot, newRoot})}
			t.Cleanup(func() {
				_, _ = database.NewRaw("DELETE FROM river_job WHERE args->>'operation_id' = ?", move.ID.String()).Exec(ctx)
				_, _ = database.NewDelete().Model(move).WherePK().Exec(ctx)
				if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, output); err != nil {
					t.Errorf("reset output root after output update race: %v", err)
				}
			})
			err := runQueryRace(t, ctx, database,
				"SELECT pg_advisory_xact_lock(1297371734, 1)", "pg_advisory_xact_lock(",
				func(ctx context.Context, tx bun.Tx) error {
					result, err := client.InsertTx(ctx, tx.Tx, service.OperationJobArgs{OperationID: move.ID}, nil)
					if err != nil {
						return err
					}
					move.RiverJobID = &result.Job.ID
					return setupRepository.CreateOperationWith(ctx, tx, move)
				},
				func(ctx context.Context) error {
					return settingsRepository.UpdateRuntime(ctx, oldRoot, neutral, map[string]string{
						"output_directory": candidate, "output_case_sensitive": "true", "output_unicode_normalization": "none",
					})
				})
			if err == nil {
				t.Fatalf("conflicting output update %q committed after move admission", candidate)
			}
			assertStoredRuntimeValue(t, ctx, database, "output_directory", neutral)
			assertStoredRuntimeAbsent(t, ctx, database, "output_unicode_normalization")
			if _, err := database.NewDelete().Model(move).WherePK().Exec(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("direct tools root update without installations", func(t *testing.T) {
		if err := settingsRepository.UpdateRuntime(ctx, oldRoot, output, map[string]string{"tools_directory": directRoot}); err != nil {
			t.Fatalf("direct tools root change with no installations: %v", err)
		}
		assertStoredRuntimeValue(t, ctx, database, "tools_directory", directRoot)
	})

	t.Run("failed move target is revalidated on retry", func(t *testing.T) {
		retryTarget := filepath.Join(fixtureRoot, "retry-target")
		reason := "previous move failed"
		finished := time.Now().UTC()
		operation := &persistence.Operation{ID: uuid.New(), Kind: "move_tools_root", State: "failed", Stage: "copy",
			SafeError: &reason, FinishedAt: &finished,
			InputSnapshot: mustFixtureJSON(t, struct {
				SchemaVersion int    `json:"schema_version"`
				OldRoot       string `json:"old_root"`
				NewRoot       string `json:"new_root"`
			}{1, directRoot, retryTarget})}
		if err := setupRepository.CreateOperation(ctx, operation); err != nil {
			t.Fatal(err)
		}
		if err := database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			job, err := client.InsertTx(ctx, tx.Tx, service.OperationJobArgs{OperationID: operation.ID}, nil)
			if err != nil {
				return err
			}
			operation.RiverJobID = &job.Job.ID
			_, err = tx.ExecContext(ctx, "UPDATE operation SET river_job_id = ? WHERE id = ?", job.Job.ID, operation.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.JobCancel(ctx, *operation.RiverJobID); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, change, restore string
		}{
			{"live", "state = 'available', finalized_at = NULL", "state = 'cancelled', finalized_at = now()"},
			{"wrong kind", "kind = 'other'", "kind = 'operation_v1'"},
			{"wrong queue", "queue = 'default'", "queue = 'tools'"},
			{"wrong args", `args = '{"operation_id":"00000000-0000-0000-0000-000000000000"}'::jsonb`, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := database.ExecContext(ctx, "UPDATE river_job SET "+tc.change+" WHERE id = ?", *operation.RiverJobID); err != nil {
					t.Fatal(err)
				}
				if _, err := setupRepository.RetryOperationAndEnqueue(ctx, operation.ID, client, service.OperationJobArgs{OperationID: operation.ID}, nil); err == nil {
					t.Fatal("retry accepted a live or mismatched delivery")
				}
				stored, err := setupRepository.GetOperation(ctx, operation.ID)
				if err != nil || stored.State != "failed" || stored.Attempt != 1 || stored.RiverJobID == nil || *stored.RiverJobID != *operation.RiverJobID {
					t.Fatalf("rejected retry changed operation: %#v, %v", stored, err)
				}
				if tc.restore == "" {
					if _, err := database.ExecContext(ctx, `UPDATE river_job SET args = jsonb_build_object('operation_id', ?::text) WHERE id = ?`, operation.ID.String(), *operation.RiverJobID); err != nil {
						t.Fatal(err)
					}
				} else if _, err := database.ExecContext(ctx, "UPDATE river_job SET "+tc.restore+" WHERE id = ?", *operation.RiverJobID); err != nil {
					t.Fatal(err)
				}
			})
		}
		if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, retryTarget); err != nil {
			t.Fatal(err)
		}
		if _, err := setupRepository.RetryOperationAndEnqueue(ctx, operation.ID, client, service.OperationJobArgs{OperationID: operation.ID}, nil); err == nil {
			t.Fatal("retry admitted a target that now overlaps output")
		}
		stored, err := setupRepository.GetOperation(ctx, operation.ID)
		if err != nil || stored.State != "failed" || stored.Attempt != 1 {
			t.Fatalf("rejected retry changed failed operation: operation=%#v err=%v", stored, err)
		}
		var jobs int
		if err := database.NewRaw("SELECT count(*) FROM river_job WHERE args->>'operation_id' = ?", operation.ID.String()).Scan(ctx, &jobs); err != nil || jobs != 1 {
			t.Fatalf("rejected retry left River jobs=%d err=%v", jobs, err)
		}
		if err := resetTestOutputRoot(t, ctx, settingsRepository, setupRepository, archiveOutput); err != nil {
			t.Fatal(err)
		}
		retried, err := setupRepository.RetryOperationAndEnqueue(ctx, operation.ID, client, service.OperationJobArgs{OperationID: operation.ID}, nil)
		if err != nil {
			t.Fatalf("retry after conflict cleared: %v", err)
		}
		if retried.State != "queued" || retried.Attempt != 2 || retried.RiverJobID == nil || *retried.RiverJobID != *operation.RiverJobID {
			t.Fatalf("retry result = %s/%d, want queued/2", retried.State, retried.Attempt)
		}
		if _, err := database.NewRaw("DELETE FROM river_job WHERE args->>'operation_id' = ?", operation.ID.String()).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := database.NewDelete().Model(operation).WherePK().Exec(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

func TestWorkDirectoryAndToolsMoveAdmissionSerializePostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	settingsRepository := persistence.NewSettingsRepository(database)
	setupRepository := persistence.NewSetupManagerRepository(database)
	client := openScanEnqueueRiver(t, database)
	base := mustFixturePath(t, t.TempDir())
	oldRoot := filepath.Join(base, "tools")
	newRoot := filepath.Join(base, "tools-next")
	workRoot := filepath.Join(base, "work")
	if err := settingsRepository.SetMany(ctx, map[string]string{"tools_directory": oldRoot, "work_directory": workRoot}); err != nil {
		t.Fatal(err)
	}
	newMove := func() *persistence.Operation {
		return &persistence.Operation{ID: uuid.New(), Kind: "move_tools_root", State: "queued", Stage: "queued",
			InputSnapshot: mustFixtureJSON(t, struct {
				SchemaVersion int    `json:"schema_version"`
				OldRoot       string `json:"old_root"`
				NewRoot       string `json:"new_root"`
			}{1, oldRoot, newRoot})}
	}
	t.Run("work update commits first", func(t *testing.T) {
		if err := settingsRepository.UpdateRuntime(ctx, oldRoot, "", map[string]string{"work_directory": newRoot}); err != nil {
			t.Fatalf("set work root to future move target: %v", err)
		}
		move := newMove()
		if err := setupRepository.CreateToolsMoveOperationAndEnqueue(ctx, move, client, service.OperationJobArgs{OperationID: move.ID}, nil); err == nil {
			t.Fatal("move admission accepted a target overlapping the work directory")
		}
		assertNoMoveAdmission(t, ctx, database, move.ID)
	})
	t.Run("move admission commits first", func(t *testing.T) {
		if err := settingsRepository.UpdateRuntime(ctx, oldRoot, "", map[string]string{"work_directory": workRoot}); err != nil {
			t.Fatal(err)
		}
		move := newMove()
		if err := setupRepository.CreateToolsMoveOperationAndEnqueue(ctx, move, client, service.OperationJobArgs{OperationID: move.ID}, nil); err != nil {
			t.Fatalf("admit tools move: %v", err)
		}
		if err := settingsRepository.UpdateRuntime(ctx, oldRoot, "", map[string]string{"work_directory": newRoot}); err == nil {
			t.Fatal("work update overlapping active move target succeeded")
		}
		assertStoredRuntimeValue(t, ctx, database, "work_directory", workRoot)
		if _, err := database.NewRaw("DELETE FROM river_job WHERE args->>'operation_id' = ?", move.ID.String()).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := database.NewDelete().Model(move).WherePK().Exec(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSourceRootsAndToolsMoveAdmissionPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	settingRepo := persistence.NewSettingsRepository(database)
	setupRepo := persistence.NewSetupManagerRepository(database)
	sourceRepo := persistence.NewSourceInventoryRepository(database)
	client := openScanEnqueueRiver(t, database)
	base := mustFixturePath(t, t.TempDir())
	oldRoot := filepath.Join(base, "current-tools")
	sourcePath := filepath.Join(base, "music")
	target := filepath.Join(sourcePath, "not-created")
	if err := settingRepo.Set(ctx, "tools_directory", oldRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sourcePath, 0o755); err != nil {
		t.Fatal(err)
	}
	source := &persistence.SourceRoot{DisplayName: "Music", ConfiguredPath: sourcePath, ProcessingMode: "in_place"}
	if err := sourceRepo.CreateSourceRoot(ctx, source); err != nil {
		t.Fatal(err)
	}
	newMove := func(path string) *persistence.Operation {
		return &persistence.Operation{ID: uuid.New(), Kind: "move_tools_root", State: "queued", Stage: "queued",
			InputSnapshot: mustFixtureJSON(t, service.MoveSnapshot{SchemaVersion: 1, OldRoot: oldRoot, NewRoot: path})}
	}
	admit := func(ctx context.Context, move *persistence.Operation) error {
		return setupRepo.CreateToolsMoveOperationAndEnqueue(ctx, move, client, service.OperationJobArgs{OperationID: move.ID}, nil)
	}

	moveService := service.NewMoveTools(setupRepo, settings.New(settingRepo, nil), tools.Platform{GOOS: "linux", GOARCH: "amd64"}, client)
	if _, err := moveService.Preflight(ctx, target, false); err == nil || !strings.Contains(err.Error(), "overlaps with a source root") {
		t.Fatalf("preflight error = %v, want source overlap", err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("rejected preflight changed target: %v", err)
	}
	rejected := newMove(target)
	if err := admit(ctx, rejected); err == nil || !strings.Contains(err.Error(), "overlaps with a source root") {
		t.Fatalf("admission error = %v, want source overlap", err)
	}
	assertNoMoveAdmission(t, ctx, database, rejected.ID)

	offlineParent := filepath.Join(base, "Offline")
	offlinePath := filepath.Join(offlineParent, "collection")
	if err := os.MkdirAll(offlinePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sourceRepo.CreateSourceRoot(ctx, &persistence.SourceRoot{
		DisplayName: "Offline source", ConfiguredPath: offlinePath, ProcessingMode: "in_place",
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{offlinePath, offlineParent} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	ambiguousTarget := filepath.Join(base, "offline", "collection", "tools")
	if _, err := moveService.Preflight(ctx, ambiguousTarget, false); err == nil ||
		!strings.Contains(err.Error(), "prospective component resolution is ambiguous") {
		t.Fatalf("preflight error = %v, want offline source alias ambiguity", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "offline")); !os.IsNotExist(err) {
		t.Fatalf("ambiguous preflight created the alternate spelling: %v", err)
	}

	target = filepath.Join(base, "next", "tools")
	plan, err := moveService.Preflight(ctx, target, false)
	if err != nil {
		t.Fatalf("preflight disjoint move: %v", err)
	}
	move, err := moveService.Start(ctx, plan, nil)
	if err != nil {
		t.Fatalf("admit disjoint move: %v", err)
	}
	for _, path := range []string{target, filepath.Dir(target), filepath.Join(target, "source")} {
		root := &persistence.SourceRoot{DisplayName: "Competing source", ConfiguredPath: path, ProcessingMode: "in_place"}
		if err := sourceRepo.CreateSourceRoot(ctx, root); err == nil || !strings.Contains(err.Error(), "active tools root move") {
			t.Errorf("create source at %q: %v, want active move overlap", path, err)
		}
	}
	if err := sourceRepo.UpdateSourceRoot(ctx, persistence.SourceRootPatch{ID: source.ID, ConfiguredPath: &target}); err == nil || !strings.Contains(err.Error(), "active tools root move") {
		t.Fatalf("edit source into admitted target: %v, want active move overlap", err)
	}

	// Once a move has failed, the disjoint target may be registered. A retry
	// must check that now-current registration before reclaiming the paths.
	failure := "test move failure"
	if err := setupRepo.TransitionOperation(ctx, move.ID, func(operation *persistence.Operation) error {
		now := time.Now().UTC()
		operation.State, operation.SafeError, operation.FinishedAt = "failed", &failure, &now
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	root := &persistence.SourceRoot{DisplayName: "Former move target", ConfiguredPath: target, ProcessingMode: "in_place"}
	if err := sourceRepo.CreateSourceRoot(ctx, root); err != nil {
		t.Fatalf("create source after move failed: %v", err)
	}
	if _, err := setupRepo.RetryOperationAndEnqueue(ctx, move.ID, client, service.OperationJobArgs{OperationID: move.ID}, nil); err == nil || !strings.Contains(err.Error(), "overlaps with a source root") {
		t.Fatalf("retry move: %v, want source overlap", err)
	}
}

func TestToolsMoveProbeKeepsSourceRegistrationFencedAfterCancellationPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	settingRepo := persistence.NewSettingsRepository(database)
	setupRepo := persistence.NewSetupManagerRepository(database)
	sourceRepo := persistence.NewSourceInventoryRepository(database)
	base := mustFixturePath(t, t.TempDir())
	oldRoot, target := filepath.Join(base, "tools"), filepath.Join(base, "next")
	if err := settingRepo.Set(ctx, "tools_directory", oldRoot); err != nil {
		t.Fatal(err)
	}

	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	started, finish, probeDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	defer close(finish)
	go func() {
		probeDone <- setupRepo.WithToolsMoveTargetProbe(probeCtx, oldRoot, target, func(string) error {
			close(started)
			<-finish
			return nil
		})
	}()
	awaitSignal(t, started, "tools move probe to start")
	cancel()
	var acquired bool
	if err := database.NewRaw("SELECT pg_try_advisory_xact_lock_shared(1297371734, 94017)").Scan(ctx, &acquired); err != nil {
		t.Fatal(err)
	}
	if acquired {
		t.Fatal("source registration gate was released before the probe finished")
	}
	// The deferred close releases the probe even if an assertion fails.
	t.Cleanup(func() {
		if err := awaitResult(t, probeDone, "tools move probe to finish"); err != nil {
			t.Errorf("finish cancelled probe: %v", err)
		}
		root := &persistence.SourceRoot{DisplayName: "Next", ConfiguredPath: target, ProcessingMode: "in_place"}
		if err := sourceRepo.CreateSourceRoot(context.Background(), root); err != nil {
			t.Errorf("preflight reserved the target after probing: %v", err)
		}
	})
}

func TestGenericSettingsWritesSerializeActiveSelectionsAndCanonicalizeRootsPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	settingsRepository := persistence.NewSettingsRepository(database)
	setupRepository := persistence.NewSetupManagerRepository(database)
	openScanEnqueueRiver(t, database)

	t.Run("active selection waits for package mutation", func(t *testing.T) {
		err := runQueryRace(t, ctx, database,
			"SELECT pg_advisory_xact_lock(1297371734, 102)", "pg_advisory_xact_lock(",
			func(context.Context, bun.Tx) error { return nil },
			func(ctx context.Context) error {
				return settingsRepository.Set(ctx, "active_fpcalc_installation_id", uuid.NewString())
			})
		if err != nil {
			t.Fatalf("active selection after package mutation: %v", err)
		}
	})

	t.Run("active selection waits for move gate", func(t *testing.T) {
		err := runQueryRace(t, ctx, database,
			"SELECT pg_advisory_xact_lock(1297371734, 1)", "pg_advisory_xact_lock(",
			func(context.Context, bun.Tx) error { return nil },
			func(ctx context.Context) error {
				return settingsRepository.Set(ctx, "active_ffmpeg_installation_id", uuid.NewString())
			})
		if err != nil {
			t.Fatalf("active selection after move gate: %v", err)
		}
	})

	t.Run("symlink aliases cannot bypass generic root overlap validation", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "tools")
		alias := filepath.Join(base, "alias")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, alias); err != nil {
			t.Fatal(err)
		}
		if err := settingsRepository.SetMany(ctx, map[string]string{
			"tools_directory": target, "output_directory": filepath.Join(base, "output"),
		}); err != nil {
			t.Fatal(err)
		}
		if err := settingsRepository.Set(ctx, "output_directory", alias); err == nil {
			t.Fatal("output symlink alias overlapping tools root was accepted")
		}
		if err := settingsRepository.Set(ctx, "tools_directory", filepath.Join(base, "tools-next")); err != nil {
			t.Fatal(err)
		}
		currentTools, found, err := settingsRepository.Get(ctx, "tools_directory")
		if err != nil || !found {
			t.Fatalf("read current tools root: found=%t err=%v", found, err)
		}
		currentOutput, found, err := settingsRepository.Get(ctx, "output_directory")
		if err != nil || !found {
			t.Fatalf("read current output root: found=%t err=%v", found, err)
		}
		canonicalTarget, err := filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := resetTestOutputDirectory(t, ctx, setupRepository, currentTools, currentOutput, canonicalTarget); err != nil {
			t.Fatal(err)
		}
		if err := settingsRepository.Set(ctx, "tools_directory", filepath.Join(base, "output")); err != nil {
			t.Fatal(err)
		}
		if err := settingsRepository.Set(ctx, "tools_directory", alias); err == nil {
			t.Fatal("tools symlink alias overlapping output root was accepted")
		}
		canonicalOutput, err := filepath.EvalSymlinks(base)
		if err != nil {
			t.Fatal(err)
		}
		assertStoredRuntimeValue(t, ctx, database, "tools_directory", filepath.Join(canonicalOutput, "output"))
		canonicalTarget, err = filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatal(err)
		}
		assertStoredRuntimeValue(t, ctx, database, "output_directory", canonicalTarget)
	})
}

func assertStoredRuntimeValue(t *testing.T, ctx context.Context, database *bun.DB, name, expected string) {
	t.Helper()
	var actual string
	if err := database.NewRaw("SELECT setting_value FROM app_setting WHERE setting_name = ?", name).Scan(ctx, &actual); err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	if actual != expected {
		t.Fatalf("%s = %q, want %q", name, actual, expected)
	}
}

func assertStoredRuntimeAbsent(t *testing.T, ctx context.Context, database *bun.DB, name string) {
	t.Helper()
	var count int
	if err := database.NewRaw("SELECT count(*) FROM app_setting WHERE setting_name = ?", name).Scan(ctx, &count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("%s persisted after rejected runtime update", name)
	}
}

func resetTestOutputDirectory(t *testing.T, ctx context.Context, repository *persistence.SetupManagerRepository, expectedToolsRoot, oldRoot, newRoot string) error {
	t.Helper()
	_, err := repository.RunOutputResetRequest(ctx, persistence.OutputResetRequest{
		ExpectedOldRoot: oldRoot, ExpectedToolsRoot: expectedToolsRoot, NewRoot: newRoot,
		Prepare: func(context.Context, func(persistence.OutputResetDirectory) error) error { return nil },
		Finish:  func(context.Context, persistence.OutputResetJournal) error { return nil },
	})
	return err
}

func resetTestOutputRoot(t *testing.T, ctx context.Context, settings *persistence.SettingsRepository, setup *persistence.SetupManagerRepository, newRoot string) error {
	t.Helper()
	oldRoot, found, err := settings.Get(ctx, "output_directory")
	if err != nil {
		t.Fatalf("read output root before reset: %v", err)
	}
	if !found || oldRoot == newRoot {
		return nil
	}
	toolsRoot, hasTools, err := settings.Get(ctx, "tools_directory")
	if err != nil {
		t.Fatalf("read tools root before output reset: %v", err)
	}
	if !hasTools {
		toolsRoot = ""
	}
	return resetTestOutputDirectory(t, ctx, setup, toolsRoot, oldRoot, newRoot)
}

func assertNoMoveAdmission(t *testing.T, ctx context.Context, database *bun.DB, operationID uuid.UUID) {
	t.Helper()
	var operations, jobs int
	if err := database.NewRaw("SELECT count(*) FROM operation WHERE id = ?", operationID).Scan(ctx, &operations); err != nil {
		t.Fatal(err)
	}
	if err := database.NewRaw("SELECT count(*) FROM river_job WHERE args->>'operation_id' = ?", operationID.String()).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if operations != 0 || jobs != 0 {
		t.Fatalf("rejected move left operation/job rows: %d/%d", operations, jobs)
	}
}

func toolsRootRaceInstall() (*persistence.ToolInstallation, *persistence.Operation) {
	installation := &persistence.ToolInstallation{
		ID: uuid.New(), PackageKind: "fpcalc", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
		SourceName: "chromaprint", ReleaseIdentity: "1.5.1", RelativePath: "fpcalc/1.5.1",
		State: "preparing", ArtifactIdentities: json.RawMessage(`{"archive":"fpcalc-1.5.1"}`),
	}
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "install", State: "queued", Stage: "queued",
		InputSnapshot:        json.RawMessage(`{"target_identity":"fpcalc:chromaprint:1.5.1:linux:amd64"}`),
		TargetInstallationID: &installation.ID,
	}
	return installation, operation
}

func mustFixturePath(t *testing.T, path string) string {
	t.Helper()
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("make fixture path absolute: %v", err)
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		t.Fatalf("canonicalize fixture path: %v", err)
	}
	return filepath.Clean(canonical)
}

func mustFixtureJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture JSON: %v", err)
	}
	return encoded
}

func assertToolsRootRaceState(t *testing.T, ctx context.Context, database *bun.DB, root string, installationID, operationID uuid.UUID, expectedRows int) {
	t.Helper()
	var currentRoot string
	if err := database.QueryRowContext(ctx, "SELECT setting_value FROM app_setting WHERE setting_name = ?", "tools_directory").Scan(&currentRoot); err != nil {
		t.Fatalf("read tools root: %v", err)
	}
	if currentRoot != root {
		t.Fatalf("tools root = %q, want %q", currentRoot, root)
	}
	var installations, operations, jobs int
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM tool_installation WHERE id = ?", installationID).Scan(&installations); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM operation WHERE id = ?", operationID).Scan(&operations); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM river_job WHERE args->>'operation_id' = ?", operationID.String()).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if installations != expectedRows || operations != expectedRows || jobs != expectedRows {
		t.Fatalf("install/operation/job rows = %d/%d/%d, want %d each", installations, operations, jobs, expectedRows)
	}
}
