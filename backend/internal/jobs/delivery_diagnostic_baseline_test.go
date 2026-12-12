package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestPlan18JoinedCleanupErrorMasksPrimaryFailure(t *testing.T) {
	t.Parallel()

	const secret = "private-path"
	primary := &os.PathError{Op: "open", Path: secret, Err: syscall.EACCES}
	cleanup := &pgconn.PgError{Code: "55P03", Message: secret}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	job := &rivertype.JobRow{ID: 42, Kind: "publish_track_v1", Attempt: 1}
	err := diagnoseDelivery(logger)(t.Context(), job, func(context.Context) error {
		return errors.Join(primary, cleanup)
	})
	// This is the baseline loss: the boundary classifies across the entire
	// error tree and attributes the primary filesystem failure to cleanup.
	if err == nil || err.Error() != "delivery:database_contention" {
		t.Fatalf("unexpected characterization result: %v", err)
	}
	if got := logs.String(); strings.Contains(got, secret) || !strings.Contains(got, `"sqlstate":"55P03"`) {
		t.Fatalf("unexpected execution diagnostic: %s", got)
	}
}

type busyPositionAdmitter struct{}

func (busyPositionAdmitter) AdmitAutomaticAlbumPosition(
	context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution,
) error {
	return service.ErrAutomaticAlbumCurrentPositionBusy
}

func TestPlan18OccupiedPositionKeepsSnoozeReasonWithoutOperation(t *testing.T) {
	t.Parallel()

	const position = "26abdb2c-c4a8-426f-83d9-f54b95d10cb0"
	args := persistence.AutomaticAlbumPositionArgs{PositionID: uuid.MustParse(position)}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	started := time.Now()
	job := &rivertype.JobRow{
		ID:          42,
		Kind:        args.Kind(),
		Attempt:     2,
		AttemptedAt: &started,
		ScheduledAt: started,
		EncodedArgs: []byte(`{"position_id":"` + position + `"}`),
	}
	worker := NewAutomaticAlbumPositionWorker(busyPositionAdmitter{}, nil, nil)
	err := diagnoseDelivery(logger)(t.Context(), job, func(ctx context.Context) error {
		return worker.Work(ctx, &river.Job[persistence.AutomaticAlbumPositionArgs]{JobRow: job, Args: args})
	})
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration <= 0 {
		t.Fatalf("resource contention must defer delivery, got %v", err)
	}
	got := logs.String()
	if !strings.Contains(got, `"reason":"resource_busy"`) ||
		!strings.Contains(got, `"position_id":"`+position+`"`) ||
		strings.Contains(got, `"operation_id"`) || strings.Contains(got, `"next_retry_at"`) {
		t.Fatalf("unexpected execution diagnostic: %s", got)
	}
}

func TestPlan18CorruptDeliveryOutputDoesNotInventFacts(t *testing.T) {
	t.Parallel()

	started := time.Date(2026, 12, 12, 20, 1, 0, 0, time.UTC)
	for _, tt := range []struct {
		name     string
		metadata string
	}{
		{"wrong field type", `{"output":{"delivery_reason":"http_status","delivery_attempted_at":"2026-12-12T20:01:00Z","delivery_http_status":"private-value"}}`},
		{"unrecognized reason", `{"output":{"delivery_reason":"private-value","delivery_attempted_at":"2026-12-12T20:01:00Z","delivery_http_status":503}}`},
		{"previous execution", `{"output":{"delivery_reason":"http_status","delivery_attempted_at":"2026-12-12T20:00:00Z","delivery_http_status":503}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			job := &rivertype.JobRow{
				ID:          42,
				Kind:        "automatic_album_position_v1",
				Attempt:     1, // The committed snooze restores the previous attempt counter.
				AttemptedAt: &started,
				ScheduledAt: started.Add(time.Second),
				Metadata:    []byte(tt.metadata),
			}
			logDeliverySettlement(t.Context(), logger, &river.Event{Kind: river.EventKindJobSnoozed, Job: job})
			got := logs.String()
			if !strings.Contains(got, `"reason":"reason_unknown"`) ||
				!strings.Contains(got, `"next_retry_at":"2026-12-12T20:01:01Z"`) ||
				strings.Contains(got, "private-value") || strings.Contains(got, `"http_status"`) {
				t.Fatalf("unexpected settlement diagnostic: %s", got)
			}
		})
	}
}
