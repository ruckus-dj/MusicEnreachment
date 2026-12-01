package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type pendingBatchRepositoryFixture struct {
	*pendingRecoveryCacheRepositoryFixture
	batches [][]*persistence.Operation
}

func (repository *pendingBatchRepositoryFixture) CreateNormalizedSourceAnalysisOperationsAndEnqueue(_ context.Context, operations []*persistence.Operation, _ persistence.RiverBatchInserter) ([]*persistence.Operation, error) {
	repository.batches = append(repository.batches, operations)
	return operations, nil
}

type pendingBatchRiverFixture struct {
	sourceAnalysisStartRiverFixture
}

func (pendingBatchRiverFixture) InsertManyTx(context.Context, *sql.Tx, []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	return nil, nil
}

func TestPendingSourceAnalysisUsesOneBatchAdmissionForOrdinaryWork(t *testing.T) {
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootID := uuid.New()
	fixture := &pendingBatchRepositoryFixture{pendingRecoveryCacheRepositoryFixture: &pendingRecoveryCacheRepositoryFixture{
		sourceAnalysisStartRepositoryFixture: sourceAnalysisStartRepositoryFixture{operations: map[uuid.UUID]*persistence.Operation{}},
		steps:                                map[uuid.UUID][]persistence.SourceAnalysisStep{},
		details:                              map[uuid.UUID]*persistence.SourceLocationDetailSnapshot{},
	}}
	for index := 0; index < 2; index++ {
		filePath := filepath.Join(rootPath, string(rune('a'+index))+".flac")
		if err := os.WriteFile(filePath, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filePath)
		if err != nil {
			t.Fatal(err)
		}
		workID, locationID := uuid.New(), uuid.New()
		work := pendingWork(rootID, rootPath, filepath.Base(filePath), info.Size(), info.ModTime().UTC().Truncate(time.Microsecond), true)
		work.Work.ID, work.Work.LocationID = workID, locationID
		work.Work.CurrentLocationID = &locationID
		work.Location.ID = locationID
		work.Steps = []persistence.SourceAnalysisStep{{WorkID: workID, Step: string(persistence.SourceStepSHA256), State: "pending"}}
		fixture.works = append(fixture.works, work)
		fixture.steps[workID] = work.Steps
		fixture.details[workID] = &persistence.SourceLocationDetailSnapshot{Root: &work.Root, Location: &work.Location, Work: &work.Work}
	}
	service := NewSourceAnalysisOperations(fixture, sourceAnalysisStartSetupFixture(true), sourceAnalysisStartRuntimeFixture(settings.RuntimeSettings{}),
		settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, pendingBatchRiverFixture{})

	first, err := service.AdmitPending(context.Background(), rootID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fixture.batches) != 1 || len(fixture.batches[0]) != 2 {
		t.Fatalf("batch calls=%d operations=%v, want one call with two independent operations", len(fixture.batches), fixture.batches)
	}
	if first == nil || first != fixture.batches[0][0] {
		t.Fatalf("returned operation=%v, want the first admitted batch operation", first)
	}
	if len(fixture.created) != 0 {
		t.Fatalf("single-operation admission was used for %d operations", len(fixture.created))
	}
	for index, operation := range fixture.batches[0] {
		var snapshot persistence.SourceAnalysisOperationSnapshot
		if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
			t.Fatalf("decode operation %d: %v", index, err)
		}
		if len(snapshot.WorkIDs) != 1 || len(snapshot.SelectedSteps) != 1 || snapshot.SelectedSteps[0].WorkID != snapshot.WorkIDs[0] {
			t.Errorf("operation %d work/steps = %v/%v, want one work version with its own step", index, snapshot.WorkIDs, snapshot.SelectedSteps)
		}
	}
}
