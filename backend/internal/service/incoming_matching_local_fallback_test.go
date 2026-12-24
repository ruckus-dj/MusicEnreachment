package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type reconcileOutageFallbackStub struct {
	runID         uuid.UUID
	generation    int64
	target        persistence.MatchingLayoutTarget
	applyErr      error
	settlementErr error
	commits       []persistence.AutomaticLocalFallbackCommit
	settlements   []persistence.AutomaticLocalFallbackSettlement
}

func (stub *reconcileOutageFallbackStub) CurrentMatchingMusicBrainzOutageFallback(_ context.Context, _ uuid.UUID, generation int64) (uuid.UUID, error) {
	if generation == stub.generation {
		return stub.runID, nil
	}
	return uuid.Nil, nil
}

func (stub *reconcileOutageFallbackStub) CaptureMatchingLayoutTarget(context.Context, uuid.UUID) (persistence.MatchingLayoutTarget, error) {
	return stub.target, nil
}

func (stub *reconcileOutageFallbackStub) ApplyAutomaticLocalFallback(_ context.Context, commit persistence.AutomaticLocalFallbackCommit) (persistence.AutomaticLocalFallbackResult, error) {
	stub.commits = append(stub.commits, commit)
	if stub.applyErr != nil {
		return persistence.AutomaticLocalFallbackResult{}, stub.applyErr
	}
	return persistence.AutomaticLocalFallbackResult{Applied: true}, nil
}

func (stub *reconcileOutageFallbackStub) SettleAutomaticLocalFallbackManual(_ context.Context, settlement persistence.AutomaticLocalFallbackSettlement) error {
	stub.settlements = append(stub.settlements, settlement)
	return stub.settlementErr
}

type reconcileLocalLayoutStub struct {
	layout MatchingLocalLayoutStage
}

func (stub reconcileLocalLayoutStub) CalculateLayout(context.Context, []persistence.IncomingGroupingCapture, float64) (MatchingLocalLayoutStage, error) {
	return stub.layout, nil
}

