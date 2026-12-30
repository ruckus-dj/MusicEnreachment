package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type reconcileRefreshStub struct{ calls int }

func (stub *reconcileRefreshStub) RefreshIfNeeded(context.Context) error { stub.calls++; return nil }

type reconcileSnapshotStub struct {
	snapshot persistence.IncomingMatchingReconcileSnapshot
}

func (stub reconcileSnapshotStub) MatchingReconcileSnapshot(_ context.Context, ids ...uuid.UUID) (persistence.IncomingMatchingReconcileSnapshot, error) {
	if len(ids) == 0 {
		return persistence.IncomingMatchingReconcileSnapshot{}, errors.New("unexpected full reconcile read")
	}
	seen := make(map[uuid.UUID]bool)
	for _, id := range ids {
		if seen[id] {
			return persistence.IncomingMatchingReconcileSnapshot{}, errors.New("duplicate group in snapshot scope")
		}
		seen[id] = true
	}
	return stub.snapshot, nil
}

type reconcileProviderStub struct {
	queries []string
	err     error
}

func (stub *reconcileProviderStub) PrepareOperation(_ context.Context, kind, query string, offset, limit int, refresh bool) (*persistence.Operation, error) {
	if stub.err != nil {
		return nil, stub.err
	}
	if kind != "artist_search" || offset != 0 || limit != 1 || refresh {
		return nil, fmt.Errorf("unexpected provider request %s %d %d %t", kind, offset, limit, refresh)
	}
	stub.queries = append(stub.queries, query)
	input, _ := json.Marshal(struct {
		SchemaVersion int    `json:"schema_version"`
		Query         string `json:"query"`
		Offset        int    `json:"offset"`
		Limit         int    `json:"limit"`
	}{1, query, 0, 1})
	key := fmt.Sprintf("artist-search:0:1:%s", query)
	return &persistence.Operation{ID: uuid.New(), Kind: "provider_artist_search", InputSnapshot: input, ProviderCacheKey: &key}, nil
}

type reconcileAdmissionStub struct {
	seen            map[uuid.UUID]bool
	groups          []uuid.UUID
	failOnCall      int
	conflict        error
	conflictByGroup map[uuid.UUID]error
}

type reconcileCurrentRequestsStub struct {
	requests             []persistence.IncomingMatchingCurrentRequest
	acked                []persistence.IncomingMatchingCurrentRequest
	removedAck           []persistence.IncomingMatchingCurrentRequest
	removedAcknowledged  bool
	inactiveGroup        bool
	inactiveAck          []persistence.IncomingMatchingCurrentRequest
	inactiveAcknowledged bool
	quiesced             []uuid.UUID
	quiesceErr           error
}

type reconcileGroupingFence struct {
	*reconcileCurrentRequestsStub
	prepares int
}

func (s *reconcileGroupingFence) PrepareIncomingMatchingGrouping(context.Context, uuid.UUID, int64, int, int64, *time.Time) (persistence.IncomingMatchingGroupingDisposition, error) {
	s.prepares++
	if s.prepares == 1 {
		return persistence.IncomingMatchingGroupingReady, nil
	}
	return persistence.IncomingMatchingGroupingCoalesced, nil
}

func (*reconcileGroupingFence) CoalesceReadyMatchingWakes(context.Context, uuid.UUID, int64, int, int64, time.Time) error {
	return errors.New("unexpected ready transfer without attempted_at")
}

func (stub *reconcileCurrentRequestsStub) ReadPendingCurrentRequests(context.Context) ([]persistence.IncomingMatchingCurrentRequest, error) {
	return append([]persistence.IncomingMatchingCurrentRequest(nil), stub.requests...), nil
}

func (stub *reconcileCurrentRequestsStub) AcknowledgeCurrentRequest(_ context.Context, groupID uuid.UUID, generation int64) error {
	stub.acked = append(stub.acked, persistence.IncomingMatchingCurrentRequest{GroupID: groupID, RequestedGeneration: generation})
	return nil
}

