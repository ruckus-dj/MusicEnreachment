//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// TestListNormalizedSourceAnalysisExecutionUsesOneSnapshotWithPostgreSQL
// pauses the first work read after the queued-step query, commits a concurrent
// work update, and verifies the returned execution still describes the snapshot
// the delivery started from. Separate autocommit reads would observe the update.
func TestListNormalizedSourceAnalysisExecutionUsesOneSnapshotWithPostgreSQL(t *testing.T) {
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	fixture := normalizedWorkOperationWithDatabase(t, database, mustFixturePath(t, t.TempDir()), true,
		[]persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}})
	operation := fixture.batchOperation(t)
	admitAndRunNormalizedAnalysis(t, ctx, database, fixture.repository, fixture.client, operation)

	hook := &analysisExecutionSnapshotHook{
		table: "source_analysis_step",
		change: func(ctx context.Context) error {
			_, err := database.ExecContext(ctx, `UPDATE source_analysis_work SET origin_scan_operation_id=gen_random_uuid() WHERE id=?`, fixture.work.ID)
			return err
		},
	}
	database.AddQueryHook(hook)

	ctx, cancel := context.WithTimeout(ctx, analysisRaceTimeout)
	defer cancel()
	executions, err := fixture.repository.ListNormalizedSourceAnalysisExecution(ctx, operation.ID, operation.Attempt, *operation.RiverJobID)
	if err != nil {
		t.Fatal(err)
	}
	if !hook.changed || hook.err != nil {
		t.Fatalf("update work between reads: ran=%v, err=%v", hook.changed, hook.err)
	}
	if len(executions) != 1 {
		t.Fatalf("executions = %d, want one queued SHA-256 step", len(executions))
	}
	got := executions[0]
	if got.Work.ID != fixture.work.ID || got.Step.Step != string(persistence.SourceStepSHA256) {
		t.Fatalf("execution = work %s step %q, want %s/%s", got.Work.ID, got.Step.Step, fixture.work.ID, persistence.SourceStepSHA256)
	}
	if got.Work.OriginScanOperationID != fixture.work.OriginScanOperationID {
		t.Fatal("execution includes a work update committed after the snapshot opened")
	}
}

// TestSourceAnalysisInputSnapshotAndStaleCheckWithPostgreSQL proves the input
// preparer reads work, location, and root through the inventory repository's
// coherent snapshot and rejects invalidated work before any file IO.
func TestSourceAnalysisInputSnapshotAndStaleCheckWithPostgreSQL(t *testing.T) {
	database := testpostgres.OpenMigratedWithRiver(t)
	fixture := normalizedWorkOperationWithDatabase(t, database, mustFixturePath(t, t.TempDir()), false,
		[]persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepProbe, State: "pending"}})
	ctx, cancel := context.WithTimeout(t.Context(), analysisRaceTimeout)
	defer cancel()

	const newDisplayName = "Changed while reading"
	hook := &analysisExecutionSnapshotHook{
		table: `"source_analysis_work"`,
		change: func(ctx context.Context) error {
			_, err := database.ExecContext(ctx, `UPDATE source_root SET display_name=? WHERE id=?`, newDisplayName, fixture.root.ID)
			return err
		},
	}
	database.AddQueryHook(hook)
	work, location, root, err := fixture.repository.GetSourceAnalysisInputSnapshot(ctx, fixture.work.ID)
	if err != nil {
		t.Fatalf("read source analysis input snapshot: %v", err)
	}
	if !hook.changed || hook.err != nil {
		t.Fatalf("update root between reads: ran=%v, err=%v", hook.changed, hook.err)
	}
	if work == nil || location == nil || root == nil || work.ID != fixture.work.ID || location.ID != fixture.location.ID || root.ID != fixture.root.ID {
		t.Fatalf("input snapshot = work %v location %v root %v", work, location, root)
	}
	if work.CurrentLocationID == nil || *work.CurrentLocationID != fixture.work.LocationID {
		t.Fatalf("input snapshot current location = %v, want %s", work.CurrentLocationID, fixture.work.LocationID)
	}
	if root.DisplayName == newDisplayName {
		t.Fatal("input snapshot includes a root update committed after the work read")
	}

	if _, err := database.ExecContext(ctx, `UPDATE source_analysis_work SET invalidated_at=now(),current_location_id=NULL WHERE id=?`, fixture.work.ID); err != nil {
		t.Fatalf("invalidate work: %v", err)
	}
	preparer := service.NewSourceAnalysisInputPreparer(fixture.repository, nil, nil, nil, nil)
	_, err = preparer.PrepareMode(ctx, persistence.SourceAnalysisArtifactFence{
		WorkID: fixture.work.ID, OperationID: uuid.New(), OperationAttempt: 1, JobID: 1,
	}, "in_place")
	if !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("PrepareMode invalidated work error = %v, want ErrSourceAnalysisStale", err)
	}
}

// analysisExecutionSnapshotHook commits one competing update on another
// connection after the matching snapshot read, before the next one.
type analysisExecutionSnapshotHook struct {
	table   string
	change  func(context.Context) error
	changed bool
	err     error
}

func (*analysisExecutionSnapshotHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook *analysisExecutionSnapshotHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if hook.changed || event.Err != nil || !strings.HasPrefix(event.Query, "SELECT") ||
		!strings.Contains(event.Query, "FROM "+hook.table+" ") {
		return
	}
	hook.changed = true
	hook.err = hook.change(ctx)
}
