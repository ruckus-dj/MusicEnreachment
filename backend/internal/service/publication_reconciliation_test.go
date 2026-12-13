package service

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type publicationReconciliationServiceRepository struct {
	*automaticAdmissionServiceRepository
	facts            *persistence.PublicationReconciliationContext
	decision         persistence.PublicationReconciliationDecision
	evaluateErr      error
	evaluateCalls    int
	ackResult        bool
	ackErr           error
	ackCalls         int
	unpublishedAck   bool
	unpublishedErr   error
	unpublishedCalls int
}

func (repository *publicationReconciliationServiceRepository) ReadPublicationReconciliationSnapshot(context.Context, persistence.PendingPublicationUpdate) (*persistence.PublicationReconciliationSnapshot, error) {
	if repository.facts == nil {
		return nil, nil
	}
	if repository.facts.HasCurrentPublication {
		repository.evaluateCalls++
	}
	return &persistence.PublicationReconciliationSnapshot{
		PublicationReconciliationContext: *repository.facts,
		CurrentDecision:                  repository.decision,
		CurrentDecisionErr:               repository.evaluateErr,
	}, nil
}

func (repository *publicationReconciliationServiceRepository) AcknowledgePublicationReconciliationNoop(_ context.Context, _ persistence.PendingPublicationUpdate, _ *persistence.PublicationReconciliationNoop) (bool, error) {
	repository.ackCalls++
	return repository.ackResult, repository.ackErr
}

func (repository *publicationReconciliationServiceRepository) AcknowledgePublicationReconciliationUnpublished(_ context.Context, _ uuid.UUID, _ persistence.PendingPublicationUpdate) (bool, error) {
	repository.unpublishedCalls++
	return repository.unpublishedAck, repository.unpublishedErr
}

type pendingPublicationUpdatesTestRepository struct {
	publicationReconciliationServiceRepository
	pending  []persistence.PendingPublicationUpdate
	failedID uuid.UUID
	readErr  error
	resolved []persistence.PendingPublicationUpdate
}

func (repository *pendingPublicationUpdatesTestRepository) ReadPendingPublicationUpdate(
	_ context.Context, epoch, positionID uuid.UUID,
) (*persistence.PendingPublicationUpdate, error) {
	if positionID == repository.failedID {
		return nil, repository.readErr
	}
	for _, update := range repository.pending {
		if update.OutputEpoch == epoch && update.PositionID == positionID {
			return &update, nil
		}
	}
	return nil, nil
}

func (repository *pendingPublicationUpdatesTestRepository) ListPendingPublicationUpdates(
	context.Context,
) ([]persistence.PendingPublicationUpdate, error) {
	return repository.pending, nil
}

func (repository *pendingPublicationUpdatesTestRepository) ReadPublicationReconciliationSnapshot(
	ctx context.Context, guard persistence.PendingPublicationUpdate,
) (*persistence.PublicationReconciliationSnapshot, error) {
	repository.resolved = append(repository.resolved, guard)
	return repository.publicationReconciliationServiceRepository.ReadPublicationReconciliationSnapshot(ctx, guard)
}

func TestApplyPendingPublicationChanges(t *testing.T) {
	for _, tt := range []struct {
		name    string
		pending bool
		active  bool
		wantAck int
	}{
		{name: "no pending work"},
		{name: "newly retained attempt", pending: true, active: true},
		{name: "no-op without a producer or output directory", pending: true, wantAck: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			guard := persistence.PendingPublicationUpdate{
				OutputEpoch: uuid.New(), PositionID: uuid.New(), ObservedGeneration: 3,
			}
			repository := &pendingPublicationUpdatesTestRepository{
				publicationReconciliationServiceRepository: publicationReconciliationServiceRepository{
					facts: &persistence.PublicationReconciliationContext{
						ReleaseID: uuid.New(), RequestedGeneration: 3,
						HasCurrentPublication: true,
					},
					decision: persistence.PublicationReconciliationDecision{
						Action: persistence.AllNoop, Noop: &persistence.PublicationReconciliationNoop{},
					},
					ackResult: true,
				},
			}
			if tt.active {
				repository.facts = nil
			}
			if tt.pending {
				repository.pending = []persistence.PendingPublicationUpdate{guard}
			}
			service := newLibraryPublications(repository, nil, nil, tools.Platform{}).
				WithPublicationCoordinator(publication.NewCoordinator())
			if err := service.ApplyPendingPublicationChanges(t.Context(), guard.OutputEpoch, guard.PositionID); err != nil {
				t.Fatal(err)
			}
			if repository.ackCalls != tt.wantAck || repository.evaluateCalls != tt.wantAck {
				t.Fatalf("acknowledged=%d, evaluated=%d", repository.ackCalls, repository.evaluateCalls)
			}
			if tt.pending && (len(repository.resolved) != 1 || repository.resolved[0] != guard) {
				t.Fatalf("resolved guards = %+v, want [%+v]", repository.resolved, guard)
			}
			if !tt.pending && len(repository.resolved) != 0 {
				t.Fatalf("resolved guards = %+v with no pending work", repository.resolved)
			}
		})
	}
}