func (stub *reconcileCurrentRequestsStub) AcknowledgeRemovedCurrentGroup(_ context.Context, groupID uuid.UUID, generation int64) (bool, error) {
	stub.removedAck = append(stub.removedAck, persistence.IncomingMatchingCurrentRequest{GroupID: groupID, RequestedGeneration: generation})
	return stub.removedAcknowledged, nil
}

func (stub *reconcileCurrentRequestsStub) CurrentGroupHasActiveMembership(context.Context, uuid.UUID) (bool, error) {
	return !stub.inactiveGroup, nil
}

func (stub *reconcileCurrentRequestsStub) AcknowledgeRemovedActiveCurrentGroup(_ context.Context, groupID uuid.UUID, generation int64) (bool, error) {
	stub.inactiveAck = append(stub.inactiveAck, persistence.IncomingMatchingCurrentRequest{GroupID: groupID, RequestedGeneration: generation})
	return stub.inactiveAcknowledged, nil
}

func (stub *reconcileCurrentRequestsStub) QuiesceObsoleteAutomaticMatchingRunsForGroups(_ context.Context, groupIDs []uuid.UUID) error {
	if stub.quiesceErr != nil {
		return stub.quiesceErr
	}
	stub.quiesced = append(stub.quiesced, groupIDs...)
	return nil
}

func (stub *reconcileAdmissionStub) AdmitAutomaticArtistMatchingRun(_ context.Context, _ persistence.RiverInserter, admission persistence.AutomaticArtistMatchingAdmission) (persistence.AutomaticArtistMatchingAdmissionResult, error) {
	if admission.EventID == uuid.Nil || admission.EventRiverJobID != 17 || admission.EventRiverAttempt != 2 || admission.EventDeliveryEpoch != 9 ||
		admission.Parent.Kind != "matching_evaluation_v1" || admission.ParentArgs.(MatchingEvaluationOperationArgs).OperationID != admission.Parent.ID ||
		admission.Provider.Operation.Kind != "provider_artist_search" || admission.ArtistQueryPlanVersion != 1 {
		return persistence.AutomaticArtistMatchingAdmissionResult{}, fmt.Errorf("admission fields not fenced or canonical")
	}
	stub.groups = append(stub.groups, admission.GroupID)
	if conflict := stub.conflictByGroup[admission.GroupID]; conflict != nil {
		return persistence.AutomaticArtistMatchingAdmissionResult{}, conflict
	}
	if stub.conflict != nil {
		return persistence.AutomaticArtistMatchingAdmissionResult{}, stub.conflict
	}
	if stub.failOnCall > 0 && len(stub.groups) == stub.failOnCall {
		return persistence.AutomaticArtistMatchingAdmissionResult{}, errors.New("simulated transaction failure")
	}
	if stub.seen == nil {
		stub.seen = make(map[uuid.UUID]bool)
	}
	prior := stub.seen[admission.GroupID]
	stub.seen[admission.GroupID] = true
	return persistence.AutomaticArtistMatchingAdmissionResult{AlreadyAdmitted: prior}, nil
}

