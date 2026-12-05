package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type missingReceiptRepository struct {
	*matchingWorkerTestRepository
	snapshot persistence.MatchingAcquisitionSnapshot
	artist   *persistence.MatchingArtistResponse
	fallback *persistence.MatchingFallbackSearchReceipt
	readErr  error
	refresh  int
	park     int
}

func (r *missingReceiptRepository) GetMatchingAcquisition(context.Context, uuid.UUID) (persistence.MatchingAcquisitionSnapshot, bool, error) {
	return r.snapshot, true, nil
}

func (r *missingReceiptRepository) GetMatchingAcquisitionAdmissionMode(context.Context, uuid.UUID) (string, bool, error) {
	if r.snapshot.Intent.SchemaVersion == 3 {
		return persistence.MatchingCanonicalFallbackMode, true, nil
	}
	return "canonical_artist_v1", true, nil
}

func (r *missingReceiptRepository) GetMatchingRunFence(context.Context, uuid.UUID) (persistence.MatchingRunFenceSnapshot, bool, error) {
	return persistence.MatchingRunFenceSnapshot{Version: 2, GroupID: uuid.New(), LayoutTarget: json.RawMessage(`{}`)}, true, nil
}

func (r *missingReceiptRepository) GetMatchingArtistResponse(context.Context, uuid.UUID, uuid.UUID) (*persistence.MatchingArtistResponse, error) {
	return r.artist, r.readErr
}

func (r *missingReceiptRepository) GetMatchingFallbackSearchReceipt(context.Context, uuid.UUID, uuid.UUID) (*persistence.MatchingFallbackSearchReceipt, error) {
	return r.fallback, r.readErr
}

func (*missingReceiptRepository) AdvanceMatchingAcquisitionForDelivery(context.Context, persistence.RiverInserter, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase, []persistence.MatchingProviderRequest) (bool, error) {
	return false, errors.New("unexpected advance")
}

func (r *missingReceiptRepository) ParkMatchingAcquisitionForDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase) (bool, error) {
	r.park++
	return true, nil
}

func (r *missingReceiptRepository) RefreshStaleArtistMatchingDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, persistence.StaleArtistMatchingFailure) (bool, error) {
	r.refresh++
	return true, nil
}

type missingReceiptProvider struct{}

func (missingReceiptProvider) PrepareOperation(context.Context, string, string, int, int, bool) (*persistence.Operation, error) {
	return nil, errors.New("unexpected provider request")
}

type missingReceiptRiver struct{}

func (missingReceiptRiver) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errors.New("unexpected job insertion")
}

func TestMatchingWorkerMissingReceiptReplansWithoutRetryingTransientErrors(t *testing.T) {
	transient := errors.New("database temporarily unavailable")
	for _, tc := range []struct {
		name        string
		version     int
		artist      *persistence.MatchingArtistResponse
		fallback    *persistence.MatchingFallbackSearchReceipt
		readErr     error
		wantRefresh int
		wantPark    int
		wantErr     error
		wantInvalid bool
	}{
		{name: "legacy artist missing", version: 2, wantRefresh: 1},
		{name: "legacy fallback missing", version: 3, wantRefresh: 1},
		{name: "transient artist read", version: 2, readErr: transient, wantErr: transient},
		{name: "transient fallback read", version: 3, readErr: transient, wantErr: transient},
		{name: "foreign artist receipt", version: 2, artist: &persistence.MatchingArtistResponse{Kind: "provider_artist_search", CacheKey: "foreign", Payload: json.RawMessage(`{"artists":[]}`)}, wantInvalid: true},
		{name: "foreign fallback receipt", version: 3, fallback: &persistence.MatchingFallbackSearchReceipt{RunID: uuid.New(), RequestID: uuid.New()}, wantInvalid: true},
		{name: "owned current artist", version: 2, artist: &persistence.MatchingArtistResponse{Kind: "provider_artist_search", CacheKey: "artist-search:0:10:artist", Payload: json.RawMessage(`{"artists":[],"count":0,"offset":0}`)}, wantPark: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := matchingWorkerTestOperation()
			requestID := uuid.New()
			request := persistence.MatchingAcquisitionProviderRequest{OperationID: requestID, Kind: "provider_artist_search", CacheKey: "artist-search:0:10:artist", Input: json.RawMessage(`{"schema_version":1,"query":"artist","offset":0,"limit":10}`)}
			phase := "admitted"
			if tc.version == 3 {
				phase = "fallback_search"
				request.Kind = "provider_release_search"
			}
			output := json.RawMessage(`{"canonical_mode":"canonical_artist_v1"}`)
			if tc.version == 3 {
				output = json.RawMessage(`{"canonical_mode":"canonical_fallback_v1"}`)
			}
			repo := &missingReceiptRepository{
				matchingWorkerTestRepository: &matchingWorkerTestRepository{operation: op, outcome: persistence.MatchingDeliveryClaimed},
				snapshot: persistence.MatchingAcquisitionSnapshot{Phase: phase, Input: json.RawMessage(`{}`), Output: output,
					Intent: persistence.MatchingAcquisitionIntent{SchemaVersion: tc.version, InitialProviderInputs: []persistence.MatchingAcquisitionProviderRequest{request}}},
				artist: tc.artist, fallback: tc.fallback, readErr: tc.readErr,
			}
			worker := NewMatchingEvaluationWorker(repo, &service.MatchingEvaluationService{}, service.NewOperations(&matchingOperationTestRepository{op: op})).
				WithAcquisition(service.NewMatchingAcquisitionService(repo, missingReceiptProvider{}, missingReceiptRiver{}))
			job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: &rivertype.JobRow{ID: *op.RiverJobID, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: op.ID}}
			err := worker.Work(context.Background(), job)
			if (tc.wantInvalid && (err == nil || errors.Is(err, service.ErrMatchingAcquisitionReceiptMissing)) ||
				!tc.wantInvalid && !errors.Is(err, tc.wantErr)) || repo.refresh != tc.wantRefresh || repo.park != tc.wantPark || repo.failCalls != 0 {
				t.Fatalf("error=%v refresh=%d park=%d fail=%d", err, repo.refresh, repo.park, repo.failCalls)
			}
		})
	}
}
