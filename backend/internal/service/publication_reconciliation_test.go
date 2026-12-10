package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type publicationReconciliationServiceRepository struct {
	*automaticAdmissionServiceRepository
	facts            *persistence.PublicationReconciliationContext
	parked           bool
	parkResult       bool
	parkReason       string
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

func (repository *publicationReconciliationServiceRepository) ResolvePublicationReconciliationContext(context.Context, persistence.PublicationReconciliationDeliveryGuard) (*persistence.PublicationReconciliationContext, error) {
	return repository.facts, nil
}

func (repository *publicationReconciliationServiceRepository) EvaluatePublicationReconciliationCurrent(context.Context, uuid.UUID, persistence.PublicationReconciliationDeliveryGuard, string, string) (persistence.PublicationReconciliationDecision, error) {
	repository.evaluateCalls++
	return repository.decision, repository.evaluateErr
}

func (repository *publicationReconciliationServiceRepository) AcknowledgePublicationReconciliationNoop(_ context.Context, _ persistence.PublicationReconciliationDeliveryGuard, _ *persistence.PublicationReconciliationNoop) (bool, error) {
	repository.ackCalls++
	return repository.ackResult, repository.ackErr
}

func (repository *publicationReconciliationServiceRepository) AcknowledgePublicationReconciliationUnpublished(_ context.Context, _ uuid.UUID, _ persistence.PublicationReconciliationDeliveryGuard) (bool, error) {
	repository.unpublishedCalls++
	return repository.unpublishedAck, repository.unpublishedErr
}

func (repository *publicationReconciliationServiceRepository) ParkPublicationReconciliationBusyAttempt(_ context.Context, _ persistence.PublicationReconciliationDeliveryGuard, generation int64, reason string) (bool, error) {
	if generation != repository.facts.RequestedGeneration {
		return false, nil
	}
	repository.parked = repository.parkResult
	repository.parkReason = reason
	return repository.parkResult, nil
}

type pendingPublicationUpdatesTestRepository struct {
	publicationReconciliationServiceRepository
	pending  []persistence.PublicationReconciliationDeliveryGuard
	failedID uuid.UUID
	readErr  error
	resolved []persistence.PublicationReconciliationDeliveryGuard
}

func (repository *pendingPublicationUpdatesTestRepository) ReadPendingPublicationUpdate(
	_ context.Context, epoch, positionID uuid.UUID,
) (*persistence.PublicationReconciliationDeliveryGuard, error) {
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
) ([]persistence.PublicationReconciliationDeliveryGuard, error) {
	return repository.pending, nil
}

func (repository *pendingPublicationUpdatesTestRepository) ResolvePublicationReconciliationContext(
	_ context.Context, guard persistence.PublicationReconciliationDeliveryGuard,
) (*persistence.PublicationReconciliationContext, error) {
	repository.resolved = append(repository.resolved, guard)
	return repository.facts, nil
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
			guard := persistence.PublicationReconciliationDeliveryGuard{
				OutputEpoch: uuid.New(), PositionID: uuid.New(), ObservedGeneration: 3,
			}
			repository := &pendingPublicationUpdatesTestRepository{
				publicationReconciliationServiceRepository: publicationReconciliationServiceRepository{
					facts: &persistence.PublicationReconciliationContext{
						ReleaseID: uuid.New(), RequestedGeneration: 3,
						HasCurrentPublication: true, HasActiveAttempt: tt.active,
					},
					decision: persistence.PublicationReconciliationDecision{
						Action: persistence.AllNoop, Noop: &persistence.PublicationReconciliationNoop{},
					},
					ackResult: true, parkResult: true,
				},
			}
			if tt.pending {
				repository.pending = []persistence.PublicationReconciliationDeliveryGuard{guard}
			}
			service := newLibraryPublications(repository, nil, nil, tools.Platform{}).
				WithPublicationCoordinator(publication.NewCoordinator())
			if err := service.ApplyPendingPublicationChanges(t.Context(), guard.OutputEpoch, guard.PositionID); err != nil {
				t.Fatal(err)
			}
			if repository.parked || repository.ackCalls != tt.wantAck || repository.evaluateCalls != tt.wantAck {
				t.Fatalf("parked=%t, acknowledged=%d, evaluated=%d", repository.parked, repository.ackCalls, repository.evaluateCalls)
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
		pending: []persistence.PublicationReconciliationDeliveryGuard{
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
	if repository.parked {
		t.Fatalf("parked=%v reason=%q", repository.parked, repository.parkReason)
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

func TestReconcilePublicationDefersRetainedAttempts(t *testing.T) {
	t.Run("retained attempt", func(t *testing.T) {
		base, runtime, _, _, guard := automaticAdmissionFixture(t)
		repository := &publicationReconciliationServiceRepository{
			automaticAdmissionServiceRepository: base,
			parkResult:                          true,
			facts: &persistence.PublicationReconciliationContext{
				ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 2, HasActiveAttempt: true,
			},
		}
		service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
		if err := service.ReconcilePublication(context.Background(), guard); err != nil {
			t.Fatalf("retained attempt was not safely parked: %v", err)
		}
		if !repository.parked || repository.parkReason != persistence.PublicationReconciliationBusyAttemptReason || base.manualCalls != 0 {
			t.Fatalf("parked=%v first admissions=%d", repository.parked, base.manualCalls)
		}
	})

	t.Run("busy condition changed", func(t *testing.T) {
		base, runtime, _, _, guard := automaticAdmissionFixture(t)
		repository := &publicationReconciliationServiceRepository{
			automaticAdmissionServiceRepository: base,
			facts: &persistence.PublicationReconciliationContext{
				ReleaseID: base.snapshot.Library.ReleaseID, RequestedGeneration: 2, HasActiveAttempt: true,
			},
		}
		service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
		if err := service.ReconcilePublication(context.Background(), guard); err == nil {
			t.Fatal("changed busy condition was reported as success")
		}
		if repository.parked || base.manualCalls != 0 {
			t.Fatalf("parked=%v first admissions=%d", repository.parked, base.manualCalls)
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