func TestDrainPendingPublicationChangesContinuesAfterAnError(t *testing.T) {
	epoch, broken, ready := uuid.New(), uuid.New(), uuid.New()
	readErr := errors.New("pending update failed")
	repository := &pendingPublicationUpdatesTestRepository{
		publicationReconciliationServiceRepository: publicationReconciliationServiceRepository{
			facts: &persistence.PublicationReconciliationContext{
				ReleaseID: uuid.New(), RequestedGeneration: 1,
			},
			unpublishedAck: true,
		},
		pending: []persistence.PendingPublicationUpdate{
			{OutputEpoch: epoch, PositionID: broken, ObservedGeneration: 1},
			{OutputEpoch: epoch, PositionID: ready, ObservedGeneration: 1},
		},
		failedID: broken,
		readErr:  readErr,
	}
	service := newLibraryPublications(repository, nil, nil, tools.Platform{}).
		WithPublicationCoordinator(publication.NewCoordinator())
	if err := service.DrainPendingPublicationChanges(t.Context()); !errors.Is(err, readErr) {
		t.Fatalf("DrainPendingPublicationChanges() = %v, want %v", err, readErr)
	}
	if repository.unpublishedCalls != 1 || len(repository.resolved) != 1 || repository.resolved[0].PositionID != ready {
		t.Fatalf("acknowledged=%d, resolved=%+v", repository.unpublishedCalls, repository.resolved)
	}
}

func TestReconcilePublicationDefersExistingPublicationWithoutReplacingIt(t *testing.T) {
	base, runtime, _, _, guard := automaticAdmissionFixture(t)
	repository := &publicationReconciliationServiceRepository{
		automaticAdmissionServiceRepository: base,
		facts:                               &persistence.PublicationReconciliationContext{ReleaseID: uuid.New(), RequestedGeneration: 7, HasCurrentPublication: true},
	}
	service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
	if err := service.ReconcilePublication(context.Background(), guard); err == nil {
		t.Fatal("existing publication did not preserve intent for retry")
	}
	if repository.ackCalls != 0 || repository.unpublishedCalls != 0 {
		t.Fatal("failed evaluation consumed the pending generation")
	}
}

