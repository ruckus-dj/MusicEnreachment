package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type rootWakeTestAdmitter struct {
	root uuid.UUID
	err  error
}

func (a *rootWakeTestAdmitter) AdmitPending(_ context.Context, root uuid.UUID) (*persistence.Operation, error) {
	a.root = root
	return nil, a.err
}

type rootWakeTestGuard struct{ err error }

func (g rootWakeTestGuard) RunInlineWork(ctx context.Context, run func(context.Context) error) error {
	if g.err != nil {
		return g.err
	}
	return run(ctx)
}

func TestSourceAnalysisRootWakeWorker(t *testing.T) {
	root, expected := uuid.New(), errors.New("admission failed")
	admitter := &rootWakeTestAdmitter{err: expected}
	err := NewSourceAnalysisRootWakeWorker(admitter, rootWakeTestGuard{}).Work(t.Context(), &river.Job[persistence.SourceAnalysisRootWakeArgs]{
		Args: persistence.SourceAnalysisRootWakeArgs{RootID: root},
	})
	if !errors.Is(err, expected) || admitter.root != root {
		t.Fatalf("admission = root %s, error %v", admitter.root, err)
	}
}

func TestSourceAnalysisRootWakeWorkerGatePrecedesAdmission(t *testing.T) {
	admitter := &rootWakeTestAdmitter{}
	job := &river.Job[persistence.SourceAnalysisRootWakeArgs]{Args: persistence.SourceAnalysisRootWakeArgs{RootID: uuid.New()}}
	err := NewSourceAnalysisRootWakeWorker(admitter, rootWakeTestGuard{err: persistence.ErrToolInstallationActive}).Work(t.Context(), job)
	if !errors.Is(err, persistence.ErrToolInstallationActive) || admitter.root != uuid.Nil {
		t.Fatalf("guard error = %v, admitted root = %s", err, admitter.root)
	}
	if err := NewSourceAnalysisRootWakeWorker(admitter).Work(t.Context(), job); err == nil || admitter.root != uuid.Nil {
		t.Fatalf("missing guard error = %v, admitted root = %s", err, admitter.root)
	}
}