func TestIncomingMatchingCurrentReconciliationPlansAllGroupsAndReplaysAdmissions(t *testing.T) {
	firstID, secondID := uuid.New(), uuid.New()
	snapshot := reconcileTestSnapshot(t, map[uuid.UUID]string{firstID: "First", secondID: "Second"}, nil)
	requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{
		{GroupID: firstID, RequestedGeneration: 1}, {GroupID: secondID, RequestedGeneration: 1},
	}}
	refresh, provider, admission := &reconcileRefreshStub{}, &reconcileProviderStub{}, &reconcileAdmissionStub{}
	service := NewIncomingMatchingReconciliation(refresh, reconcileSnapshotStub{snapshot}, provider, admission, reconcileRiverStub{}, requests)
	delivery := IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9}
	if err := service.ReconcileCurrent(context.Background(), delivery); err != nil {
		t.Fatal(err)
	}
	if err := service.ReconcileCurrent(context.Background(), delivery); err != nil {
		t.Fatal(err)
	}
	quiesced := make(map[uuid.UUID]int, 2)
	for _, groupID := range requests.quiesced {
		quiesced[groupID]++
	}
	if refresh.calls != 2 || len(provider.queries) != 4 || len(admission.groups) != 4 || len(requests.acked) != 4 ||
		quiesced[firstID] != 2 || quiesced[secondID] != 2 || len(quiesced) != 2 ||
		!admission.seen[firstID] || !admission.seen[secondID] {
		t.Fatalf("refresh=%d queries=%v admitted=%v acknowledged=%v quiesced=%v", refresh.calls, provider.queries, admission.groups, requests.acked, requests.quiesced)
	}

	// Hold either group in turn. Neither group alone explains the delivery.
	admission.conflict = persistence.ErrIncomingMatchingGroupingDirty
	for _, busy := range []uuid.UUID{firstID, secondID} {
		service.searching.Store(busy, struct{}{})
		err := service.ReconcileCurrent(t.Context(), delivery)
		service.searching.Delete(busy)
		busyLast := busy.String() == max(firstID.String(), secondID.String())
		if !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || !errors.Is(err, persistence.ErrIncomingMatchConflict) ||
			errors.Is(err, ErrIncomingMatchingSearchBusy) != busyLast || errors.Is(err, admission.conflict) == busyLast ||
			IncomingMatchingConflictReason(err) != "reason_unknown" {
			t.Fatalf("busy last=%t, conflict=%v, reason=%q", busyLast, err, IncomingMatchingConflictReason(err))
		}
	}
	err := service.ReconcileCurrent(t.Context(), delivery)
	if !errors.Is(err, admission.conflict) || IncomingMatchingConflictReason(err) != "reason_unknown" {
		t.Fatalf("same category conflicts = %v, reason=%q", err, IncomingMatchingConflictReason(err))
	}

	dbErr := &pgconn.PgError{Code: "40001"}
	admission.conflict = errors.Join(persistence.ErrIncomingMatchConflict, dbErr)
	for _, busy := range []uuid.UUID{firstID, secondID} {
		service.searching.Store(busy, struct{}{})
		err := service.ReconcileCurrent(t.Context(), delivery)
		service.searching.Delete(busy)
		busyLast := busy.String() == max(firstID.String(), secondID.String())
		if !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || !errors.Is(err, persistence.ErrIncomingMatchConflict) ||
			errors.Is(err, ErrIncomingMatchingSearchBusy) != busyLast || errors.Is(err, dbErr) == busyLast {
			t.Fatalf("busy last=%t, wrong controlling conflict: %v", busyLast, err)
		}
		if busyLast {
			if facts := deliverydiagnostic.FactsOf(err); facts.SQLState != dbErr.Code || facts.Reason != "database_contention" {
				t.Fatalf("lost earlier database conflict: %+v", facts)
			}
		} else if state := deliverydiagnostic.SQLStateOf(err); state != dbErr.Code {
			t.Fatalf("last conflict SQLSTATE = %q", state)
		}
	}

	// The admission fence can turn dirty after a clean preflight. Only a
	// pure dirty outcome can be transferred; keep mixed and database errors.
	fence := &reconcileGroupingFence{reconcileCurrentRequestsStub: requests}
	service.currentRequests = fence
	service.groups = NewIncomingGroups(&persistence.IncomingGroupingRepository{}).WithScheduledRefresh(func(context.Context) error {
		return errors.New("clean preflight must not wait for grouping")
	})
	admission.conflict = persistence.ErrIncomingMatchingGroupingDirty
	for _, busy := range []uuid.UUID{firstID, secondID} {
		fence.prepares = 0
		service.searching.Store(busy, struct{}{})
		err := service.ReconcileCurrent(t.Context(), delivery)
		service.searching.Delete(busy)
		if !errors.Is(err, persistence.ErrIncomingMatchConflict) || fence.prepares != 1 {
			t.Fatalf("mixed conflict was transferred: %v, prepares=%d", err, fence.prepares)
		}
	}
	for _, code := range []string{"40001", "40P01"} {
		for _, failed := range []uuid.UUID{firstID, secondID} {
			fence.prepares = 0
			admission.conflictByGroup = map[uuid.UUID]error{failed: errors.Join(persistence.ErrIncomingMatchConflict, &pgconn.PgError{Code: code})}
			err := service.ReconcileCurrent(t.Context(), delivery)
			if fence.prepares != 1 || (deliverydiagnostic.SQLStateOf(err) != code && deliverydiagnostic.FactsOf(err).SQLState != code) {
				t.Fatalf("lost %s alongside dirty: %v, prepares=%d", code, err, fence.prepares)
			}
		}
	}
	admission.conflictByGroup = nil
	fence.prepares = 0
	admission.conflict = errors.Join(persistence.ErrIncomingMatchingGroupingDirty, dbErr)
	if err := service.ReconcileCurrent(t.Context(), delivery); !errors.Is(err, dbErr) || fence.prepares != 1 {
		t.Fatalf("lost database failure: %v, prepares=%d", err, fence.prepares)
	}
	fence.prepares = 0
	admission.conflict = persistence.ErrIncomingMatchingGroupingDirty
	if err := service.ReconcileCurrent(t.Context(), delivery); !errors.Is(err, ErrIncomingMatchingDeliverySettled) || fence.prepares != 2 {
		t.Fatalf("dirty after clean preflight: %v, prepares=%d", err, fence.prepares)
	}
}

