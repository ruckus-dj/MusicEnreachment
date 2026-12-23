//go:build integration

package jobs

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic/testerrno"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type readDiagnosticSQLFailure struct{}

func (readDiagnosticSQLFailure) Error() string    { return "cleanup-secret SQL parameter=secret-param" }
func (readDiagnosticSQLFailure) SQLState() string { return "40001" }

// This uses the worker's real terminal-failure producer, its transactional
// diagnostic store, and a newly constructed HTTP read stack after settlement.
func TestMoveDiagnosticSurvivesReadStackRestart(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "move_tools_root", State: "running", Stage: "rolled_back",
		Attempt: 1, InputSnapshot: json.RawMessage(`{}`),
	}
	stamp := deliverydiagnostic.ExecutionStamp{Attempt: 2, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at)
		VALUES ('operation_v1',jsonb_build_object('operation_id',?::text),'running','tools',?,?) RETURNING id`,
		operation.ID, stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &stamp.JobID); err != nil {
		t.Fatal(err)
	}
	operation.RiverJobID = &stamp.JobID
	if _, err := db.NewInsert().Model(operation).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	operations := service.NewOperations(repository)
	streamServer := httptest.NewServer(api.HandlerWithDependencies(api.Dependencies{Operations: operations}))
	defer streamServer.Close()
	streams := []struct {
		path string
		want string
		body io.ReadCloser
	}{
		{path: "/operations/events", want: "event: operation-changed\ndata: {}\n\n"},
		{path: "/operations/" + operation.ID.String() + "/events", want: "event: operation-changed\ndata: " + operation.ID.String() + "\n\n"},
	}
	for i := range streams {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamServer.URL+streams[i].path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		streams[i].body = resp.Body
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatalf("stream %s: status=%s headers=%v", streams[i].path, resp.Status, resp.Header)
		}
	}
	cause := deliverydiagnostic.WithCleanup(
		fmt.Errorf("nested-secret: %w", &os.PathError{Op: "open", Path: "/private/path-secret", Err: testerrno.AccessDenied}),
		readDiagnosticSQLFailure{},
	)
	stamped, outcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, stamp))
	worker := &MoveWorker{operations: operations}
	if err := worker.fail(stamped, operation, cause); err != nil {
		t.Fatal(err)
	}
	// Both actual HTTP streams carry only invalidations; diagnostic facts are
	// fetched separately, not sent as an SSE payload.
	for _, stream := range streams {
		reader := bufio.NewReader(stream.body)
		var frame strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("read stream %s: %v", stream.path, err)
			}
			frame.WriteString(line)
			if line == "\n" {
				break
			}
		}
		if frame.String() != stream.want {
			t.Fatalf("stream %s frame = %q, want %q", stream.path, frame.String(), stream.want)
		}
	}
	facts, reported := outcome()
	if !reported || !deliverydiagnostic.FailureWasPersisted(stamped) ||
		facts.Reason != "filesystem_error" || facts.OSCode != int(testerrno.AccessDenied) ||
		facts.Action != deliverydiagnostic.ActionMoveTools || facts.Stage != deliverydiagnostic.StageMovingTools ||
		facts.Role != deliverydiagnostic.RoleTool || facts.Impact != deliverydiagnostic.ImpactFailed ||
		facts.Cleanup == nil || facts.Cleanup.SQLState != "40001" || facts.Cleanup.Reason != "database_contention" {
		t.Fatalf("unexpected committed facts: %+v, cleanup=%+v reported=%v", facts, facts.Cleanup, reported)
	}
	var persisted string
	if err := db.NewRaw(`SELECT facts::text FROM operation_delivery_diagnostic
		WHERE operation_id=? AND operation_attempt=? AND river_job_id=? AND river_attempt=? AND river_attempted_at=?
		AND business_failed AND terminal_failure`, operation.ID, operation.Attempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &persisted); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	api.RegisterAll(api.New(router), api.Dependencies{Operations: service.NewOperations(persistence.NewSetupManagerRepository(db))})
	server := httptest.NewServer(router)
	defer server.Close()
	response, err := http.Get(server.URL + "/operations/current?status=all")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("current response: status=%s body=%s err=%v", response.Status, body, err)
	}
	var page struct {
		Operations []map[string]any `json:"operations"`
	}
	if err := json.Unmarshal(body, &page); err != nil || len(page.Operations) != 1 {
		t.Fatalf("current response: %s (%v)", body, err)
	}
	row := page.Operations[0]
	diagnostic, ok := row["delivery_diagnostic"].(map[string]any)
	if !ok || row["id"] != operation.ID.String() || row["state"] != "failed" ||
		row["delivery_reason"] != "filesystem_error" || diagnostic["os_code"] != float64(testerrno.AccessDenied) ||
		diagnostic["action"] != string(deliverydiagnostic.ActionMoveTools) {
		t.Fatalf("current operation missing owner or facts: %s", body)
	}
	cleanup, ok := diagnostic["cleanup"].(map[string]any)
	if !ok || cleanup["reason"] != "database_contention" || cleanup["sqlstate"] != "40001" {
		t.Fatalf("current operation missing cleanup facts: %s", body)
	}
	for _, output := range []string{persisted, string(body)} {
		for _, secret := range []string{"nested-secret", "path-secret", "cleanup-secret", "secret-param"} {
			if strings.Contains(output, secret) {
				t.Fatalf("secret %q leaked: %s", secret, output)
			}
		}
	}
}