// TestCurrentReconciliationHandlesOutageLocalFallbackBeforeArtistAdmission
// protects the continuation boundary: an outage-specific generation must never
// also admit MusicBrainz, a later generation must continue to ordinary
// admission, and a proved absence must settle as fenced manual review without
// partial application.
func TestCurrentReconciliationHandlesOutageLocalFallbackBeforeArtistAdmission(t *testing.T) {
	delivery := IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9}
	releaseID := uuid.New()
	selected := MatchingLocalLayoutStage{
		Stage: MatchingLayoutStage{
			Decision:          MatchingLayoutSelection{Status: MatchingLayoutSelectionSelected},
			ProviderReleaseID: &releaseID,
			Assignments:       []MatchingLayoutAssignment{{FileMemberID: domain.MediaVariantID{10}, ProviderTrackID: uuid.New()}},
		},
		HeaderDigest: "headers",
		ReleaseIDs:   []uuid.UUID{releaseID},
		LayoutDigest: "layout",
	}
	negative := MatchingLocalLayoutStage{
		Stage:        MatchingLayoutStage{Decision: MatchingLayoutSelection{Status: MatchingLayoutSelectionNone}},
		HeaderDigest: "headers",
	}
	newReconciler := func(groupID uuid.UUID, requestGeneration int64, outage *reconcileOutageFallbackStub, layout MatchingLocalLayoutStage) (*IncomingMatchingReconciliation, *reconcileProviderStub, *reconcileAdmissionStub, *reconcileCurrentRequestsStub) {
		provider, admission := &reconcileProviderStub{}, &reconcileAdmissionStub{}
		requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{{GroupID: groupID, RequestedGeneration: requestGeneration}}}
		reconciler := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{reconcileTestSnapshot(t, map[uuid.UUID]string{groupID: "Artist"}, nil)}, provider, admission, reconcileRiverStub{}, requests).
			WithLocalFallback(outage, reconcileLocalLayoutStub{layout: layout})
		return reconciler, provider, admission, requests
	}

	t.Run("applies full layout without artist admission", func(t *testing.T) {
		groupID, runID := uuid.New(), uuid.New()
		outage := &reconcileOutageFallbackStub{runID: runID, generation: 8}
		reconciler, provider, admission, requests := newReconciler(groupID, 8, outage, selected)
		if err := reconciler.ReconcileCurrent(context.Background(), delivery); err != nil {
			t.Fatal(err)
		}
		if len(provider.queries) != 0 || len(admission.groups) != 0 || len(requests.acked) != 0 {
			t.Fatalf("queries=%v admissions=%v acknowledgements=%#v", provider.queries, admission.groups, requests.acked)
		}
		if len(outage.commits) != 1 || outage.commits[0].GroupID != groupID || outage.commits[0].OutageRunID != runID || outage.commits[0].ObservedRequestGeneration != 8 {
			t.Fatalf("commits=%#v", outage.commits)
		}
	})

	t.Run("later generation continues to artist admission", func(t *testing.T) {
		groupID := uuid.New()
		outage := &reconcileOutageFallbackStub{runID: uuid.New(), generation: 4}
		reconciler, provider, admission, requests := newReconciler(groupID, 8, outage, selected)
		if err := reconciler.ReconcileCurrent(context.Background(), delivery); err != nil {
			t.Fatal(err)
		}
		if len(provider.queries) != 1 || len(admission.groups) != 1 || admission.groups[0] != groupID || len(outage.commits) != 0 {
			t.Fatalf("queries=%v admissions=%v commits=%#v", provider.queries, admission.groups, outage.commits)
		}
		if len(requests.acked) != 1 || requests.acked[0].GroupID != groupID || requests.acked[0].RequestedGeneration != 8 {
			t.Fatalf("acknowledgements=%#v", requests.acked)
		}
	})

	t.Run("no usable layout settles manual without admitting", func(t *testing.T) {
		groupID, runID := uuid.New(), uuid.New()
		target := persistence.MatchingLayoutTarget{Evidence: []byte(`{"schema_version":1}`)}
		outage := &reconcileOutageFallbackStub{runID: runID, generation: 8, target: target}
		reconciler, provider, admission, requests := newReconciler(groupID, 8, outage, negative)
		if err := reconciler.ReconcileCurrent(context.Background(), delivery); err != nil {
			t.Fatal(err)
		}
		if len(provider.queries) != 0 || len(admission.groups) != 0 || len(outage.commits) != 0 {
			t.Fatalf("queries=%v admissions=%v commits=%#v", provider.queries, admission.groups, outage.commits)
		}
		if len(requests.acked) != 0 {
			t.Fatalf("negative settlement bypassed the fenced repository: acknowledgements=%#v", requests.acked)
		}
		if len(outage.settlements) != 1 {
			t.Fatalf("settlements=%#v", outage.settlements)
		}
		settlement := outage.settlements[0]
		if settlement.GroupID != groupID || settlement.OutageRunID != runID || settlement.ObservedRequestGeneration != 8 ||
			string(settlement.LayoutTarget) != string(target.Evidence) || settlement.HeaderDigest != "headers" ||
			len(settlement.ReleaseIDs) != 0 || settlement.LayoutDigest != "" {
			t.Fatalf("settlement=%#v", settlement)
		}
	})

	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "disabled Local defers settlement", err: persistence.ErrCatalogDisabled},
		{name: "negative settlement conflict defers", err: fmt.Errorf("stale: %w", persistence.ErrIncomingMatchConflict)},
		{name: "negative settlement refresh defers", err: fmt.Errorf("stale: %w", persistence.ErrMatchingTargetNeedsRefresh)},
		{name: "negative settlement catalog contention defers", err: fmt.Errorf("busy: %w", persistence.ErrMatchingLocalCatalogLocked)},
	} {
		t.Run(test.name, func(t *testing.T) {
			groupID := uuid.New()
			outage := &reconcileOutageFallbackStub{runID: uuid.New(), generation: 8, settlementErr: test.err}
			reconciler, provider, admission, requests := newReconciler(groupID, 8, outage, negative)
			err := reconciler.ReconcileCurrent(context.Background(), delivery)
			if !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) {
				t.Fatalf("reconciliation error = %v, want deferred", err)
			}
			if len(provider.queries) != 0 || len(admission.groups) != 0 || len(requests.acked) != 0 {
				t.Fatalf("queries=%v admissions=%v acknowledgements=%#v", provider.queries, admission.groups, requests.acked)
			}
		})
	}

	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "disabled Local defers application", err: persistence.ErrCatalogDisabled},
		{name: "selected apply conflict defers", err: fmt.Errorf("stale: %w", persistence.ErrIncomingMatchConflict)},
		{name: "selected apply refresh defers", err: fmt.Errorf("stale: %w", persistence.ErrMatchingTargetNeedsRefresh)},
		{name: "selected apply catalog contention defers", err: fmt.Errorf("busy: %w", persistence.ErrMatchingLocalCatalogLocked)},
	} {
		t.Run(test.name, func(t *testing.T) {
			groupID := uuid.New()
			outage := &reconcileOutageFallbackStub{runID: uuid.New(), generation: 8, applyErr: test.err}
			reconciler, provider, admission, requests := newReconciler(groupID, 8, outage, selected)
			err := reconciler.ReconcileCurrent(context.Background(), delivery)
			if !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) {
				t.Fatalf("reconciliation error = %v, want deferred", err)
			}
			if len(provider.queries) != 0 || len(admission.groups) != 0 || len(requests.acked) != 0 {
				t.Fatalf("queries=%v admissions=%v acknowledgements=%#v", provider.queries, admission.groups, requests.acked)
			}
		})
	}
}