func TestIncomingMatchingCurrentReconciliationCompletesWhenObsoleteQuiescenceFails(t *testing.T) {
	firstID, secondID := uuid.New(), uuid.New()
	requests := &reconcileCurrentRequestsStub{
		requests: []persistence.IncomingMatchingCurrentRequest{
			{GroupID: firstID, RequestedGeneration: 1},
			{GroupID: secondID, RequestedGeneration: 1},
		},
		quiesceErr: errors.New("simulated quiescence failure"),
	}
	admission := &reconcileAdmissionStub{}
	service := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{reconcileTestSnapshot(t, map[uuid.UUID]string{firstID: "First", secondID: "Second"}, nil)}, &reconcileProviderStub{}, admission, reconcileRiverStub{}, requests)
	err := service.ReconcileCurrent(context.Background(), IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9})
	if err != nil || len(admission.groups) != 2 || len(requests.acked) != 2 || len(requests.quiesced) != 0 {
		t.Fatalf("error=%v admissions=%v acknowledgements=%v quiesced=%v", err, admission.groups, requests.acked, requests.quiesced)
	}
}

func TestIncomingMatchingCurrentReconciliationDefersWithoutArtistsAfterProcessingPlannedGroups(t *testing.T) {
	// Current reconciliation visits pending generations in group-ID order. A deferred
	// catalog must not starve a later group in the same delivery.
	deferredID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	plannedID := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	snapshot := reconcileTestSnapshot(t, map[uuid.UUID]string{plannedID: "Artist", deferredID: ""}, nil)
	requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{
		{GroupID: plannedID, RequestedGeneration: 2}, {GroupID: deferredID, RequestedGeneration: 3},
	}}
	provider, admission := &reconcileProviderStub{}, &reconcileAdmissionStub{}
	service := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{snapshot}, provider, admission, reconcileRiverStub{}, requests)
	err := service.ReconcileCurrent(context.Background(), IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9})
	if !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || len(admission.groups) != 1 || admission.groups[0] != plannedID || len(requests.acked) != 1 ||
		len(requests.quiesced) != 1 || requests.quiesced[0] != plannedID {
		t.Fatalf("error=%v admissions=%v acknowledgements=%v quiesced=%v", err, admission.groups, requests.acked, requests.quiesced)
	}
}

func TestIncomingMatchingCurrentReconciliationDefersWhenMusicBrainzConfigMissing(t *testing.T) {
	groupID := uuid.New()
	snapshot := reconcileTestSnapshot(t, map[uuid.UUID]string{groupID: "Artist"}, nil)
	requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{{GroupID: groupID, RequestedGeneration: 4}}}
	provider := &reconcileProviderStub{err: ErrMusicBrainzConfigurationMissing}
	admission := &reconcileAdmissionStub{}
	service := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{snapshot}, provider, admission, reconcileRiverStub{}, requests)
	err := service.ReconcileCurrent(context.Background(), IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9})
	if !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || len(admission.groups) != 0 || len(requests.acked) != 0 {
		t.Fatalf("error=%v admissions=%v acknowledgements=%v", err, admission.groups, requests.acked)
	}
}

