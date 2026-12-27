package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type manualPickerAPIFixture struct {
	calls         int
	kind, query   string
	offset, limit int
	operation     *persistence.Operation
}

func (provider *manualPickerAPIFixture) CachedResponse(context.Context, string) (*persistence.ProviderCachedResponse, error) {
	return nil, nil
}

func (provider *manualPickerAPIFixture) PrepareOperation(_ context.Context, kind, query string, offset, limit int, _ bool) (*persistence.Operation, error) {
	provider.calls++
	provider.kind, provider.query, provider.offset, provider.limit = kind, query, offset, limit
	return provider.operation, nil
}

type manualPickerAPIRepository struct{ operation *persistence.Operation }

func (repository manualPickerAPIRepository) AdmitManualReleaseMatchingRun(
	context.Context, persistence.RiverInserter, uuid.UUID, uuid.UUID, string, *string, uuid.UUID,
	persistence.MatchingProviderRequest, persistence.ManualMatchingRunPlan,
) (*persistence.Operation, error) {
	return repository.operation, nil
}

func (repository manualPickerAPIRepository) AdmitManualPickerSearch(_ context.Context, _ persistence.RiverInserter, _ persistence.ManualPickerSearchAdmission) (*persistence.Operation, error) {
	return repository.operation, nil
}

func (manualPickerAPIRepository) GetManualPickerSearchResult(context.Context, uuid.UUID, uuid.UUID) (*persistence.ManualPickerSearchResult, error) {
	return nil, nil
}

type manualPickerAPIRiver struct{}

func (manualPickerAPIRiver) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, nil
}

func TestManualPickerSearchRouteAcceptsExplicitFirstPage(t *testing.T) {
	operation := &persistence.Operation{ID: uuid.New()}
	provider := &manualPickerAPIFixture{operation: operation}
	searches := service.NewManualPickerSearchService(manualPickerAPIRepository{operation}, provider, manualPickerAPIRiver{})
	handler := HandlerWithDependencies(Dependencies{ManualPickerSearch: searches})
	request := `{"expected_group_revision":"revision","request_id":"` + uuid.NewString() + `","entity":"artist","query":"  artist:test  ","offset":0,"limit":2}`
	recorder := incomingGroupsRequest(t, handler, http.MethodPost, "/incoming-groups/"+uuid.NewString()+"/manual-search", request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("explicit first page status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if provider.kind != "artist_search" || provider.query != "artist:test" || provider.offset != 0 || provider.limit != 2 {
		t.Fatalf("provider request kind=%q query=%q page=%d/%d", provider.kind, provider.query, provider.offset, provider.limit)
	}
}

func TestManualReleaseSelectionReturnsCanonicalID(t *testing.T) {
	groups := service.NewIncomingGroups(&incomingGroupsTestStore{captures: incomingCaptures(uuid.New())})
	if err := groups.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := groups.Snapshot(t.Context())
	if err != nil || len(snapshot.Groups) != 1 {
		t.Fatalf("incoming groups=%d err=%v", len(snapshot.Groups), err)
	}
	group := snapshot.Groups[0]
	parent := &persistence.Operation{ID: uuid.New()}
	provider := &manualPickerAPIFixture{operation: &persistence.Operation{
		ID: uuid.New(), ProviderID: new(uuid.New()), ProviderSourceID: new(uuid.New()),
		ProviderEndpoint: "https://musicbrainz.org", ProviderConfigurationIdentity: new("fixture"),
	}}
	selection := service.NewManualReleaseSelectionService(manualPickerAPIRepository{parent}, groups, provider, manualPickerAPIRiver{})
	handler := HandlerWithDependencies(Dependencies{ManualReleaseSelection: selection})
	const canonical = "abcdef01-2345-4678-9abc-def012345678"
	request := `{"expected_group_revision":"` + group.Revision + `","request_id":"` + uuid.NewString() + `","selected_release":"https://musicbrainz.org/release/ABCDEF01-2345-4678-9ABC-DEF012345678"}`
	recorder := incomingGroupsRequest(t, handler, http.MethodPost, "/incoming-groups/"+group.ID.String()+"/matching/manual-release", request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("manual release status=%d body=%s", recorder.Code, recorder.Body)
	}
	var response struct {
		OperationID uuid.UUID `json:"operation_id"`
		ReleaseID   string    `json:"release_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.OperationID != parent.ID || response.ReleaseID != canonical {
		t.Fatalf("manual release response=%+v", response)
	}
	if provider.calls != 1 || provider.kind != "release_lookup" || provider.query != canonical {
		t.Fatalf("provider calls=%d kind=%q query=%q", provider.calls, provider.kind, provider.query)
	}
}
