package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type artifactCleanupDrainFixture struct {
	candidates         []persistence.SourceAnalysisArtifactCleanupCandidate
	operations         []persistence.Operation
	admissions         [][]uuid.UUID
	blockedAtAdmission map[uuid.UUID]bool
	listLimit          int
	detached           int
}

func (fixture *artifactCleanupDrainFixture) RetireDetachedSourceAnalysis(_ context.Context, limit int) (int64, error) {
	retired := min(fixture.detached, limit)
	fixture.detached -= retired
	return int64(retired), nil
}

func (*artifactCleanupDrainFixture) ListSourceAnalysisArtifactCleanupCandidates(context.Context, int) ([]persistence.SourceAnalysisArtifactCleanupCandidate, error) {
	return nil, errors.New("unexpected manual cleanup listing")
}

func (*artifactCleanupDrainFixture) AdmitSourceAnalysisArtifactCleanupWithArgsFactory(context.Context, []uuid.UUID, persistence.RiverInserter, func(uuid.UUID) river.JobArgs, *river.InsertOpts) (*persistence.Operation, error) {
	return nil, errors.New("unexpected manual cleanup admission")
}

func (fixture *artifactCleanupDrainFixture) ListAutomaticSourceAnalysisArtifactCleanupCandidatesAfter(_ context.Context, after uuid.UUID, limit int) ([]persistence.SourceAnalysisArtifactCleanupCandidate, error) {
	fixture.listLimit = limit
	candidates := slices.Clone(fixture.candidates)
	slices.SortFunc(candidates, func(a, b persistence.SourceAnalysisArtifactCleanupCandidate) int {
		return bytes.Compare(a.ArtifactID[:], b.ArtifactID[:])
	})
	page := make([]persistence.SourceAnalysisArtifactCleanupCandidate, 0, limit)
	for _, candidate := range candidates {
		if bytes.Compare(candidate.ArtifactID[:], after[:]) > 0 {
			page = append(page, candidate)
			if len(page) == limit {
				break
			}
		}
	}
	return page, nil
}

func (fixture *artifactCleanupDrainFixture) AdmitAutomaticSourceAnalysisArtifactCleanup(_ context.Context, artifactIDs []uuid.UUID, _ persistence.RiverInserter, _ func(uuid.UUID) river.JobArgs) (int, error) {
	eligible := make([]uuid.UUID, 0, len(artifactIDs))
	for _, id := range artifactIDs {
		if !fixture.blockedAtAdmission[id] {
			eligible = append(eligible, id)
		}
	}
	if len(eligible) == 0 {
		return 0, nil
	}
	snapshot, err := json.Marshal(persistence.SourceAnalysisArtifactCleanupSnapshot{ArtifactIDs: eligible})
	if err != nil {
		return 0, err
	}
	fixture.admissions = append(fixture.admissions, eligible)
	operation := persistence.Operation{
		ID: uuid.New(), Kind: persistence.SourceAnalysisArtifactCleanupOperationKind,
		State: "queued", InputSnapshot: snapshot,
	}
	fixture.operations = append(fixture.operations, operation)
	return len(eligible), nil
}

func (fixture *artifactCleanupDrainFixture) ListOperations(context.Context, ...string) ([]persistence.Operation, error) {
	return append([]persistence.Operation(nil), fixture.operations...), nil
}

type artifactCleanupDrainRiver struct{}

func (artifactCleanupDrainRiver) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errors.New("unexpected cleanup River insert")
}

func newArtifactCleanupDrainFixture(candidates []persistence.SourceAnalysisArtifactCleanupCandidate, operations []persistence.Operation) (*artifactCleanupDrainFixture, *SourceAnalysisArtifactCleanupDrain) {
	fixture := &artifactCleanupDrainFixture{candidates: candidates, operations: operations}
	cleanup := NewSourceAnalysisArtifactCleanup(fixture, artifactCleanupDrainRiver{})
	return fixture, NewSourceAnalysisArtifactCleanupDrain(cleanup, fixture)
}