func TestIncomingMatchingCurrentReconciliationReturnsInfrastructureFailureForRetry(t *testing.T) {
	firstID, secondID := uuid.New(), uuid.New()
	snapshot := reconcileTestSnapshot(t, map[uuid.UUID]string{firstID: "First", secondID: "Second"}, nil)
	requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{
		{GroupID: firstID, RequestedGeneration: 5}, {GroupID: secondID, RequestedGeneration: 5},
	}}
	service := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{snapshot}, &reconcileProviderStub{}, &reconcileAdmissionStub{failOnCall: 2}, reconcileRiverStub{}, requests)
	if err := service.ReconcileCurrent(context.Background(), IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9}); err == nil || errors.Is(err, ErrIncomingMatchingReconciliationDeferred) {
		t.Fatalf("error=%v, want retryable admission error", err)
	}
}

func TestIncomingMatchingCurrentReconciliationDefersArtistlessGroup(t *testing.T) {
	groupID := uuid.New()
	requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{{GroupID: groupID, RequestedGeneration: 3}}}
	provider, admission := &reconcileProviderStub{}, &reconcileAdmissionStub{}
	reconciler := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{reconcileTestSnapshot(t, map[uuid.UUID]string{groupID: ""}, nil)}, provider, admission, reconcileRiverStub{}, requests)
	err := reconciler.ReconcileCurrent(context.Background(), IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9})
	if !errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || len(provider.queries) != 0 || len(admission.groups) != 0 || len(requests.acked) != 0 {
		t.Fatalf("error=%v queries=%v admissions=%v acknowledgements=%#v", err, provider.queries, admission.groups, requests.acked)
	}
}

