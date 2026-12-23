package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic/testerrno"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestPlan18CleanupErrorDoesNotMaskPrimaryFailure(t *testing.T) {
	t.Parallel()

	const secret = "private-path"
	primary := deliverydiagnostic.WithFacts(&os.PathError{Op: "open", Path: secret, Err: testerrno.AccessDenied}, deliverydiagnostic.Facts{
		Action: deliverydiagnostic.ActionCreateWriterMarker,
		Stage:  deliverydiagnostic.StagePreparingFile,
		Role:   deliverydiagnostic.RoleWriterMarker,
		Reason: deliverydiagnostic.ReasonPermissionDenied,
	})
	cleanup := &pgconn.PgError{Code: "55P03", Message: secret}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	job := &rivertype.JobRow{ID: 42, Kind: "publish_track_v1", Attempt: 1}
	err := diagnoseDelivery(logger, nil)(t.Context(), job, func(context.Context) error {
		return deliverydiagnostic.WithCleanup(primary, cleanup)
	})
	if err == nil || err.Error() != "delivery:permission_denied" ||
		!errors.Is(err, testerrno.AccessDenied) || !errors.Is(err, cleanup) {
		t.Fatalf("unexpected delivery result: %v", err)
	}
	if got := logs.String(); strings.Contains(got, secret) ||
		!strings.Contains(got, `"action":"create_writer_marker"`) ||
		!strings.Contains(got, `"execution_stage":"preparing_file"`) ||
		!strings.Contains(got, `"role":"writer_marker"`) ||
		!strings.Contains(got, `"os_code":`+strconv.Itoa(int(testerrno.AccessDenied))+`,`) ||
		!strings.Contains(got, `"cleanup":{"reason":"database_contention"`) ||
		!strings.Contains(got, `"sqlstate":"55P03"`) {
		t.Fatalf("unexpected execution diagnostic: %s", got)
	}
}

type busyPositionAdmitter struct{ err error }

func (admitter busyPositionAdmitter) AdmitAutomaticAlbumPosition(
	context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution,
) error {
	return admitter.err
}

func TestPlan18OccupiedPositionLogsSnoozeReasonAndOwner(t *testing.T) {
	t.Parallel()

	const position = "26abdb2c-c4a8-426f-83d9-f54b95d10cb0"
	const owner = "ce68596c-f880-46cf-9ac8-627c703e0e53"
	args := persistence.AutomaticAlbumPositionArgs{PositionID: uuid.MustParse(position)}
	for _, tt := range []struct {
		name      string
		err       error
		wantOwner bool
	}{
		{"owner unavailable", service.ErrAutomaticAlbumCurrentPositionBusy, false},
		{"owner known", service.AutomaticAlbumPositionBusy{OwnerOperationID: uuid.MustParse(owner)}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			started := time.Now()
			job := &rivertype.JobRow{
				ID:          42,
				Kind:        args.Kind(),
				Attempt:     2,
				AttemptedAt: &started,
				ScheduledAt: started,
				EncodedArgs: []byte(`{"position_id":"` + position + `"}`),
			}
			worker := NewAutomaticAlbumPositionWorker(busyPositionAdmitter{err: tt.err}, nil, nil)
			err := diagnoseDelivery(logger, nil)(t.Context(), job, func(ctx context.Context) error {
				return worker.Work(ctx, &river.Job[persistence.AutomaticAlbumPositionArgs]{JobRow: job, Args: args})
			})
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) || snooze.Duration <= 0 || strings.Contains(err.Error(), owner) {
				t.Fatalf("resource contention must defer delivery without exposing the owner, got %v", err)
			}
			for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
				if strings.Contains(line, `"stage":"worker_execution"`) {
					if !strings.Contains(line, `"reason":"album_position_busy"`) ||
						!strings.Contains(line, `"impact":"waiting"`) ||
						!strings.Contains(line, `"retry_condition":"resource_available"`) ||
						!strings.Contains(line, `"position_id":"`+position+`"`) ||
						strings.Contains(line, `"owner_operation_id":"`+owner+`"`) != tt.wantOwner ||
						strings.Contains(line, `"operation_id"`) || strings.Contains(line, `"next_retry_at"`) {
						t.Errorf("unexpected execution diagnostic: %s", line)
					}
				} else if strings.Contains(line, owner) {
					t.Errorf("owner leaked outside execution diagnostic: %s", line)
				}
			}
			if !strings.Contains(logs.String(), `"stage":"worker_execution"`) {
				t.Fatal("execution diagnostic was not logged")
			}
		})
	}
}

func TestPlan18CorruptDeliveryOutputDoesNotInventFacts(t *testing.T) {
	t.Parallel()

	started := time.Date(2026, 12, 12, 20, 1, 0, 0, time.UTC)
	for _, tt := range []struct {
		name     string
		metadata string
		reason   string
		facts    []string
	}{
		{"wrong field type", `{"output":{"delivery_reason":"http_status","delivery_attempt":2,"delivery_attempted_at":"2026-12-12T20:01:00Z","delivery_http_status":"private-value"}}`, "http_status", nil},
		{"unrecognized reason", `{"output":{"delivery_reason":"private-value","delivery_attempt":2,"delivery_attempted_at":"2026-12-12T20:01:00Z","delivery_http_status":206,"delivery_action":"private-value","delivery_stage":"http_request","delivery_os_code":[],"delivery_sqlstate":"40001","delivery_cleanup":{"delivery_reason":[],"delivery_os_code":13,"delivery_stage":"cleaning_up"}}}`, "reason_unknown",
			[]string{`"http_status":206`, `"execution_stage":"http_request"`, `"sqlstate":"40001"`, `"cleanup":{"reason":"reason_unknown","execution_stage":"cleaning_up","os_code":13}`}},
		{"previous execution", `{"output":{"delivery_reason":"http_status","delivery_attempt":2,"delivery_attempted_at":"2026-12-12T20:00:00Z","delivery_http_status":503}}`, "reason_unknown", nil},
		{"wrong attempt", `{"output":{"delivery_reason":"http_status","delivery_attempt":1,"delivery_attempted_at":"2026-12-12T20:01:00Z","delivery_http_status":503}}`, "reason_unknown", nil},
		{"missing attempt", `{"output":{"delivery_reason":"http_status","delivery_attempted_at":"2026-12-12T20:01:00Z","delivery_http_status":503}}`, "reason_unknown", nil},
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
			if !strings.Contains(got, `"reason":"`+tt.reason+`"`) ||
				!strings.Contains(got, `"next_retry_at":"2026-12-12T20:01:01Z"`) ||
				strings.Contains(got, "private-value") || len(tt.facts) == 0 && strings.Contains(got, `"http_status":`) {
				t.Fatalf("unexpected settlement diagnostic: %s", got)
			}
			for _, fact := range tt.facts {
				if !strings.Contains(got, fact) {
					t.Errorf("missing valid fact %s in %s", fact, got)
				}
			}
		})
	}
}
