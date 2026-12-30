package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type reconcileOutageFallbackStub struct {
	failed        map[string]bool
	comparisons   int
	healthy       uuid.UUID
	healthyVisits int
	resumed       uuid.UUID
	changes       *persistence.LocalEditionChanges
	finalist      *catalogdb.MatchingRelease
	excluded      map[uuid.UUID]bool
	runID         uuid.UUID
	generation    int64
	target        persistence.MatchingLayoutTarget
	mbDisabled    bool
	localFirst    bool
	onCapture     func()
	requests      *reconcileCurrentRequestsStub
	saveErr       error
	saveCalls     int
	resolutions   int
	localResult   persistence.LocalCatalogResult
	applyErr      error
	settlementErr error
	commits       []persistence.AutomaticLocalFallbackCommit
	settlements   []persistence.AutomaticLocalFallbackSettlement
}

func (stub *reconcileOutageFallbackStub) CompareIncomingLocal(_ context.Context, _ uuid.UUID, _ int64, key string, compare func() error) (bool, error) {
	if stub.failed[key] {
		return true, nil
	}
	stub.comparisons++
	if err := compare(); err != nil {
		if stub.failed == nil {
			stub.failed = make(map[string]bool)
		}
		stub.failed[key] = true
		return true, nil
	}
	return false, nil
}

func (stub *reconcileOutageFallbackStub) ReadLocalEditionChanges(_ context.Context, groupID uuid.UUID, _ int64, _ bool) (*persistence.LocalEditionChanges, error) {
	if groupID == stub.healthy && groupID != uuid.Nil {
		stub.healthyVisits++
		return nil, nil
	}
	return stub.changes, nil
}

func (stub *reconcileOutageFallbackStub) UnpublishableLocalEditions(context.Context, []uuid.UUID) (map[uuid.UUID]bool, error) {
	return stub.excluded, nil
}

func (stub *reconcileOutageFallbackStub) LocalEditionFinalists(_ context.Context, ids []uuid.UUID) (catalogdb.MatchingLocalSelection, error) {
	if stub.finalist != nil && len(ids) == 1 && ids[0] == stub.finalist.ID {
		return catalogdb.MatchingLocalSelection{
			HeaderDigest: "headers",
			Layouts:      catalogdb.MatchingLocalSelectionSnapshot{Releases: []catalogdb.MatchingRelease{*stub.finalist}, Digest: "finalist"},
		}, nil
	}
	return catalogdb.MatchingLocalSelection{}, errors.New("unexpected Local finalists")
}

func (stub *reconcileOutageFallbackStub) ResolveCatalogSelection(ctx context.Context, groupID uuid.UUID, generation int64) error {
	stub.resolutions++
	request := stub.requests.requests[0]
	if request.GroupID != groupID || request.RequestedGeneration != generation || len(stub.localResult.Evidence) == 0 || len(stub.requests.acked) > 0 {
		return errors.New("catalog selection outside the pending generation")
	}
	return stub.requests.AcknowledgeCurrentRequest(ctx, groupID, generation)
}

func (stub *reconcileOutageFallbackStub) ReadCatalogPolicies(context.Context) ([]persistence.CatalogPolicy, error) {
	priority := 20
	if stub.localFirst {
		priority = 5
	}
	return []persistence.CatalogPolicy{
		{Code: "musicbrainz", Priority: 10, Enabled: !stub.mbDisabled},
		{Code: "local", Priority: priority, Enabled: true},
	}, nil
}

func (stub *reconcileOutageFallbackStub) ReadLocalCatalogResult(context.Context, uuid.UUID, int64, json.RawMessage) (persistence.LocalCatalogResult, error) {
	return stub.localResult, nil
}

func (stub *reconcileOutageFallbackStub) SaveLocalCatalogResult(_ context.Context, groupID uuid.UUID, generation int64, result persistence.LocalCatalogResult) error {
	stub.saveCalls++
	request := stub.requests.requests[0]
	if groupID != request.GroupID || generation != request.RequestedGeneration || len(stub.requests.acked) != 0 {
		return fmt.Errorf("unexpected Local save for %s generation %d, acknowledgements=%v", groupID, generation, stub.requests.acked)
	}
	if stub.saveErr != nil {
		return stub.saveErr
	}
	stub.localResult = result
	return nil
}