func TestIncomingMatchingCurrentReconciliationAcksObservedGenerationOnly(t *testing.T) {
	groupID := uuid.New()
	requests := &reconcileCurrentRequestsStub{requests: []persistence.IncomingMatchingCurrentRequest{{GroupID: groupID, RequestedGeneration: 7, ReconciledGeneration: 4}}}
	provider, admission := &reconcileProviderStub{}, &reconcileAdmissionStub{}
	snapshot := reconcileTestSnapshot(t, map[uuid.UUID]string{groupID: "Original"}, nil)
	group := snapshot.Groups[0]
	captures := group.MemberCaptures[group.Group.Members[0]]
	release := matchingLayoutIncomingRelease("edition", 1, "{}")
	release.Tracks[0].RecordingArtists = []string{"Corrected"}
	projection := persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}}
	original, err := BuildLayoutMatchingInputs(t.Context(), captures, projection, .7)
	if err != nil || len(original) != 1 || original[0].AssignmentScore.Confidence >= .7 {
		t.Fatalf("unexpected original pair: %+v, %v", original, err)
	}
	captures[0].TagEncoding = json.RawMessage(`{"version":1,"automatic":{"version":1,"entries":[
		{"key":"ARTIST","index":0,"original":"Original","replacement":"Corrected"}
	]}}`)
	reconciler := NewIncomingMatchingReconciliation(&reconcileRefreshStub{}, reconcileSnapshotStub{snapshot}, provider, admission, reconcileRiverStub{}, requests)
	delivery := IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 17, RiverAttempt: 2, Epoch: 9}
	for i, want := range []string{`(artist:"Corrected" OR artist:"corrected")`, `(artist:"Original" OR artist:"original")`} {
		wantScore := 1.0
		if i == 1 {
			// Undo persists an empty overlay on the same raw capture.
			wantScore = original[0].AssignmentScore.Confidence
			captures[0].TagEncoding = json.RawMessage(`{"version":1,"automatic":{"version":1,"entries":[]},"user_revision":"` + uuid.NewString() + `"}`)
			requests.requests[0].ReconciledGeneration = 7
			requests.requests[0].RequestedGeneration = 8
		}
		if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil {
			t.Fatal(err)
		}
		if len(admission.groups) != i+1 || len(requests.acked) != i+1 || requests.acked[i].GroupID != groupID || requests.acked[i].RequestedGeneration != int64(7+i) {
			t.Fatalf("admissions=%v acknowledgements=%#v", admission.groups, requests.acked)
		}
		localQuery, err := mbcatalog.ArtistQuery(persistence.MatchingMembersFromCaptures(captures))
		if err != nil || len(provider.queries) != i+1 || provider.queries[i] != want || localQuery != want {
			t.Fatalf("provider queries=%v; Local recheck=%q, %v; want %q", provider.queries, localQuery, err, want)
		}
		pairs, err := BuildLayoutMatchingInputs(t.Context(), captures, projection, .7)
		if err != nil || len(pairs) != 1 || pairs[0].AssignmentScore.TotalWeight != 4 ||
			pairs[0].AssignmentScore.Confidence != wantScore || pairs[0].suggested != (i == 0) {
			t.Fatalf("query %s: want artist-only score %v, got %+v, %v", want, wantScore, pairs, err)
		}
	}
	requests.requests[0].RequestedGeneration = 9
	captures[0].ProbeResult = json.RawMessage(`{"format":{"duration":"180"},"streams":[{"codec_type":"audio"},{"codec_type":"audio"}]}`)
	if err := reconciler.ReconcileCurrent(t.Context(), IncomingMatchingReconcileDelivery{EventID: uuid.New(), RiverJobID: 18, RiverAttempt: 1, Epoch: 10}); err != nil {
		t.Fatal(err)
	}
	if len(provider.queries) != 2 || len(admission.groups) != 2 || len(requests.acked) != 3 || requests.acked[2].RequestedGeneration != 9 {
		t.Fatalf("ineligible audio should settle without admission: %v, %#v", admission.groups, requests.acked)
	}
	requests.requests = []persistence.IncomingMatchingCurrentRequest{
		{GroupID: groupID, RequestedGeneration: 10},
		{GroupID: groupID, RequestedGeneration: 11},
	}
	if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil {
		t.Fatal(err)
	}
	if len(requests.acked) != 5 || requests.acked[3].RequestedGeneration != 10 || requests.acked[4].RequestedGeneration != 11 {
		t.Fatalf("shared snapshot must preserve both obligations: %#v", requests.acked)
	}
	requests.requests = nil
	if err := reconciler.ReconcileCurrent(t.Context(), delivery); err != nil {
		t.Fatal(err)
	}
}

func reconcileTestSnapshot(t *testing.T, groups map[uuid.UUID]string, _ []uuid.UUID) persistence.IncomingMatchingReconcileSnapshot {
	t.Helper()
	snapshot := persistence.IncomingMatchingReconcileSnapshot{}
	for groupID, artist := range groups {
		memberID := domain.MediaVariantID{1}
		tags := `{"ARTIST":["` + artist + `"]}`
		if artist == "" {
			tags = `{}`
		}
		capture := persistence.IncomingGroupingCapture{VariantID: &memberID, CaptureAnalysisID: reconcileUUIDPointer(uuid.New()), Ready: true, ProbeResult: json.RawMessage(matchingAudioProbe), Fingerprint: new("fp"), Tags: json.RawMessage(tags)}
		snapshot.Groups = append(snapshot.Groups, persistence.IncomingMatchingReconcileGroup{
			Group:          persistence.IncomingGroupingGroup{ID: groupID, Revision: "revision-" + groupID.String(), Members: domain.MediaMembers([]domain.MediaVariantID{memberID})},
			Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: groupID, Mode: "automatic"},
			MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(memberID): {capture}},
		})
	}
	return snapshot
}

func reconcileUUIDPointer(value uuid.UUID) *uuid.UUID { return &value }

type reconcileRiverStub struct{}

func (reconcileRiverStub) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errors.New("unexpected River insertion")
}
