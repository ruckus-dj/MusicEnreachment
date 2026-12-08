//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/analysisstore"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type sourceAnalysisControlSetup bool

func (setup sourceAnalysisControlSetup) SetupCompleted(context.Context) (bool, error) {
	return bool(setup), nil
}

type sourceAnalysisControlRuntime struct{}

func (sourceAnalysisControlRuntime) ReadRuntimeSettings(context.Context) (settings.RuntimeSettings, error) {
	return settings.RuntimeSettings{}, nil
}

// Exercise the service-produced normalized contract against the real admission
// transaction, rather than accepting it only through the service/API fakes.
func runSourceAnalysisRetryServiceNormalizedAdmission(t *testing.T, database *bun.DB) {
	t.Helper()
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(database)
	root := createInventoryRoot(t, ctx, repository, mustFixturePath(t, t.TempDir()))
	location := insertAnalysisLocation(t, ctx, database, root.ID, "album/track.flac", 1024, probeMtime())
	establishInventory(t, ctx, database, root)
	work := normalizedWork(t, ctx, repository, root, location, true, persistence.SourceAnalysisStepInput{
		Step: persistence.SourceStepSHA256, State: "failed", SafeError: sourceAnalysisControlString("digest unavailable"),
	})

	platform := settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}
	operations := service.NewSourceAnalysisOperations(
		analysisstore.NewSourceAnalysisStartStore(database), sourceAnalysisControlSetup(true), sourceAnalysisControlRuntime{},
		platform, openScanEnqueueRiver(t, database),
	)
	operation, err := operations.RetryStep(ctx, service.SourceAnalysisStepRequest{
		RootID: root.ID, LocationID: location.ID, Step: persistence.SourceStepSHA256,
		ExpectedSizeBytes: location.SizeBytes, ExpectedMtime: location.Mtime,
	})
	if err != nil {
		t.Fatalf("admit service-produced SHA retry: %v", err)
	}
	if operation.SourceAnalysisMode != persistence.SourceAnalysisModeSingleStep || operation.TargetWorkID == nil || *operation.TargetWorkID != work.ID ||
		operation.TargetStep == nil || *operation.TargetStep != string(persistence.SourceStepSHA256) || operation.ToolsReadRequired || operation.RiverJobID == nil {
		t.Fatalf("admitted operation = %+v", operation)
	}
	assertOperationHoldCounts(t, ctx, database, operation.ID, 1, 0)
	var queued int
	if err := database.NewRaw(`SELECT count(*) FROM source_analysis_step WHERE work_id=? AND step='sha256' AND state='queued' AND execution_operation_id=?`, work.ID, operation.ID).Scan(ctx, &queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("exact target step queued count = %d, want 1", queued)
	}
}

func TestSourceAnalysisSameIDRetryWithPostgreSQL(t *testing.T) {
	database := testpostgres.OpenMigratedWithRiver(t)
	for _, stale := range []bool{false, true} {
		name := "terminal retry"
		if stale {
			name = "changed source"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fixture := normalizedWorkOperationWithDatabase(t, database, mustFixturePath(t, t.TempDir()), true,
				[]persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}, {Step: persistence.SourceStepProbe, State: "pending"}})
			variantID := uuid.New()
			if _, err := database.NewRaw(`INSERT INTO media_variant
				(id,size_bytes,ffprobe_version,ffprobe_json,analysis_policy_version,observed_tags,inspected_at,applied_operation_id,audio_stream_count)
				VALUES (?,?,?,?::jsonb,?,?,?, ?,1)`, variantID, fixture.location.SizeBytes, "ffprobe version 7.1.2",
				`{"format":{"format_name":"flac"}}`, persistence.SourceAnalysisPolicyVersion, `{}`, time.Now().UTC(), uuid.New()).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := database.NewRaw(`UPDATE source_analysis_step SET state='succeeded',success_probe_variant_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='probe'`, variantID, fixture.work.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			original := fixture.batchOperation(t)
			if err := fixture.admit(t, ctx, original); err != nil {
				t.Fatal(err)
			}
			delivery := persistence.SourceAnalysisOperationDelivery{Attempt: original.Attempt, JobID: *original.RiverJobID}
			if err := fixture.repository.SettleNormalizedSourceAnalysisDelivery(ctx, original.ID, delivery, "failed", "hashing", "failed"); err != nil {
				t.Fatal(err)
			}
			operations := service.NewSourceAnalysisOperations(
				analysisstore.NewSourceAnalysisStartStore(database), sourceAnalysisControlSetup(true), sourceAnalysisControlRuntime{},
				settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, fixture.client,
			)
			if _, err := operations.RetryOperation(ctx, original.ID); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
				t.Fatalf("live River delivery retry = %v, want stale refusal", err)
			}
			if _, err := database.NewRaw(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, delivery.JobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if stale {
				if _, err := database.NewRaw(`UPDATE source_location SET size_bytes=size_bytes+1 WHERE id=?`, fixture.location.ID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			retried, err := operations.RetryOperation(ctx, original.ID)
			if stale {
				if !errors.Is(err, persistence.ErrSourceAnalysisStale) {
					t.Fatalf("changed source retry = %v, want stale refusal", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if retried.ID != original.ID || retried.RiverJobID == nil || *retried.RiverJobID != delivery.JobID || retried.Attempt != delivery.Attempt+1 {
				t.Fatalf("retried operation = %+v, original = %+v", retried, original)
			}
			if err := fixture.repository.SettleNormalizedSourceAnalysisDelivery(ctx, original.ID, delivery, "failed", "hashing", "stale"); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
				t.Fatalf("stale delivery settlement = %v", err)
			}
			assertOperationHoldCounts(t, ctx, database, original.ID, 1, 0)
			var count int
			if err := database.NewRaw(`SELECT count(*) FROM source_analysis_step WHERE work_id=? AND step='sha256' AND state='queued' AND execution_operation_id=? AND execution_operation_attempt=? AND execution_job_id=?`, fixture.work.ID, original.ID, retried.Attempt, delivery.JobID).Scan(ctx, &count); err != nil || count != 1 {
				t.Fatalf("retried step count = %d, err = %v", count, err)
			}
			if err := database.NewRaw(`SELECT count(*) FROM source_analysis_step WHERE work_id=? AND step='probe' AND state='succeeded' AND success_probe_variant_id=?`, fixture.work.ID, variantID).Scan(ctx, &count); err != nil || count != 1 {
				t.Fatalf("successful sibling count = %d, err = %v", count, err)
			}
		})
	}
}

func sourceAnalysisControlString(value string) *string { return &value }