func TestReconciliationOfIndependentPositionDoesNotWaitForPlanner(t *testing.T) {
	for _, tt := range []struct {
		name       string
		hasCurrent bool
	}{
		{name: "current no-op", hasCurrent: true},
		{name: "unpublished"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				guard := persistence.PendingPublicationUpdate{
					OutputEpoch: uuid.New(), PositionID: uuid.New(), ObservedGeneration: 1,
				}
				coordinator := publication.NewCoordinator()
				repository := &publicationReconciliationServiceRepository{
					facts: &persistence.PublicationReconciliationContext{
						ReleaseID: uuid.New(), RequestedGeneration: 1, HasCurrentPublication: tt.hasCurrent,
					},
					decision: persistence.PublicationReconciliationDecision{
						Action: persistence.AllNoop, Noop: &persistence.PublicationReconciliationNoop{},
					},
					ackResult:      true,
					unpublishedAck: true,
				}
				service := newLibraryPublications(repository, nil, nil, tools.Platform{}).
					WithPublicationCoordinator(coordinator)
				otherGuard := guard
				otherGuard.PositionID = uuid.New()
				unlock, err := service.acquireReconciliationPosition(t.Context(), otherGuard)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if err := service.ReconcilePublication(ctx, guard); err != nil {
					t.Fatalf("reconciling independent position while another planner holds its locks: %v", err)
				}
				if repository.ackCalls+repository.unpublishedCalls != 1 {
					t.Fatalf("acknowledgements: no-op=%d unpublished=%d", repository.ackCalls, repository.unpublishedCalls)
				}

				// A lock on this position must stop acknowledgement, not the snapshot.
				unlockSamePosition, err := coordinator.Acquire(t.Context(), publicationWriterResources(guard.OutputEpoch, guard.PositionID, ""))
				if err != nil {
					t.Fatal(err)
				}
				defer unlockSamePosition()
				samePositionContext, cancelSamePosition := context.WithTimeout(t.Context(), 10*time.Millisecond)
				defer cancelSamePosition()
				if err := service.ReconcilePublication(samePositionContext, guard); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("reconciling the position held by a writer: %v, want deadline exceeded", err)
				}
				if repository.ackCalls+repository.unpublishedCalls != 1 {
					t.Fatal("reconciliation acknowledged work for a position held by a writer")
				}
			})
		})
	}
}

func TestReconcilePublicationCurrentRoutesOnlyProvenNoopToAcknowledgement(t *testing.T) {
	t.Run("metadata-only provider change acknowledges without rewrite", func(t *testing.T) {
		base, runtime, _, _, guard := automaticAdmissionFixture(t)
		repository := &publicationReconciliationServiceRepository{
			automaticAdmissionServiceRepository: base,
			facts:                               &persistence.PublicationReconciliationContext{ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 1, HasCurrentPublication: true},
			decision:                            persistence.PublicationReconciliationDecision{Action: persistence.AllNoop, Noop: &persistence.PublicationReconciliationNoop{}},
			ackResult:                           true,
		}
		service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithPublicationCoordinator(publication.NewCoordinator())
		if err := service.ReconcilePublication(context.Background(), guard); err != nil {
			t.Fatalf("ReconcilePublication() error = %v", err)
		}
		if repository.ackCalls != 1 {
			t.Fatalf("acknowledgements=%d", repository.ackCalls)
		}
	})

	t.Run("all noop acknowledges without producer", func(t *testing.T) {
		base, runtime, _, _, guard := automaticAdmissionFixture(t)
		repository := &publicationReconciliationServiceRepository{
			automaticAdmissionServiceRepository: base,
			facts:                               &persistence.PublicationReconciliationContext{ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 1, HasCurrentPublication: true},
			decision:                            persistence.PublicationReconciliationDecision{Action: persistence.AllNoop, Noop: &persistence.PublicationReconciliationNoop{}},
			ackResult:                           true,
		}
		service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithPublicationCoordinator(publication.NewCoordinator())
		if err := service.ReconcilePublication(context.Background(), guard); err != nil {
			t.Fatalf("ReconcilePublication() error = %v", err)
		}
		if repository.evaluateCalls != 1 || repository.ackCalls != 1 {
			t.Fatalf("evaluations=%d acknowledgements=%d", repository.evaluateCalls, repository.ackCalls)
		}
	})

	t.Run("stale acknowledgement retries", func(t *testing.T) {
		base, runtime, _, _, guard := automaticAdmissionFixture(t)
		repository := &publicationReconciliationServiceRepository{
			automaticAdmissionServiceRepository: base,
			facts:                               &persistence.PublicationReconciliationContext{ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 1, HasCurrentPublication: true},
			decision:                            persistence.PublicationReconciliationDecision{Action: persistence.AllNoop, Noop: &persistence.PublicationReconciliationNoop{}},
		}
		service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithPublicationCoordinator(publication.NewCoordinator())
		if err := service.ReconcilePublication(context.Background(), guard); err == nil {
			t.Fatal("stale no-op acknowledgement succeeded")
		}
		if repository.ackCalls != 1 {
			t.Fatalf("acknowledgements=%d", repository.ackCalls)
		}
	})

	t.Run("acknowledgement error retries", func(t *testing.T) {
		base, runtime, _, _, guard := automaticAdmissionFixture(t)
		repository := &publicationReconciliationServiceRepository{
			automaticAdmissionServiceRepository: base,
			facts:                               &persistence.PublicationReconciliationContext{ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 1, HasCurrentPublication: true},
			decision:                            persistence.PublicationReconciliationDecision{Action: persistence.AllNoop, Noop: &persistence.PublicationReconciliationNoop{}},
			ackErr:                              errors.New("acknowledgement failed"),
		}
		service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithPublicationCoordinator(publication.NewCoordinator())
		if err := service.ReconcilePublication(context.Background(), guard); err == nil {
			t.Fatal("acknowledgement error was ignored")
		}
		if repository.ackCalls != 1 {
			t.Fatalf("acknowledgements=%d", repository.ackCalls)
		}
	})

	t.Run("invalid decision never acknowledges", func(t *testing.T) {
		base, runtime, _, _, guard := automaticAdmissionFixture(t)
		repository := &publicationReconciliationServiceRepository{
			automaticAdmissionServiceRepository: base,
			facts:                               &persistence.PublicationReconciliationContext{ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 1, HasCurrentPublication: true},
			decision:                            persistence.PublicationReconciliationDecision{Action: persistence.AllNoop},
		}
		service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithPublicationCoordinator(publication.NewCoordinator())
		if err := service.ReconcilePublication(context.Background(), guard); err == nil {
			t.Fatal("all-noop decision without witness succeeded")
		}
		if repository.ackCalls != 0 {
			t.Fatalf("acknowledgements=%d", repository.ackCalls)
		}
	})

	t.Run("evaluation error never acknowledges", func(t *testing.T) {
		base, runtime, _, _, guard := automaticAdmissionFixture(t)
		repository := &publicationReconciliationServiceRepository{
			automaticAdmissionServiceRepository: base,
			facts:                               &persistence.PublicationReconciliationContext{ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 1, HasCurrentPublication: true},
			evaluateErr:                         errors.New("evaluation failed"),
		}
		service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithPublicationCoordinator(publication.NewCoordinator())
		if err := service.ReconcilePublication(context.Background(), guard); err == nil {
			t.Fatal("evaluation error was ignored")
		}
		if repository.ackCalls != 0 {
			t.Fatalf("acknowledgements=%d", repository.ackCalls)
		}
	})
}