func eligibleCleanupCandidate(id uuid.UUID) persistence.SourceAnalysisArtifactCleanupCandidate {
	return persistence.SourceAnalysisArtifactCleanupCandidate{ArtifactID: id, SourceRelativePath: "retired-" + id.String(), State: persistence.SourceAnalysisArtifactCleanupEligible}
}

func queuedCleanupOperation(t *testing.T, artifactIDs ...uuid.UUID) persistence.Operation {
	t.Helper()
	snapshot, err := json.Marshal(persistence.SourceAnalysisArtifactCleanupSnapshot{ArtifactIDs: artifactIDs})
	if err != nil {
		t.Fatal(err)
	}
	return persistence.Operation{ID: uuid.New(), Kind: persistence.SourceAnalysisArtifactCleanupOperationKind, State: "queued", InputSnapshot: snapshot}
}

func TestSourceAnalysisArtifactCleanupDrainSkipsReservedAndFailedArtifacts(t *testing.T) {
	first, second, fourth := uuid.UUID{15: 1}, uuid.UUID{15: 2}, uuid.UUID{15: 3}
	failed := uuid.New()
	reservedQueued, reservedRunning := uuid.New(), uuid.New()
	fixture, drain := newArtifactCleanupDrainFixture(
		[]persistence.SourceAnalysisArtifactCleanupCandidate{
			eligibleCleanupCandidate(first),
			{ArtifactID: failed, State: persistence.SourceAnalysisArtifactCleanupFailed},
			eligibleCleanupCandidate(reservedQueued),
			eligibleCleanupCandidate(reservedRunning),
			eligibleCleanupCandidate(second),
		},
		[]persistence.Operation{
			queuedCleanupOperation(t, reservedQueued),
			{ID: uuid.New(), Kind: persistence.SourceAnalysisArtifactCleanupOperationKind, State: "running", InputSnapshot: mustSnapshot(t, reservedRunning)},
			// A foreign operation kind can share the snapshot key; only cleanup
			// operations reserve cleanup work.
			{ID: uuid.New(), Kind: "analyze_source", State: "running", InputSnapshot: mustSnapshot(t, second)},
		},
	)
	admitted, err := drain.Drain(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if admitted != 2 || len(fixture.admissions) != 1 || len(fixture.admissions[0]) != 2 || fixture.admissions[0][0] != first || fixture.admissions[0][1] != second {
		t.Fatalf("first drain admitted %v (%d artifacts), want %s and %s", fixture.admissions, admitted, first, second)
	}
	if fixture.listLimit != SourceAnalysisArtifactCleanupDrainBatch {
		t.Fatalf("candidate limit=%d, want %d", fixture.listLimit, SourceAnalysisArtifactCleanupDrainBatch)
	}

	// A second pass must not select artifacts already reserved by the queued
	// operation admitted above, while still selecting newly eligible work.
	fixture.candidates = append(fixture.candidates, eligibleCleanupCandidate(fourth))
	admitted, err = drain.Drain(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if admitted != 1 || len(fixture.admissions) != 2 || len(fixture.admissions[1]) != 1 || fixture.admissions[1][0] != fourth {
		t.Fatalf("second drain admitted %v (%d artifacts), want only %s", fixture.admissions, admitted, fourth)
	}
}

func mustSnapshot(t *testing.T, artifactID uuid.UUID) json.RawMessage {
	t.Helper()
	snapshot, err := json.Marshal(persistence.SourceAnalysisArtifactCleanupSnapshot{ArtifactIDs: []uuid.UUID{artifactID}})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestSourceAnalysisArtifactCleanupDrainIsBoundedAndFailsClosed(t *testing.T) {
	t.Run("bounded batch", func(t *testing.T) {
		candidates := make([]persistence.SourceAnalysisArtifactCleanupCandidate, 0, SourceAnalysisArtifactCleanupDrainBatch+1)
		for index := 0; index < SourceAnalysisArtifactCleanupDrainBatch+1; index++ {
			candidates = append(candidates, eligibleCleanupCandidate(uuid.New()))
		}
		fixture, drain := newArtifactCleanupDrainFixture(candidates, nil)
		admitted, err := drain.Drain(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if admitted != SourceAnalysisArtifactCleanupDrainBatch || len(fixture.admissions) != 1 || len(fixture.admissions[0]) != SourceAnalysisArtifactCleanupDrainBatch {
			t.Fatalf("drain admitted %d artifacts over %d admissions, want one batch of %d", admitted, len(fixture.admissions), SourceAnalysisArtifactCleanupDrainBatch)
		}
	})

	t.Run("unreadable reservation fails closed", func(t *testing.T) {
		id := uuid.New()
		fixture, drain := newArtifactCleanupDrainFixture(
			[]persistence.SourceAnalysisArtifactCleanupCandidate{eligibleCleanupCandidate(id)},
			[]persistence.Operation{{
				ID: uuid.New(), Kind: persistence.SourceAnalysisArtifactCleanupOperationKind,
				State: "queued", InputSnapshot: json.RawMessage(`{`),
			}},
		)
		if _, err := drain.Drain(context.Background()); err == nil {
			t.Fatal("drain accepted an unreadable cleanup snapshot")
		}
		if len(fixture.admissions) != 0 {
			t.Fatalf("drain admitted %v despite an unreadable reservation", fixture.admissions)
		}
	})

	t.Run("no eligible artifacts", func(t *testing.T) {
		fixture, drain := newArtifactCleanupDrainFixture(
			[]persistence.SourceAnalysisArtifactCleanupCandidate{{ArtifactID: uuid.New(), State: persistence.SourceAnalysisArtifactCleanupFailed}},
			nil,
		)
		admitted, err := drain.Drain(context.Background())
		if err != nil || admitted != 0 || len(fixture.admissions) != 0 {
			t.Fatalf("drain of failed-only candidates = %d, %v (%d admissions); want no admission", admitted, err, len(fixture.admissions))
		}
	})
}

func TestSourceAnalysisArtifactCleanupRecoverAtStartup(t *testing.T) {
	candidates := make([]persistence.SourceAnalysisArtifactCleanupCandidate, 0, SourceAnalysisArtifactCleanupDrainBatch+1)
	for index := range SourceAnalysisArtifactCleanupDrainBatch + 1 {
		var id uuid.UUID
		binary.BigEndian.PutUint64(id[8:], uint64(index+1))
		candidates = append(candidates, eligibleCleanupCandidate(id))
	}
	candidates = append(candidates, persistence.SourceAnalysisArtifactCleanupCandidate{
		ArtifactID: uuid.UUID{0: 1}, State: persistence.SourceAnalysisArtifactCleanupFailed,
	})
	fixture, drain := newArtifactCleanupDrainFixture(candidates, nil)
	count, err := drain.RecoverAtStartup(context.Background())
	if err != nil || count != SourceAnalysisArtifactCleanupDrainBatch+1 {
		t.Fatalf("recovery admitted %d artifacts: %v", count, err)
	}
	if len(fixture.admissions) != 2 || len(fixture.admissions[0]) != SourceAnalysisArtifactCleanupDrainBatch || len(fixture.admissions[1]) != 1 {
		t.Fatalf("unexpected recovery admissions: %v", fixture.admissions)
	}
	fixture.detached = SourceAnalysisArtifactCleanupDrainBatch + 1
	if n, err := drain.Drain(t.Context()); err != nil || n != 0 || fixture.detached != 1 {
		t.Fatalf("bounded idle retirement: admitted=%d left=%d err=%v", n, fixture.detached, err)
	}
	fixture.detached = SourceAnalysisArtifactCleanupDrainBatch + 1
	if n, err := drain.RecoverAtStartup(t.Context()); err != nil || n != 0 || fixture.detached != 0 {
		t.Fatalf("startup retirement: admitted=%d left=%d err=%v", n, fixture.detached, err)
	}
}

func TestSourceAnalysisArtifactCleanupAdvancesPastBlockedPrefix(t *testing.T) {
	for _, name := range []string{"reserved at listing", "raced at admission"} {
		t.Run(name, func(t *testing.T) {
			batch := SourceAnalysisArtifactCleanupDrainBatch
			candidates := make([]persistence.SourceAnalysisArtifactCleanupCandidate, 0, batch+1)
			prefix := make([]uuid.UUID, 0, batch)
			for index := 1; index <= batch+1; index++ {
				var id uuid.UUID
				binary.BigEndian.PutUint64(id[8:], uint64(index))
				candidates = append(candidates, eligibleCleanupCandidate(id))
				if index <= batch {
					prefix = append(prefix, id)
				}
			}
			want := candidates[batch].ArtifactID
			newFixture := func() (*artifactCleanupDrainFixture, *SourceAnalysisArtifactCleanupDrain) {
				fixture, drain := newArtifactCleanupDrainFixture(candidates, nil)
				if name == "reserved at listing" {
					// The listing still sees a prefix reserved in the service's
					// earlier snapshot, for example after those operations settle.
					fixture.operations = []persistence.Operation{queuedCleanupOperation(t, prefix...)}
				} else {
					fixture.blockedAtAdmission = make(map[uuid.UUID]bool, len(prefix))
					for _, id := range prefix {
						fixture.blockedAtAdmission[id] = true
					}
				}
				return fixture, drain
			}

			fixture, drain := newFixture()
			if count, err := drain.RecoverAtStartup(t.Context()); count != 1 || err != nil {
				t.Fatalf("recover past blocked prefix: admitted %d, err=%v", count, err)
			}
			if len(fixture.admissions) != 1 || !slices.Equal(fixture.admissions[0], []uuid.UUID{want}) {
				t.Fatalf("startup admitted %v, want only %s", fixture.admissions, want)
			}

			fixture, drain = newFixture()
			if count, err := drain.Drain(t.Context()); count != 0 || err != nil {
				t.Fatalf("first pass over blocked prefix: admitted %d, err=%v", count, err)
			}
			if count, err := drain.Drain(t.Context()); count != 1 || err != nil {
				t.Fatalf("second pass after blocked prefix: admitted %d, err=%v", count, err)
			}
			if len(fixture.admissions) != 1 || !slices.Equal(fixture.admissions[0], []uuid.UUID{want}) {
				t.Fatalf("passes admitted %v, want only %s", fixture.admissions, want)
			}
			fixture.operations = fixture.operations[len(fixture.operations)-1:] // the newly admitted tail
			fixture.blockedAtAdmission = nil
			if count, err := drain.Drain(t.Context()); count != batch || err != nil {
				t.Fatalf("wrap after earlier blockers clear: admitted %d, err=%v", count, err)
			}
		})
	}
}

func TestSourceAnalysisArtifactCleanupRecoverAtStartupFailsClosed(t *testing.T) {
	fixture, drain := newArtifactCleanupDrainFixture(
		[]persistence.SourceAnalysisArtifactCleanupCandidate{eligibleCleanupCandidate(uuid.New())},
		[]persistence.Operation{{ID: uuid.New(), Kind: persistence.SourceAnalysisArtifactCleanupOperationKind, InputSnapshot: json.RawMessage(`{`)}},
	)
	if _, err := drain.RecoverAtStartup(context.Background()); err == nil || len(fixture.admissions) != 0 {
		t.Fatalf("recovery error=%v admissions=%v", err, fixture.admissions)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := drain.RecoverAtStartup(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled recovery: %v", err)
	}
}