func (stub *reconcileOutageFallbackStub) CurrentMatchingMusicBrainzOutageFallback(_ context.Context, _ uuid.UUID, generation int64) (uuid.UUID, error) {
	if generation == stub.generation {
		return stub.runID, nil
	}
	return uuid.Nil, nil
}

func (stub *reconcileOutageFallbackStub) CaptureMatchingLayoutTarget(context.Context, uuid.UUID) (persistence.MatchingLayoutTarget, error) {
	if stub.onCapture != nil {
		stub.onCapture()
	}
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

func (stub reconcileLocalLayoutStub) CalculateLayout(context.Context, []persistence.IncomingGroupingCapture, float64, *localComparison) (MatchingLocalLayoutStage, error) {
	return stub.layout, nil
}

// TestCurrentReconciliationHandlesOutageLocalFallbackBeforeArtistAdmission
// protects the continuation boundary: an outage-specific generation must never
// also admit MusicBrainz. A later generation must save Local evidence and
// resolve both catalogs before acknowledgement.
func TestCurrentReconciliationHandlesOutageLocalFallbackBeforeArtistAdmission(t *testing.T) {
	delivery := IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9}
	releaseID, trackID := uuid.New(), uuid.New()
	memberID := domain.MediaVariantID{1}
	selected := MatchingLocalLayoutStage{
		Stage: MatchingLayoutStage{
			Decision:          MatchingLayoutSelection{Status: MatchingLayoutSelectionSelected, ReleaseID: releaseID.String()},
			ProviderReleaseID: &releaseID,
			Assignments:       []MatchingLayoutAssignment{{FileMemberID: memberID, ProviderTrackID: trackID}},
		},
		Assignments:  []MatchingDecisionAssignment{{FileMemberID: memberID, ProviderTrackID: trackID, Medium: 1, Position: 1}},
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
		outage.requests = requests
		reconciler := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{reconcileTestSnapshot(t, map[uuid.UUID]string{groupID: "Artist"}, nil)}, provider, admission, reconcileRiverStub{}, requests).
			WithLocalFallback(outage, reconcileLocalLayoutStub{layout: layout})
		return reconciler, provider, admission, requests
	}

	t.Run("settled Local writes compare both editions without external admission", func(t *testing.T) {
		groupID := uuid.New()
		winner := matchingLayoutIncomingRelease(uuid.NewString(), 1, "{}")
		other := matchingLayoutIncomingRelease(uuid.NewString(), 1, "{}")
		other.Tracks[0].RecordingTitle = "ZZZZZZZ"
		changes := &persistence.LocalEditionChanges{
			Layouts: catalogdb.MatchingLocalSelectionSnapshot{Releases: []catalogdb.MatchingRelease{other, winner}},
		}
		target := persistence.MatchingLayoutTarget{
			Evidence: []byte(`{"schema_version":1}`), Threshold: .7,
			Captures: []persistence.IncomingGroupingCapture{matchingLayoutIncomingCapture(memberID, uuid.New(), 1)},
		}
		stub := &reconcileOutageFallbackStub{target: target, changes: changes}
		layout, err := scoreLocalEditions(t.Context(), target, changes.Layouts.Releases, nil)
		if err != nil || layout.Stage.ProviderReleaseID == nil || *layout.Stage.ProviderReleaseID != winner.ID {
			t.Fatalf("changed editions: %+v, %v", layout, err)
		}
		layout.ReleaseIDs = []uuid.UUID{winner.ID, other.ID}
		reconciler, provider, admission, requests := newReconciler(groupID, 8, stub, layout)
		requests.requests[0].LocalOnly = true
		requests.requests[0].ReconciledGeneration = 8
		for i := range 2 {
			if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil {
				t.Fatal(err)
			}
			if stub.saveCalls != i+1 || stub.localResult.Changes != changes || (len(stub.localResult.Evidence) != 0) != (i == 0) {
				t.Fatalf("Local change %d: %+v", i, stub.localResult)
			}
			changes.Layouts.Releases = []catalogdb.MatchingRelease{other}
		}
		// A positive outside the ordinary shortlist must still compete.
		changes.Layouts.Releases = []catalogdb.MatchingRelease{winner}
		stub.finalist = &winner
		reconciler.localCatalog = reconcileLocalLayoutStub{layout: negative}
		if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil {
			t.Fatal(err)
		}
		intent, err := stub.localResult.LocalIntent(groupID)
		if err != nil || intent.ProviderReleaseID != winner.ID || changes.Ordinary == nil {
			t.Fatalf("changed edition outside shortlist: %+v, %v", intent, err)
		}
		// A catalog release without a required artist must not block MB.
		changes.Layouts.Releases = []catalogdb.MatchingRelease{other}
		stub.excluded = map[uuid.UUID]bool{winner.ID: true}
		changes.RefreshMiss = true
		reconciler.localCatalog = reconcileLocalLayoutStub{layout: MatchingLocalLayoutStage{
			Stage: layout.Stage, HeaderDigest: "headers", ReleaseIDs: []uuid.UUID{winner.ID}, LayoutDigest: "finalist",
		}}
		if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil {
			t.Fatal(err)
		}
		decision, err := DecodeMatchingDecision(stub.localResult.Evidence)
		if err != nil || decision.Outcome != MatchingDecisionOutcomeInfeasible {
			t.Fatalf("unpublishable edition: %+v, %v", decision, err)
		}
		if len(provider.queries) != 0 || len(admission.groups) != 0 || len(requests.acked) != 0 || stub.resolutions != 0 {
			t.Fatal("Local-only review reopened a settled generation")
		}

		// The winner cannot be projected with a missing position ID. A
		// terminal failure must neither snooze this event nor hide the next group.
		stub.healthy = uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")
		reconciler.snapshots = reconcileSnapshotStub{reconcileTestSnapshot(t, map[uuid.UUID]string{groupID: "Artist", stub.healthy: "Other"}, nil)}
		requests.requests = append(requests.requests, persistence.IncomingMatchingCurrentRequest{
			GroupID: stub.healthy, RequestedGeneration: 1, ReconciledGeneration: 1, LocalOnly: true,
		})
		changes.Layouts.Releases = []catalogdb.MatchingRelease{winner}
		winner.Tracks[0].ID = uuid.Nil
		before := stub.comparisons
		for i, threshold := range []float64{.7, .6, .7} {
			stub.target.Threshold = threshold
			if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil || stub.localResult.Failure == nil ||
				len(stub.localResult.Evidence) != 0 || stub.healthyVisits != i+1 {
				t.Fatalf("failed Local stage %d: visits=%d result=%+v err=%v", i, stub.healthyVisits, stub.localResult, err)
			}
		}
		if stub.comparisons != before+2 || len(requests.acked) != 0 || len(stub.failed) != 2 {
			t.Fatalf("Local comparison replay: calls=%d failures=%d ack=%v", stub.comparisons-before, len(stub.failed), requests.acked)
		}
		stub.generation, stub.runID = 8, uuid.New()
		requests.requests = requests.requests[:1]
		requests.requests[0].LocalOnly, requests.requests[0].ReconciledGeneration = false, 7
		if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil || len(stub.settlements) != 1 ||
			stub.settlements[0].Failure == nil || len(stub.settlements[0].Evidence) != 0 ||
			stub.settlements[0].OutageRunID != stub.runID || stub.comparisons != before+2 || len(admission.groups) != 0 {
			t.Fatalf("outage did not settle the failed graph as review: %+v, %v", stub.settlements, err)
		}
	})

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
		if outage.saveCalls != 0 || len(outage.commits) != 1 || outage.commits[0].GroupID != groupID || outage.commits[0].OutageRunID != runID || outage.commits[0].ObservedRequestGeneration != 8 {
			t.Fatalf("Local saves=%d commits=%#v", outage.saveCalls, outage.commits)
		}
	})

	t.Run("later generation saves Local and admits MusicBrainz before acknowledgement", func(t *testing.T) {
		groupID := uuid.New()
		target := persistence.MatchingLayoutTarget{Evidence: []byte(`{"schema_version":1}`), Threshold: 0.8}
		outage := &reconcileOutageFallbackStub{runID: uuid.New(), generation: 4, target: target}
		reconciler, provider, admission, requests := newReconciler(groupID, 8, outage, selected)
		if err := reconciler.ReconcileCurrent(context.Background(), delivery); err != nil {
			t.Fatal(err)
		}
		if len(provider.queries) != 1 || len(admission.groups) != 1 || admission.groups[0] != groupID {
			t.Fatalf("queries=%v admissions=%v", provider.queries, admission.groups)
		}
		if len(outage.commits) != 0 || len(outage.settlements) != 0 {
			t.Fatalf("commits=%#v settlements=%#v", outage.commits, outage.settlements)
		}
		result := outage.localResult
		decision, decodeErr := DecodeMatchingDecision(result.Evidence)
		if outage.saveCalls != 1 || outage.resolutions != 1 || string(result.LayoutTarget) != string(target.Evidence) ||
			decodeErr != nil || decision.SelectedRelease == nil || decision.SelectedRelease.ProviderReleaseID != releaseID ||
			len(decision.Assignments) != 1 || decision.Assignments[0].FileMemberID != memberID || decision.Assignments[0].ProviderTrackID != trackID {
			t.Fatalf("Local saves=%d result=%#v", outage.saveCalls, result)
		}
		if len(requests.acked) != 1 || requests.acked[0].GroupID != groupID || requests.acked[0].RequestedGeneration != 8 {
			t.Fatalf("acknowledgements=%#v", requests.acked)
		}

		// A new reconciler must consume the saved decision without calculating
		// again. The empty layout would fail validation if it were reached.
		outage = &reconcileOutageFallbackStub{target: target, localResult: result}
		reconciler, _, _, requests = newReconciler(groupID, 8, outage, MatchingLocalLayoutStage{})
		if err := reconciler.ReconcileCurrent(context.Background(), delivery); err != nil || outage.saveCalls != 0 || len(requests.acked) != 1 {
			t.Fatalf("resume: error=%v saves=%d acknowledgements=%v", err, outage.saveCalls, requests.acked)
		}

		outage = &reconcileOutageFallbackStub{runID: outage.runID, generation: 4, target: target, saveErr: errors.New("Local save failed")}
		reconciler, _, _, requests = newReconciler(groupID, 8, outage, selected)
		err := reconciler.ReconcileCurrent(context.Background(), delivery)
		if err == nil || outage.saveCalls != 1 || len(requests.acked) != 0 {
			t.Fatalf("error=%v Local saves=%d acknowledgements=%#v", err, outage.saveCalls, requests.acked)
		}
	})

	t.Run("restart after MusicBrainz applied resumes only Local", func(t *testing.T) {
		store := &reconcileOutageFallbackStub{}
		reconciler, provider, admission, requests := newReconciler(uuid.New(), 8, store, selected)
		requests.inactiveGroup = true
		requests.requests[0].ResumeLocal = true
		store.saveErr = persistence.ErrIncomingMatchingTargetInactive
		if err := reconciler.ReconcileCurrent(t.Context(), delivery); !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || len(requests.acked) != 0 {
			t.Fatalf("missing evidence must keep Local pending: err=%v ack=%v", err, requests.acked)
		}
		store.saveErr = nil
		if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil {
			t.Fatal(err)
		}
		if store.saveCalls != 2 || store.resolutions != 0 || len(requests.acked) != 1 || len(requests.inactiveAck) != 0 ||
			len(provider.queries) != 0 || len(admission.groups) != 0 {
			t.Fatalf("recovery saves=%d resolutions=%d ack=%v inactive=%v queries=%v admissions=%v",
				store.saveCalls, store.resolutions, requests.acked, requests.inactiveAck, provider.queries, admission.groups)
		}
	})

	t.Run("obsolete Local target cannot delay an applied MusicBrainz generation", func(t *testing.T) {
		store := &reconcileOutageFallbackStub{saveErr: persistence.ErrLateLocalTargetChanged}
		reconciler, _, _, requests := newReconciler(uuid.New(), 8, store, selected)
		requests.requests[0].ResumeLocal = true
		if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil || len(requests.acked) != 1 || store.resolutions != 0 {
			t.Fatalf("obsolete Local recovery err=%v ack=%v resolutions=%d", err, requests.acked, store.resolutions)
		}
	})

	t.Run("missing MB configuration blocks only a lower priority Local", func(t *testing.T) {
		for _, localFirst := range []bool{false, true} {
			store := &reconcileOutageFallbackStub{localFirst: localFirst}
			reconciler, provider, _, requests := newReconciler(uuid.New(), 8, store, selected)
			provider.err = ErrMusicBrainzConfigurationMissing
			err := reconciler.ReconcileCurrent(t.Context(), delivery)
			if localFirst {
				if err != nil || store.resolutions != 1 || len(requests.acked) != 1 {
					t.Fatalf("preferred Local: err=%v resolutions=%d ack=%v", err, store.resolutions, requests.acked)
				}
			} else if !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || store.resolutions != 0 || len(requests.acked) != 0 {
				t.Fatalf("pending MB: err=%v resolutions=%d ack=%v", err, store.resolutions, requests.acked)
			}
		}
	})

	t.Run("catalog policy gates the entire fallback plan on an existing group", func(t *testing.T) {
		groupID := uuid.New()
		snapshot := fallbackActivationSnapshot(groupID, memberID, fourStageTags)
		for _, enabled := range []bool{true, false} {
			request := persistence.IncomingMatchingCurrentRequest{GroupID: groupID, RequestedGeneration: 8, ReconciledGeneration: 7}
			requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{request}}
			store := &reconcileOutageFallbackStub{
				requests: requests, mbDisabled: !enabled,
				target: persistence.MatchingLayoutTarget{Evidence: []byte(`{"schema_version":1}`), Threshold: 0.8},
			}
			provider := &fallbackActivationProvider{plan: fallbackActivationSource()}
			admission := &fallbackActivationAdmission{}
			reconciler := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{snapshot}, provider, admission, reconcileRiverStub{}, requests).
				WithLocalFallback(store, reconcileLocalLayoutStub{layout: selected})
			if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil {
				t.Fatal(err)
			}
			if store.saveCalls != 1 || store.resolutions != 1 || admission.artist != 0 {
				t.Fatalf("enabled=%t saves=%d resolutions=%d artist=%d", enabled, store.saveCalls, store.resolutions, admission.artist)
			}
			if !enabled {
				if provider.resolved != 0 || len(provider.prepared) != 0 || len(admission.fallbacks) != 0 {
					t.Fatalf("disabled MusicBrainz: resolved=%d prepared=%v admissions=%d", provider.resolved, provider.prepared, len(admission.fallbacks))
				}
				continue
			}
			// Only the first operation is prepared here. River continues the admitted plan.
			if provider.resolved != 1 || len(provider.prepared) != 1 || len(admission.fallbacks) != 1 {
				t.Fatalf("resolved=%d prepared=%v admissions=%d", provider.resolved, provider.prepared, len(admission.fallbacks))
			}
			run := admission.fallbacks[0]
			stages := run.Plan.Stages
			if run.GroupID != groupID || run.RequestGeneration != 8 || run.Provider.Operation == nil ||
				len(stages) != 4 || stages[0].Kind != "album" || stages[1].Kind != "isrc" ||
				stages[2].Kind != "track" || stages[3].Kind != "artist_releases" || provider.prepared[0] != "release_search:"+stages[0].Query {
				t.Fatalf("unexpected fallback admission: %+v", run)
			}
		}
	})

	t.Run("overlapping events resolve Local once when MusicBrainz is disabled", func(t *testing.T) {
		store := &reconcileOutageFallbackStub{
			mbDisabled: true,
			target:     persistence.MatchingLayoutTarget{Evidence: []byte(`{"schema_version":1}`), Threshold: 0.8},
		}
		reconciler, provider, admission, requests := newReconciler(uuid.New(), 8, store, selected)
		other := delivery
		other.EventID, other.RiverJobID = uuid.New(), delivery.RiverJobID+1
		var otherErr error
		captures := 0
		store.onCapture = func() {
			captures++
			if captures == 1 {
				otherErr = reconciler.ReconcileCurrent(t.Context(), other)
			}
		}
		err := reconciler.ReconcileCurrent(t.Context(), delivery)
		if err != nil || !errors.Is(otherErr, ErrIncomingMatchingReconciliationDeferred) || !errors.Is(otherErr, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("first event=%v overlapping event=%v", err, otherErr)
		}
		if len(provider.queries) != 0 || captures != 1 || store.saveCalls != 1 || len(store.localResult.Evidence) == 0 {
			t.Fatalf("queries=%v captures=%d saves=%d result=%#v", provider.queries, captures, store.saveCalls, store.localResult)
		}
		if len(admission.groups) != 0 || len(requests.acked) != 1 || store.resolutions != 1 || len(store.commits) != 0 || len(store.settlements) != 0 {
			t.Fatalf("admissions=%v acknowledgements=%v commits=%v settlements=%v", admission.groups, requests.acked, store.commits, store.settlements)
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
		if outage.saveCalls != 0 || len(outage.settlements) != 1 {
			t.Fatalf("Local saves=%d settlements=%#v", outage.saveCalls, outage.settlements)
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

func (stub *reconcileOutageFallbackStub) ResumeScheduledLocal(_ context.Context, _ uuid.UUID, _ int64, runID uuid.UUID) error {
	stub.resumed = runID
	return nil
}