func TestReconcilePublicationUnpublishedAcknowledgesWithoutFirstAdmission(t *testing.T) {
	base, runtime, _, _, guard := automaticAdmissionFixture(t)
	repository := &publicationReconciliationServiceRepository{
		automaticAdmissionServiceRepository: base,
		facts: &persistence.PublicationReconciliationContext{
			ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 3,
		},
		unpublishedAck: true,
	}
	service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).WithPublicationCoordinator(publication.NewCoordinator())
	if err := service.ReconcilePublication(context.Background(), guard); err != nil {
		t.Fatalf("ReconcilePublication() error = %v", err)
	}
	if repository.unpublishedCalls != 1 || repository.ackCalls != 0 || repository.evaluateCalls != 0 || base.manualCalls != 0 {
		t.Fatalf("unpublished acknowledgements=%d current acknowledgements=%d evaluations=%d first admissions=%d", repository.unpublishedCalls, repository.ackCalls, repository.evaluateCalls, base.manualCalls)
	}
}

func TestAutomaticFirstSourceChoiceReportsManualStreamOnlyWhenNoSafeCandidate(t *testing.T) {
	base, _, _, _, _ := automaticAdmissionFixture(t)
	stream := base.snapshot.Sources[0]
	stream.AudioStreamCount = 2
	stream.RequiresExplicitStreamSelection = true
	_, reason, err := automaticFirstSourceChoiceWithReason(&persistence.LibraryFirstPublicationContext{Sources: []persistence.FirstPublicationSource{stream}}, publication.AudioFormatMKA)
	if err == nil || reason != "manual_stream_selection" {
		t.Fatalf("choice reason/error = %q/%v, want manual stream selection", reason, err)
	}
}
