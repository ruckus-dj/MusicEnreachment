package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// TestOperationEndpointsExposeTheScanTargetSourceRootID pins the wire contract a
// root page depends on: GET /operations and GET /operations/{id} carry the
// source root of a scan, so a page opened for one root can tell its scan apart
// from a scan of another root, while install and move responses keep the field
// omitted.
func TestOperationEndpointsExposeTheScanTargetSourceRootID(t *testing.T) {
	rootID, installationID := uuid.New(), uuid.New()
	scanID, installID, moveID := uuid.New(), uuid.New(), uuid.New()
	repository := &transitionOperationsRepository{rows: map[uuid.UUID]*persistence.Operation{
		scanID: {
			ID: scanID, Kind: service.SourceScanOperationKind, State: "running", Stage: service.SourceScanStageTraversing,
			TargetSourceRootID: &rootID,
		},
		installID: {
			ID: installID, Kind: "install", State: "running", Stage: "download",
			TargetInstallationID: &installationID,
		},
		moveID: {ID: moveID, Kind: "move_tools_root", State: "running", Stage: "moving"},
	}}
	router := chi.NewRouter()
	huma := api.New(router)
	api.RegisterAll(huma, api.Dependencies{Operations: service.NewOperations(repository)})

	scan := decodeOperationBody(t, transitionRequest(t, router, http.MethodGet, "/operations/"+scanID.String(), ""))
	if scan["target_source_root_id"] != rootID.String() {
		t.Fatalf("scan target_source_root_id = %v, want %s", scan["target_source_root_id"], rootID)
	}

	install := decodeOperationBody(t, transitionRequest(t, router, http.MethodGet, "/operations/"+installID.String(), ""))
	if _, present := install["target_source_root_id"]; present {
		t.Fatalf("install response carries target_source_root_id = %v, want the field omitted", install["target_source_root_id"])
	}
	if install["target_installation_id"] != installationID.String() {
		t.Fatalf("install target_installation_id = %v, want %s", install["target_installation_id"], installationID)
	}

	move := decodeOperationBody(t, transitionRequest(t, router, http.MethodGet, "/operations/"+moveID.String(), ""))
	if _, present := move["target_source_root_id"]; present {
		t.Fatalf("move response carries target_source_root_id = %v, want the field omitted", move["target_source_root_id"])
	}

	list := transitionRequest(t, router, http.MethodGet, "/operations", "")
	if list.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", list.Code, list.Body.String())
	}
	var page struct {
		Operations []map[string]any `json:"operations"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode the operations page %q: %v", list.Body.String(), err)
	}
	seen := map[string]bool{}
	for _, operation := range page.Operations {
		id, _ := operation["id"].(string)
		seen[id] = true
		switch id {
		case scanID.String():
			if operation["target_source_root_id"] != rootID.String() {
				t.Fatalf("listed scan target_source_root_id = %v, want %s", operation["target_source_root_id"], rootID)
			}
		case installID.String(), moveID.String():
			if value, present := operation["target_source_root_id"]; present {
				t.Fatalf("listed %s carries target_source_root_id = %v, want the field omitted", operation["kind"], value)
			}
		}
	}
	if !seen[scanID.String()] || !seen[installID.String()] || !seen[moveID.String()] {
		t.Fatalf("listed operations omit the fixtures: %v", seen)
	}
}

func TestListOperationsCanRequestOnlyActiveSourceScans(t *testing.T) {
	rootID := uuid.New()
	scan := persistence.Operation{
		ID: uuid.New(), Kind: service.SourceScanOperationKind, State: "queued",
		TargetSourceRootID: &rootID,
	}
	repository := &activeSourceScanAPIRepository{
		transitionOperationsRepository: &transitionOperationsRepository{},
		scan:                           scan,
	}
	router := chi.NewRouter()
	api.RegisterAll(api.New(router), api.Dependencies{Operations: service.NewOperations(repository)})

	response := decodeOperationBody(t, transitionRequest(t, router, http.MethodGet, "/operations?active_source_scans=true", ""))
	operations, ok := response["operations"].([]any)
	if !ok || len(operations) != 1 {
		t.Fatalf("operations=%#v, want one active scan", response["operations"])
	}
	operation, ok := operations[0].(map[string]any)
	if !ok || operation["id"] != scan.ID.String() || operation["target_source_root_id"] != rootID.String() {
		t.Fatalf("operation=%#v, want scan %s for root %s", operations[0], scan.ID, rootID)
	}
}

type activeSourceScanAPIRepository struct {
	*transitionOperationsRepository
	scan persistence.Operation
}

type currentOperationsAPIRepository struct {
	*transitionOperationsRepository
	rows []persistence.CurrentOperationRow
}

func (repository *currentOperationsAPIRepository) ListCurrentOperationsWithIssueCount(context.Context, persistence.CurrentOperationsFilter) ([]persistence.CurrentOperationRow, int, int, error) {
	var failed int
	for _, row := range repository.rows {
		if row.DisplayState == "failed" {
			failed++
		}
	}
	return repository.rows, len(repository.rows), failed, nil
}

func TestCurrentOperationsExposeRetryTimeWithoutChangingOperationState(t *testing.T) {
	t.Parallel()
	safeError := "Publication could not prepare the source file."
	retrying := persistence.Operation{
		ID: uuid.New(), Kind: "publish_track_v1", State: "running", Stage: "preparing", SafeError: &safeError,
	}
	active := retrying
	active.ID = uuid.New()
	active.SafeError = nil
	scheduledAt := time.Date(2026, 12, 8, 12, 15, 0, 0, time.UTC)
	reason, status := "http_status", http.StatusServiceUnavailable
	operationAttempt, riverAttempt := 1, 5
	durationMS := 0
	repository := &currentOperationsAPIRepository{
		transitionOperationsRepository: &transitionOperationsRepository{
			rows: map[uuid.UUID]*persistence.Operation{retrying.ID: &retrying, active.ID: &active},
		},
		rows: []persistence.CurrentOperationRow{
			{Operation: retrying, DisplayState: "waiting_retry", RetryScheduledAt: &scheduledAt,
				ApplicationAttempt: &operationAttempt, RiverAttempt: &riverAttempt,
				DeliveryReason: &reason, DeliveryHTTPStatus: &status,
				DeliveryDiagnostic: &persistence.DeliveryDiagnostic{
					Reference: "d1_00000000000000000000000000000000", Stage: "http_request",
					Action: "provider_request", OSCode: 13, SQLState: "55P03", DatabaseAction: "lock_publication_binding_rows",
					DurationMS: &durationMS, DurationBasis: deliverydiagnostic.DurationBasisHTTPExchange,
				}},
			{Operation: active, DisplayState: "running"},
		},
	}
	router := chi.NewRouter()
	api.RegisterAll(api.New(router), api.Dependencies{Operations: service.NewOperations(repository)})

	response := transitionRequest(t, router, http.MethodGet, "/operations/current?status=all", "")
	if response.Code != http.StatusOK {
		t.Fatalf("current list status=%d body=%s", response.Code, response.Body.String())
	}
	var page struct {
		Operations []map[string]any `json:"operations"`
		Total      int              `json:"total"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || page.Total != 2 || len(page.Operations) != 2 {
		t.Fatalf("decode current list: page=%+v err=%v", page, err)
	}
	for _, row := range page.Operations {
		if row["state"] != "running" || row["stage"] != "preparing" {
			t.Fatalf("unexpected durable state/stage: %v", row)
		}
	}
	if page.Operations[0]["display_state"] != "waiting_retry" || page.Operations[1]["display_state"] != "running" {
		t.Fatalf("unexpected display states: %v", page.Operations)
	}
	if got := page.Operations[0]["retry_scheduled_at"]; got != scheduledAt.Format(time.RFC3339) {
		t.Fatalf("retry_scheduled_at = %v, want %s", got, scheduledAt)
	}
	if value, present := page.Operations[1]["retry_scheduled_at"]; present {
		t.Fatalf("active row carries unexpected retry_scheduled_at = %v", value)
	}
	if page.Operations[0]["delivery_reason"] != reason || page.Operations[0]["delivery_http_status"] != float64(status) {
		t.Fatalf("retrying row lost its HTTP failure: %v", page.Operations[0])
	}
	if page.Operations[0]["safe_error"] != safeError {
		t.Fatalf("retrying row lost its independent safe error: %v", page.Operations[0])
	}
	if page.Operations[0]["operation_attempt"] != float64(operationAttempt) ||
		page.Operations[0]["river_attempt"] != float64(riverAttempt) {
		t.Fatalf("retrying row lost its distinct attempt counters: %v", page.Operations[0])
	}
	diagnostic, ok := page.Operations[0]["delivery_diagnostic"].(map[string]any)
	if !ok || len(diagnostic) != 8 || diagnostic["reference"] != "d1_00000000000000000000000000000000" ||
		diagnostic["stage"] != "http_request" || diagnostic["action"] != "provider_request" ||
		diagnostic["os_code"] != float64(13) || diagnostic["sqlstate"] != "55P03" ||
		diagnostic["database_action"] != "lock_publication_binding_rows" ||
		diagnostic["duration_ms"] != float64(0) || diagnostic["duration_basis"] != "http_exchange" {
		t.Fatalf("retrying row has unexpected diagnostic detail: %v", diagnostic)
	}
	if _, present := page.Operations[1]["delivery_diagnostic"]; present {
		t.Fatal("active row unexpectedly reports diagnostic detail")
	}
	if _, present := page.Operations[1]["delivery_http_status"]; present {
		t.Fatal("active row unexpectedly reports an HTTP failure")
	}
	detail := decodeOperationBody(t, transitionRequest(t, router, http.MethodGet, "/operations/"+retrying.ID.String(), ""))
	if value, present := detail["retry_scheduled_at"]; present {
		t.Fatalf("ordinary operation snapshot carries unexpected retry_scheduled_at = %v", value)
	}
	if _, present := detail["display_state"]; present {
		t.Fatal("ordinary operation snapshot unexpectedly includes current-list display state")
	}
	if _, present := detail["delivery_http_status"]; present {
		t.Fatal("ordinary operation snapshot unexpectedly reports an HTTP failure")
	}
	if _, present := detail["delivery_diagnostic"]; present {
		t.Fatal("ordinary operation snapshot unexpectedly reports diagnostic detail")
	}
	for _, row := range []map[string]any{page.Operations[1], detail} {
		for _, name := range []string{"operation_attempt", "river_attempt", "mandatory_artist_search", "provider_failure_diagnostic"} {
			if _, present := row[name]; present {
				t.Fatalf("row gained unconfirmed %s: %v", name, row)
			}
		}
	}
}

