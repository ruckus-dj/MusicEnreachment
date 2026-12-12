package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestMaintenanceDiagnosticsDoNotExposeUnderlyingError(t *testing.T) {
	var records bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&records, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	const secret = "private-path-and-token"
	cause := &os.PathError{Op: "unlink", Path: secret, Err: os.ErrPermission}
	op := uuid.New()
	logMaintenanceStage(t.Context(), "test", op, 24, 2, "cleanup", time.Now(), cause)
	for _, field := range []string{op.String(), `"job_id":24`, `"attempt":2`, `"reason":"filesystem_error"`, `"duration_ms":`} {
		if !strings.Contains(records.String(), field) {
			t.Fatalf("expected %q in maintenance log: %s", field, records.String())
		}
	}
	deliveryErr := maintenanceDeliveryError{"cleanup did not finish", cause}
	if strings.Contains(records.String(), secret) || strings.Contains(deliveryErr.Error(), secret) || !errors.Is(deliveryErr, cause) {
		t.Fatal("maintenance diagnostic exposed its underlying cause or lost error identity")
	}
	if reason := maintenanceReason(context.DeadlineExceeded); reason != "deadline_exceeded" {
		t.Fatalf("timeout reason = %s", reason)
	}
	if reason := maintenanceReason(service.ErrSourceAnalysisInputChanged); reason != "source_changed" {
		t.Fatalf("changed source reason = %s", reason)
	}
	jobID := int64(24)
	logMoveStage(t.Context(), &persistence.Operation{ID: op, Attempt: 3, RiverJobID: &jobID}, "copy", time.Now(), cause)
	logSourceAnalysisComputation(t.Context(), persistence.SourceAnalysisArtifactFence{
		WorkID: uuid.New(), OperationID: op, OperationAttempt: 1, JobID: jobID,
	}, persistence.SourceStepProbe, 2, time.Now(), service.SourceAnalysisFailed)
	for _, field := range []string{`"application_attempt":3`, `"stage":"copy"`, `"step":"probe"`, `"step_attempt":2`, `"reason":"step_failed"`} {
		if !strings.Contains(records.String(), field) {
			t.Fatalf("expected %q in stage diagnostics: %s", field, records.String())
		}
	}
	if strings.Contains(records.String(), secret) {
		t.Fatal("stage diagnostics exposed their underlying cause")
	}
}