func TestCurrentOperationsKeepAttributedProviderEvidenceSeparate(t *testing.T) {
	t.Parallel()
	parentID, childID, legacyParentID, legacyChildID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	parentSafeError := "Matching could not finish."
	providerFailure := "A required MusicBrainz request failed."
	parentReason, childReason := "dependency_pending", "http_status"
	parentOperationAttempt, parentRiverAttempt, childRiverAttempt := 3, 2, 4
	childJobID := int64(1<<53 + 1)
	httpStatus := http.StatusTooManyRequests
	childReference := "d1_00000000000000000000000000000001"
	parentReference := "d1_00000000000000000000000000000002"
	private := "PRIVATE_SQL_OR_PROVIDER_MESSAGE"
	parentDuration, cleanupDuration := 157, 2
	repository := &currentOperationsAPIRepository{
		transitionOperationsRepository: &transitionOperationsRepository{},
		rows: []persistence.CurrentOperationRow{
			{
				Operation: persistence.Operation{
					ID: parentID, Kind: "matching_evaluation_v1", State: "failed", Attempt: parentOperationAttempt,
					SafeError: &parentSafeError,
				},
				DisplayState: "failed", ApplicationAttempt: &parentOperationAttempt,
				RiverAttempt: &parentRiverAttempt, DeliveryReason: &parentReason,
				DeliveryDiagnostic: &persistence.DeliveryDiagnostic{
					Reference: parentReference, DurationMS: &parentDuration, DurationBasis: deliverydiagnostic.DurationBasis(private),
				},
				ProviderFailure: &providerFailure,
				ProviderFailureChild: &persistence.ProviderFailureChild{
					OperationID: childID, OperationAttempt: 1, RiverJobID: childJobID, RiverAttempt: &childRiverAttempt,
					MandatoryArtistSearch: &persistence.MandatoryArtistSearchProgress{
						ReservedAttempts: 0, MaxAttempts: 3,
					},
				},
				ProviderFailureReason: &childReason, ProviderFailureHTTPStatus: &httpStatus,
				ProviderFailureDiagnostic: &persistence.DeliveryDiagnostic{
					Reference: childReference, Stage: deliverydiagnostic.StageHTTPRequest,
					Action: deliverydiagnostic.ActionProviderRequest, Role: deliverydiagnostic.RoleProviderResponse,
					Impact: deliverydiagnostic.ImpactFailed, RetryCondition: deliverydiagnostic.RetryProviderAvailable,
					NextStep: deliverydiagnostic.NextInspectLogs, SQLState: private,
					DatabaseAction: deliverydiagnostic.DatabaseAction(private),
					Cleanup: &deliverydiagnostic.Facts{
						Reason: "filesystem_error", Stage: deliverydiagnostic.StageCleaningUp,
						Action: deliverydiagnostic.ActionCleanup, OSCode: 13, SQLState: private,
						DurationMS: &cleanupDuration, DurationBasis: deliverydiagnostic.DurationBasisResponseBody,
						Role:    deliverydiagnostic.Role(private),
						Cleanup: &deliverydiagnostic.Facts{Reason: private},
					},
				},
			},
			{
				Operation:    persistence.Operation{ID: legacyParentID, Kind: "matching_evaluation_v1", State: "failed"},
				DisplayState: "failed", ProviderFailure: &providerFailure,
				ProviderFailureChild: &persistence.ProviderFailureChild{OperationID: legacyChildID},
			},
			{
				Operation:    persistence.Operation{ID: uuid.New(), Kind: "prepare_publication_cover", State: "failed", Attempt: 1},
				DisplayState: "failed",
			},
		},
	}
	router := chi.NewRouter()
	api.RegisterAll(api.New(router), api.Dependencies{Operations: service.NewOperations(repository)})

	response := transitionRequest(t, router, http.MethodGet, "/operations/current?status=all", "")
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), private) {
		t.Fatalf("unexpected current response: status=%d body=%s", response.Code, response.Body)
	}
	var page struct {
		Operations []map[string]any `json:"operations"`
		IssueCount int              `json:"issue_count"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Operations) != 3 || page.IssueCount != 3 {
		t.Fatalf("unexpected current page: %+v, %v", page, err)
	}
	parent, legacy, projected := page.Operations[0], page.Operations[1], page.Operations[2]
	if parent["id"] != parentID.String() || parent["safe_error"] != parentSafeError ||
		parent["provider_failure"] != providerFailure || parent["delivery_reason"] != parentReason ||
		parent["operation_attempt"] != float64(parentOperationAttempt) || parent["river_attempt"] != float64(parentRiverAttempt) {
		t.Fatalf("parent lost its independent facts: %+v", parent)
	}
	parentDelivery, ok := parent["delivery_diagnostic"].(map[string]any)
	if !ok || len(parentDelivery) != 1 || parentDelivery["reference"] != parentReference {
		t.Fatalf("unexpected parent diagnostic: %+v", parentDelivery)
	}
	child, ok := parent["provider_failure_diagnostic"].(map[string]any)
	if !ok || child["operation_id"] != childID.String() || child["operation_attempt"] != float64(1) ||
		child["river_attempt"] != float64(childRiverAttempt) || child["delivery_reason"] != childReason ||
		child["delivery_http_status"] != float64(httpStatus) {
		t.Fatalf("incorrect provider child facts: %+v", child)
	}
	if got := child["river_job_id"]; got != "9007199254740993" {
		t.Fatalf("river_job_id = %#v, want the exact decimal string", got)
	}
	budget, ok := child["mandatory_artist_search"].(map[string]any)
	if !ok || budget["reserved_attempts"] != float64(0) || budget["max_attempts"] != float64(3) {
		t.Fatalf("incorrect mandatory search budget: %+v", budget)
	}
	detail, ok := child["delivery_diagnostic"].(map[string]any)
	if !ok || len(detail) != 8 || detail["reference"] != childReference || detail["action"] != "provider_request" ||
		detail["stage"] != "http_request" || detail["role"] != "provider_response" || detail["impact"] != "failed" ||
		detail["retry_condition"] != "provider_available" || detail["next_step"] != "inspect_logs" {
		t.Fatalf("incorrect provider child diagnostic: %+v", detail)
	}
	cleanup, ok := detail["cleanup"].(map[string]any)
	if !ok || len(cleanup) != 6 || cleanup["reason"] != "filesystem_error" ||
		cleanup["stage"] != "cleaning_up" || cleanup["action"] != "cleanup" || cleanup["os_code"] != float64(13) ||
		cleanup["duration_ms"] != float64(2) || cleanup["duration_basis"] != "response_body" {
		t.Fatalf("incorrect secondary cleanup diagnostic: %+v", cleanup)
	}
	legacyChild, ok := legacy["provider_failure_diagnostic"].(map[string]any)
	if !ok || len(legacyChild) != 1 || legacyChild["operation_id"] != legacyChildID.String() ||
		legacy["provider_failure"] != providerFailure {
		t.Fatalf("legacy child gained guessed facts or lost approved copy: %+v", legacy)
	}
	for _, row := range []map[string]any{parent, legacy, projected} {
		if _, present := row["retry_scheduled_at"]; present {
			t.Fatalf("a retry condition or failed state is not a planned retry: %+v", row)
		}
	}
	for _, name := range []string{"operation_attempt", "river_attempt", "mandatory_artist_search", "provider_failure_diagnostic"} {
		if _, present := projected[name]; present {
			t.Fatalf("synthetic issue gained %s: %+v", name, projected)
		}
	}
}

func (repository *activeSourceScanAPIRepository) ListActiveSourceScanOperations(context.Context) ([]persistence.Operation, error) {
	return []persistence.Operation{repository.scan}, nil
}

func TestListOperationsCanRequestScopedToolDiscovery(t *testing.T) {
	failed := persistence.Operation{ID: uuid.New(), Kind: "install", State: "failed"}
	repository := &toolDiscoveryAPIRepository{
		transitionOperationsRepository: &transitionOperationsRepository{},
		operations:                     []persistence.Operation{failed},
		scan:                           persistence.Operation{ID: uuid.New(), Kind: service.SourceScanOperationKind, State: "queued"},
	}
	router := chi.NewRouter()
	api.RegisterAll(api.New(router), api.Dependencies{Operations: service.NewOperations(repository)})

	response := decodeOperationBody(t, transitionRequest(t, router, http.MethodGet, "/operations?tool_discovery=install_and_move&state=failed", ""))
	operations, ok := response["operations"].([]any)
	if !ok || len(operations) != 1 {
		t.Fatalf("operations=%#v, want one tool operation", response["operations"])
	}
	operation, ok := operations[0].(map[string]any)
	if !ok || operation["id"] != failed.ID.String() {
		t.Fatalf("operation=%#v, want %s", operations[0], failed.ID)
	}
	if !repository.installAndMove || repository.state != "failed" {
		t.Fatalf("tool discovery scope=%v state=%q, want install_and_move and failed", repository.installAndMove, repository.state)
	}

	if response := transitionRequest(t, router, http.MethodGet, "/operations?tool_discovery=install", ""); response.Code != http.StatusOK {
		t.Fatalf("install discovery status=%d body=%s", response.Code, response.Body.String())
	}
	if repository.installAndMove || repository.state != "" {
		t.Fatalf("tool discovery scope=%v state=%q, want install and the fixed state set", repository.installAndMove, repository.state)
	}

	// active_source_scans owns the request; tool discovery is not consulted.
	if response := transitionRequest(t, router, http.MethodGet, "/operations?active_source_scans=true&tool_discovery=install_and_move&state=failed", ""); response.Code != http.StatusOK {
		t.Fatalf("active scan discovery status=%d body=%s", response.Code, response.Body.String())
	}
	if repository.discoveryCalls != 2 || repository.scanCalls != 1 {
		t.Fatalf("discovery calls=%d scan calls=%d, want 2 and 1", repository.discoveryCalls, repository.scanCalls)
	}
}

type toolDiscoveryAPIRepository struct {
	*transitionOperationsRepository
	operations     []persistence.Operation
	scan           persistence.Operation
	installAndMove bool
	state          string
	discoveryCalls int
	scanCalls      int
}

func (repository *toolDiscoveryAPIRepository) ListToolDiscoveryOperations(_ context.Context, installAndMove bool, state string) ([]persistence.Operation, error) {
	repository.discoveryCalls++
	repository.installAndMove = installAndMove
	repository.state = state
	return repository.operations, nil
}

func (repository *toolDiscoveryAPIRepository) ListActiveSourceScanOperations(context.Context) ([]persistence.Operation, error) {
	repository.scanCalls++
	return []persistence.Operation{repository.scan}, nil
}

func TestCleanupOperationDetailUsesOneConsistentRead(t *testing.T) {
	operationID, artifactID := uuid.New(), uuid.New()
	repository := &operationDetailRepository{
		transitionOperationsRepository: &transitionOperationsRepository{rows: map[uuid.UUID]*persistence.Operation{
			operationID: {
				ID: operationID, Kind: service.SourceAnalysisArtifactCleanupOperationKind,
				State: "running", Stage: "cleaning_artifacts",
			},
		}},
	}
	// Simulate a worker settling both rows between two otherwise-independent
	// reads. The detail reader represents one transaction's terminal snapshot.
	finished := time.Now().UTC()
	repository.detail = &persistence.OperationWithCleanupItems{
		Operation: &persistence.Operation{
			ID: operationID, Kind: service.SourceAnalysisArtifactCleanupOperationKind,
			State: "succeeded", Stage: "finished", FinishedAt: &finished,
		},
		CleanupItems: []persistence.SourceAnalysisArtifactCleanupItem{{
			ArtifactID: artifactID, OperationID: operationID, State: "succeeded",
		}},
	}

	router := chi.NewRouter()
	huma := api.New(router)
	api.RegisterAll(huma, api.Dependencies{
		Operations:            service.NewOperations(repository),
		SourceArtifactCleanup: service.NewSourceAnalysisArtifactCleanup(nil, nil),
	})

	response := decodeOperationBody(t, transitionRequest(t, router, http.MethodGet, "/operations/"+operationID.String(), ""))
	if response["state"] != "succeeded" {
		t.Fatalf("operation state = %v, want succeeded", response["state"])
	}
	results, ok := response["cleanup_results"].([]any)
	if !ok || len(results) != 1 {
		t.Fatalf("cleanup_results = %#v, want one terminal result", response["cleanup_results"])
	}
	result, ok := results[0].(map[string]any)
	if !ok || result["state"] != "succeeded" || result["artifact_id"] != artifactID.String() {
		t.Fatalf("cleanup result = %#v, want succeeded result for %s", results[0], artifactID)
	}
	if repository.readCount != 1 {
		t.Fatalf("combined detail reads = %d, want exactly one", repository.readCount)
	}
}

type operationDetailRepository struct {
	*transitionOperationsRepository
	detail    *persistence.OperationWithCleanupItems
	readCount int
}

func (repository *operationDetailRepository) ReadOperationWithCleanupItems(_ context.Context, _ uuid.UUID) (*persistence.OperationWithCleanupItems, error) {
	repository.readCount++
	return repository.detail, nil
}

func decodeOperationBody(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode operation body %q: %v", response.Body.String(), err)
	}
	return decoded
}
