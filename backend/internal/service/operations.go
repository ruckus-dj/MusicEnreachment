// Package service coordinates application use cases without HTTP concerns.
package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type OperationRepository interface {
	CreateOperation(context.Context, *persistence.Operation) error
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	ListOperations(context.Context, ...string) ([]persistence.Operation, error)
	UpdateOperation(context.Context, *persistence.Operation) error
	TransitionOperation(context.Context, uuid.UUID, func(*persistence.Operation) error) error
	DismissOperation(context.Context, uuid.UUID) error
	DeleteSucceededBefore(context.Context, time.Time) error
}

type operationDeliveryTransitionRepository interface {
	TransitionOperationForDelivery(context.Context, uuid.UUID, int, int64, func(*persistence.Operation) error) (bool, error)
}

type providerOperationDeliveryTransitionRepository interface {
	TransitionProviderOperationForDelivery(context.Context, uuid.UUID, int, int64, int64, func(*persistence.Operation) error) (bool, error)
}

type providerMatchingWakeTransitionRepository interface {
	TransitionProviderOperationForDeliveryWithMatchingWake(context.Context, uuid.UUID, int, int64, int64, persistence.RiverInserter, func(*persistence.Operation) error) (bool, error)
}

type providerFailureTransitionRepository interface {
	FailProviderOperationForDelivery(context.Context, persistence.ProviderDeliveryFence, persistence.RiverInserter, deliverydiagnostic.Outcome, func(*persistence.Operation) error) (bool, error)
}

type providerLookupIssueTransitionRepository interface {
	FailProviderOperationWithMusicBrainzLookupIssue(context.Context, persistence.ProviderDeliveryFence, persistence.RiverInserter, persistence.ProviderRefreshTicket, persistence.MusicBrainzLookupIssue, deliverydiagnostic.Outcome, func(*persistence.Operation) error) (bool, error)
}

type libraryRecordingReplayTransitionRepository interface {
	TransitionLibraryRecordingSearchReplay(context.Context, uuid.UUID, int, int64, int64, persistence.RiverInserter, func(*persistence.Operation) error) (bool, error)
}

type toolsExecutionClaimRepository interface {
	ClaimToolsExecutionDelivery(context.Context, uuid.UUID, int, int64, string) (bool, error)
	ReleaseToolsExecutionDelivery(context.Context, uuid.UUID, int, int64, string) error
}

type OperationSnapshot struct {
	ID                     uuid.UUID
	Kind                   string
	State                  string
	Stage                  string
	TargetInstallationID   *uuid.UUID
	TargetSourceRootID     *uuid.UUID
	TargetSourceLocationID *uuid.UUID
	TargetIdentity         string
	// Dispatch and attribution facts are populated only by the current list.
	// They do not override the durable State, Stage or SafeError.
	TargetLabel               string
	TargetRef                 *OperationTargetRef
	MatchingRecheckMember     bool
	RetryScheduledAt          *time.Time
	DeliveryReason            *string
	DeliveryHTTPStatus        *int
	DeliveryDiagnostic        *persistence.DeliveryDiagnostic
	DisplayState              string
	OperationAttempt          *int
	RiverAttempt              *int
	MandatoryArtistSearch     *persistence.MandatoryArtistSearchProgress
	ProviderFailure           *string
	ProviderFailureDiagnostic *OperationProviderFailure

	BytesCompleted int64
	BytesTotal     *int64
	SafeError      *string
	CreatedAt      time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
	UpdatedAt      time.Time
}

// OperationProviderFailure attributes evidence to the exact failed child,
// independently of the parent operation's own delivery.
type OperationProviderFailure struct {
	Child          persistence.ProviderFailureChild
	Diagnostic     *persistence.DeliveryDiagnostic
	DeliveryReason *string
	HTTPStatus     *int
}

// OperationTargetRef is the JSON shape of a current-operation target identity.
// It mirrors the persistence row without importing persistence into the API.
type OperationTargetRef struct {
	Kind       string     `json:"kind"`
	RootID     *uuid.UUID `json:"root_id,omitempty"`
	LocationID *uuid.UUID `json:"location_id,omitempty"`
	ReleaseID  *uuid.UUID `json:"release_id,omitempty"`
	PositionID *uuid.UUID `json:"position_id,omitempty"`
	GroupID    *uuid.UUID `json:"group_id,omitempty"`
	ArtistID   *uuid.UUID `json:"artist_id,omitempty"`
}

// currentOperationsRepository is the narrow read slice used by the
// current-operations listing. It is asserted so other repositories stay valid.
type currentOperationsRepository interface {
	ListCurrentOperationsWithIssueCount(context.Context, persistence.CurrentOperationsFilter) ([]persistence.CurrentOperationRow, int, int, error)
}

// toolDiscoveryRepository is the narrow read slice used by managed-tool
// discovery in Setup and Settings. It is asserted separately so the complete
// operation listing is not the only available path, and repositories without it
// stay valid.
type toolDiscoveryRepository interface {
	ListToolDiscoveryOperations(context.Context, bool, string) ([]persistence.Operation, error)
}

// activeSourceScanRepository is the narrow read slice used by Sources scan
// discovery. It is asserted separately so the complete operation listing is not
// the only available path, and repositories without it stay valid.
type activeSourceScanRepository interface {
	ListActiveSourceScanOperations(context.Context) ([]persistence.Operation, error)
}

type operationEnqueuingRepository interface {
	OperationRepository
	CreateOperationAndEnqueue(context.Context, *persistence.Operation, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) error
	RetryOperationAndEnqueue(context.Context, uuid.UUID, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) (*persistence.Operation, error)
}

// sourceScanRetryEnqueuer is the scan-specific half of a retry. A scan is
// delivered under its own River kind, so the generic operation retry would hand
// its job to the install/move dispatcher; the repository that owns the operation
// table implements this, and NewOperationsWithRiver discovers it once.
type sourceScanRetryEnqueuer interface {
	RetrySourceScanOperationAndEnqueue(context.Context, uuid.UUID, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) (*persistence.Operation, error)
}

// matchingRetryEnqueuer owns matching run epochs and their registered River
// deliveries; generic operation retries cannot safely advance those fences.
type matchingRetryEnqueuer interface {
	RetryMatchingEvaluationOperationAndEnqueue(context.Context, uuid.UUID, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) (*persistence.Operation, error)
}

type matchingApplyRetryEnqueuer interface {
	RequeueMatchingApplyOperation(context.Context, uuid.UUID, persistence.RiverInserter, river.JobArgs, *river.InsertOpts, bool) (*persistence.Operation, error)
}

type publicationRetryEnqueuer interface {
	RetryPublicationOperationAndEnqueue(context.Context, uuid.UUID, persistence.RiverInserter) (*persistence.Operation, error)
}

// sourceAnalysisRetryer recreates a normalized single-step retry through the
// source-analysis service, which owns current-work validation and atomic admission.
type sourceAnalysisRetryer interface {
	RetryOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
}

type sourceAnalysisPendingAdmitter interface {
	AdmitPending(context.Context, uuid.UUID) (*persistence.Operation, error)
}

// ToolsOperationQueue handles tool installations and tools-directory moves.
const ToolsOperationQueue = persistence.ToolsOperationQueue

// OperationJobArgs carries only the durable tool operation ID. Workers reload
// their immutable inputs from the operation snapshot.
type OperationJobArgs = persistence.ToolsOperationArgs

// Operations provides the REST source of truth; Subscribe is only a wake-up
// signal, so reconnecting clients must re-read the operation snapshot.
type Operations struct {
	repository    OperationRepository
	enqueuer      operationEnqueuingRepository
	scanRetry     sourceScanRetryEnqueuer
	analysisRetry sourceAnalysisRetryer
	pending       sourceAnalysisPendingAdmitter
	river         persistence.RiverInserter
	mu            sync.Mutex
	watchers      map[uuid.UUID]map[chan struct{}]struct{}
	allWatchers   map[chan struct{}]struct{}
	now           func() time.Time
}

// SetPendingDispatcher wires event-driven pending analysis admission. It is
// optional so Operations remains usable by isolated state-machine callers.
func (s *Operations) SetPendingDispatcher(dispatcher sourceAnalysisPendingAdmitter) {
	s.pending = dispatcher
}

func NewOperations(repository OperationRepository) *Operations {
	return &Operations{repository: repository, watchers: map[uuid.UUID]map[chan struct{}]struct{}{}, allWatchers: map[chan struct{}]struct{}{}, now: time.Now}
}

// NewOperationsWithRiver makes production operation creation and retry atomic
// with their River jobs. The simpler constructor remains useful for pure state
// machine tests.
func NewOperationsWithRiver(repository operationEnqueuingRepository, client persistence.RiverInserter, analysisRetry ...sourceAnalysisRetryer) *Operations {
	operations := NewOperations(repository)
	operations.enqueuer = repository
	operations.river = client
	if scans, ok := repository.(sourceScanRetryEnqueuer); ok {
		operations.scanRetry = scans
	}
	if len(analysisRetry) > 0 {
		operations.analysisRetry = analysisRetry[0]
	}
	return operations
}

func (s *Operations) Start(ctx context.Context, kind, stage string, snapshot any) (*persistence.Operation, error) {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	operation := &persistence.Operation{ID: uuid.New(), Kind: kind, State: "queued", Stage: stage, InputSnapshot: raw}
	if s.enqueuer != nil {
		err = s.enqueuer.CreateOperationAndEnqueue(ctx, operation, s.river, OperationJobArgs{OperationID: operation.ID}, nil)
	} else {
		err = s.repository.CreateOperation(ctx, operation)
	}
	if err != nil {
		return nil, err
	}
	s.notify(operation.ID)
	return operation, nil
}
func (s *Operations) Get(ctx context.Context, id uuid.UUID) (*persistence.Operation, error) {
	return s.repository.GetOperation(ctx, id)
}

func (s *Operations) Snapshot(ctx context.Context, id uuid.UUID) (OperationSnapshot, error) {
	operation, err := s.repository.GetOperation(ctx, id)
	if err == nil {
		return operationSnapshot(operation), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return OperationSnapshot{}, err
	}
	// A physically deleted successful operation still has a positive terminal
	// REST response. Workers and retries use Get and never reach this fallback.
	receipts, ok := s.repository.(operationCompletionReceiptReader)
	if !ok {
		return OperationSnapshot{}, err
	}
	receipt, receiptErr := receipts.ReadOperationCompletionReceipt(ctx, id)
	if receiptErr != nil {
		if errors.Is(receiptErr, sql.ErrNoRows) {
			return OperationSnapshot{}, err
		}
		return OperationSnapshot{}, receiptErr
	}
	return operationCompletionSnapshot(receipt), nil
}

func (s *Operations) ListSnapshots(ctx context.Context, states ...string) ([]OperationSnapshot, error) {
	operations, err := s.repository.ListOperations(ctx, states...)
	if err != nil {
		return nil, err
	}
	snapshots := make([]OperationSnapshot, 0, len(operations))
	for index := range operations {
		snapshots = append(snapshots, operationSnapshot(&operations[index]))
	}
	return snapshots, nil
}

// ListToolDiscoverySnapshots lists managed-tool operations for discovery.
// installAndMove widens the fixed install kind with tools-root moves; an empty
// state reports every approved discovery state, otherwise one state narrows it.
// Setup and Settings use it instead of the complete operation listing, whose
// snapshots are large and unrelated to tool progress.
func (s *Operations) ListToolDiscoverySnapshots(ctx context.Context, installAndMove bool, state string) ([]OperationSnapshot, error) {
	repository, ok := s.repository.(toolDiscoveryRepository)
	if !ok {
		return nil, fmt.Errorf("tool discovery repository is unavailable")
	}
	operations, err := repository.ListToolDiscoveryOperations(ctx, installAndMove, state)
	if err != nil {
		return nil, err
	}
	snapshots := make([]OperationSnapshot, 0, len(operations))
	for index := range operations {
		snapshots = append(snapshots, operationSnapshot(&operations[index]))
	}
	return snapshots, nil
}

// ListActiveSourceScanSnapshots lists only queued or running scans that own a
// source root. Sources discovery uses it instead of the complete operation
// listing, whose snapshots are large and unrelated to scan progress.
func (s *Operations) ListActiveSourceScanSnapshots(ctx context.Context) ([]OperationSnapshot, error) {
	repository, ok := s.repository.(activeSourceScanRepository)
	if !ok {
		return nil, fmt.Errorf("active source scan repository is unavailable")
	}
	operations, err := repository.ListActiveSourceScanOperations(ctx)
	if err != nil {
		return nil, err
	}
	snapshots := make([]OperationSnapshot, 0, len(operations))
	for index := range operations {
		snapshots = append(snapshots, operationSnapshot(&operations[index]))
	}
	return snapshots, nil
}

// CurrentOperationsQuery selects one page of the current-operations read model.
// Sort and Direction are validated by the repository; Locale selects the
// localized operation wording used when Sort is "operation".
type CurrentOperationsQuery struct {
	Status    string
	Kind      string
	Query     string
	Sort      string
	Direction string
	Locale    string
	Offset    int
}

// ListCurrentSnapshots lists operations filtered by attention state, kind, and
// free-text query. The repository that owns the operation read model implements
// the current-operations listing; a repository without it is unavailable.
func (s *Operations) ListCurrentSnapshots(ctx context.Context, query CurrentOperationsQuery) ([]OperationSnapshot, int, int, error) {
	repository, ok := s.repository.(currentOperationsRepository)
	if !ok {
		return nil, 0, 0, fmt.Errorf("current operations repository is unavailable")
	}
	rows, total, issueCount, err := repository.ListCurrentOperationsWithIssueCount(ctx, persistence.CurrentOperationsFilter{
		Status: query.Status, Kind: query.Kind, Query: query.Query,
		Sort: query.Sort, Direction: query.Direction, Locale: query.Locale,
		Offset: query.Offset,
	})
	if err != nil {
		return nil, 0, 0, err
	}
	snapshots := make([]OperationSnapshot, 0, len(rows))
	for index := range rows {
		row := &rows[index]
		snapshot := operationSnapshot(&row.Operation)
		snapshot.TargetLabel = row.TargetLabel
		snapshot.TargetRef = operationTargetRef(row.TargetRef)
		snapshot.MatchingRecheckMember = row.MatchingRecheckMember
		snapshot.RetryScheduledAt = row.RetryScheduledAt
		snapshot.DeliveryReason = row.DeliveryReason
		snapshot.DeliveryHTTPStatus = row.DeliveryHTTPStatus
		snapshot.DeliveryDiagnostic = row.DeliveryDiagnostic
		snapshot.DisplayState = row.DisplayState
		snapshot.OperationAttempt = row.ApplicationAttempt
		snapshot.RiverAttempt = row.RiverAttempt
		snapshot.MandatoryArtistSearch = row.MandatoryArtistSearch
		snapshot.ProviderFailure = row.ProviderFailure
		if row.ProviderFailureChild != nil {
			snapshot.ProviderFailureDiagnostic = &OperationProviderFailure{
				Child: *row.ProviderFailureChild, Diagnostic: row.ProviderFailureDiagnostic,
				DeliveryReason: row.ProviderFailureReason, HTTPStatus: row.ProviderFailureHTTPStatus,
			}
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, total, issueCount, nil
}

func operationTargetRef(ref *persistence.OperationTargetRef) *OperationTargetRef {
	if ref == nil {
		return nil
	}
	return &OperationTargetRef{
		Kind: ref.Kind, RootID: ref.RootID, LocationID: ref.LocationID,
		ReleaseID: ref.ReleaseID, PositionID: ref.PositionID,
		GroupID: ref.GroupID, ArtistID: ref.ArtistID,
	}
}

func operationSnapshot(operation *persistence.Operation) OperationSnapshot {
	var inputs struct {
		TargetIdentity string `json:"target_identity"`
	}
	_ = json.Unmarshal(operation.InputSnapshot, &inputs)
	return OperationSnapshot{
		ID: operation.ID, Kind: operation.Kind, State: operation.State, Stage: operation.Stage,
		TargetInstallationID: operation.TargetInstallationID, TargetSourceRootID: operation.TargetSourceRootID,
		TargetSourceLocationID: operation.TargetSourceLocationID,
		TargetIdentity:         inputs.TargetIdentity,
		BytesCompleted:         operation.BytesCompleted, BytesTotal: operation.BytesTotal, SafeError: operation.SafeError,
		CreatedAt: operation.CreatedAt, StartedAt: operation.StartedAt, FinishedAt: operation.FinishedAt, UpdatedAt: operation.UpdatedAt,
	}
}
func (s *Operations) Running(ctx context.Context, id uuid.UUID, stage string) error {
	return s.transition(ctx, id, "running", stage, "", nil)
}

// RunningForDelivery and its siblings fence stale River deliveries by the
// durable operation attempt and job ID. They are used by installation and
// source-artifact cleanup workers, whose job args intentionally contain only
// the operation ID.
func (s *Operations) RunningForDelivery(ctx context.Context, operation *persistence.Operation, stage string) error {
	return s.transitionForDelivery(ctx, operation, "running", stage, "", nil, nil)
}

// ClaimToolsExecutionDelivery admits filesystem work only for the current
// durable tools-operation delivery.
func (s *Operations) ClaimToolsExecutionDelivery(ctx context.Context, operation *persistence.Operation, riverJobID int64) (bool, error) {
	repository, ok := s.repository.(toolsExecutionClaimRepository)
	if !ok {
		return false, fmt.Errorf("tools execution claim repository is unavailable")
	}
	return repository.ClaimToolsExecutionDelivery(ctx, operation.ID, operation.Attempt, riverJobID, operation.Kind)
}

func (s *Operations) ReleaseToolsExecutionDelivery(ctx context.Context, operation *persistence.Operation, riverJobID int64) error {
	repository, ok := s.repository.(toolsExecutionClaimRepository)
	if !ok {
		return fmt.Errorf("tools execution claim repository is unavailable")
	}
	return repository.ReleaseToolsExecutionDelivery(ctx, operation.ID, operation.Attempt, riverJobID, operation.Kind)
}

func (s *Operations) ProgressForDelivery(ctx context.Context, operation *persistence.Operation, stage string, completed int64, total *int64) error {
	return s.transitionForDelivery(ctx, operation, "running", stage, "", nil, func(o *persistence.Operation) {
		o.BytesCompleted, o.BytesTotal = completed, total
	})
}

func (s *Operations) FailForDelivery(ctx context.Context, operation *persistence.Operation, stage, safe string, facts deliverydiagnostic.Facts) error {
	if safe == "" {
		return fmt.Errorf("operation failures require a safe error")
	}
	return s.transitionForDelivery(ctx, operation, "failed", stage, safe, &facts, nil)
}

func (s *Operations) SucceedForDelivery(ctx context.Context, operation *persistence.Operation, stage string) error {
	return s.transitionForDelivery(ctx, operation, "succeeded", stage, "", nil, nil)
}

// Provider delivery transitions are fenced by the claim's monotonically
// increasing execution epoch in addition to the durable attempt and job.
func (s *Operations) RunningForProviderDelivery(ctx context.Context, operation *persistence.Operation, epoch int64, stage string) error {
	return s.transitionForProviderDelivery(ctx, operation, epoch, "running", stage, false)
}

func (s *Operations) FailForProviderDelivery(ctx context.Context, expected *persistence.Operation, epoch int64, stage, safe string, outcome deliverydiagnostic.Outcome) error {
	fence, transition, err := s.providerFailureTransition(expected, epoch, stage, safe)
	if err != nil {
		return err
	}
	repository, ok := s.repository.(providerFailureTransitionRepository)
	if !ok {
		return fmt.Errorf("provider failure delivery fencing is unavailable")
	}
	outcome = providerFailureOutcome(ctx, outcome)
	changed, err := repository.FailProviderOperationForDelivery(ctx, fence, s.river, outcome, transition)
	return s.finishProviderFailure(ctx, fence.OperationID, outcome, changed, err)
}

func (s *Operations) failForProviderDeliveryWithLookupIssue(ctx context.Context, expected *persistence.Operation, epoch int64, stage, safe string, ticket persistence.ProviderRefreshTicket, issue persistence.MusicBrainzLookupIssue, outcome deliverydiagnostic.Outcome) error {
	fence, transition, err := s.providerFailureTransition(expected, epoch, stage, safe)
	if err != nil {
		return err
	}
	repository, ok := s.repository.(providerLookupIssueTransitionRepository)
	if !ok {
		return fmt.Errorf("provider lookup issue delivery fencing is unavailable")
	}
	outcome = providerFailureOutcome(ctx, outcome)
	changed, err := repository.FailProviderOperationWithMusicBrainzLookupIssue(ctx, fence, s.river, ticket, issue, outcome, transition)
	return s.finishProviderFailure(ctx, fence.OperationID, outcome, changed, err)
}

func (s *Operations) providerFailureTransition(expected *persistence.Operation, epoch int64, stage, safe string) (persistence.ProviderDeliveryFence, func(*persistence.Operation) error, error) {
	if expected == nil || expected.RiverJobID == nil || epoch < 1 {
		return persistence.ProviderDeliveryFence{}, nil, fmt.Errorf("provider operation delivery identity is unavailable")
	}
	if safe == "" {
		return persistence.ProviderDeliveryFence{}, nil, fmt.Errorf("operation failures require a safe error")
	}
	fence := persistence.ProviderDeliveryFence{OperationID: expected.ID, Attempt: expected.Attempt, RiverJobID: *expected.RiverJobID, ExecutionEpoch: epoch}
	now := s.now()
	return fence, func(operation *persistence.Operation) error {
		if operation.State == "succeeded" || operation.State == "failed" {
			return fmt.Errorf("operation is already final")
		}
		operation.State, operation.Stage = "failed", stage
		operation.SafeError, operation.FinishedAt = &safe, &now
		return nil
	}, nil
}

func (s *Operations) finishProviderFailure(ctx context.Context, id uuid.UUID, outcome deliverydiagnostic.Outcome, changed bool, err error) error {
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("provider operation delivery is no longer current")
	}
	s.notify(id)
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok && stamp.Valid() {
		deliverydiagnostic.ReportCommittedRiverFailure(ctx, outcome)
	} else {
		deliverydiagnostic.ReportFailure(ctx, outcome)
	}
	return nil
}

func (s *Operations) SucceedForProviderDelivery(ctx context.Context, operation *persistence.Operation, epoch int64, stage string) error {
	return s.transitionForProviderDelivery(ctx, operation, epoch, "succeeded", stage, false)
}

func (s *Operations) succeedLibraryRecordingReplay(ctx context.Context, operation *persistence.Operation, epoch int64, stage string) error {
	return s.transitionForProviderDelivery(ctx, operation, epoch, "succeeded", stage, true)
}

func (s *Operations) transitionForProviderDelivery(ctx context.Context, expected *persistence.Operation, epoch int64, state, stage string, libraryReplay bool) error {
	if expected == nil || expected.RiverJobID == nil || epoch < 1 {
		return fmt.Errorf("provider operation delivery identity is unavailable")
	}
	repository, ok := s.repository.(providerOperationDeliveryTransitionRepository)
	if !ok {
		return fmt.Errorf("provider operation delivery fencing is unavailable")
	}
	now := s.now()
	transition := func(operation *persistence.Operation) error {
		if operation.State == "succeeded" || operation.State == "failed" {
			return fmt.Errorf("operation is already final")
		}
		operation.State, operation.Stage = state, stage
		if state == "running" && operation.StartedAt == nil {
			operation.StartedAt = &now
		}
		if state == "succeeded" {
			operation.FinishedAt = &now
		}
		return nil
	}
	var changed bool
	var err error
	if libraryReplay {
		replayRepository, ok := s.repository.(libraryRecordingReplayTransitionRepository)
		if !ok {
			return fmt.Errorf("library recording search replay fencing is unavailable")
		}
		changed, err = replayRepository.TransitionLibraryRecordingSearchReplay(ctx, expected.ID, expected.Attempt, *expected.RiverJobID, epoch, s.river, transition)
	} else if wakeRepository, ok := s.repository.(providerMatchingWakeTransitionRepository); ok {
		changed, err = wakeRepository.TransitionProviderOperationForDeliveryWithMatchingWake(ctx, expected.ID, expected.Attempt, *expected.RiverJobID, epoch, s.river, transition)
	} else {
		changed, err = repository.TransitionProviderOperationForDelivery(ctx, expected.ID, expected.Attempt, *expected.RiverJobID, epoch, transition)
	}
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("provider operation delivery is no longer current")
	}
	s.notify(expected.ID)
	return nil
}

func (s *Operations) transitionForDelivery(ctx context.Context, expected *persistence.Operation, state, stage, safe string, facts *deliverydiagnostic.Facts, modify func(*persistence.Operation)) error {
	if expected == nil || expected.RiverJobID == nil {
		return fmt.Errorf("operation delivery identity is unavailable")
	}
	repository, ok := s.repository.(operationDeliveryTransitionRepository)
	if !ok {
		return fmt.Errorf("operation delivery fencing is unavailable")
	}
	now := s.now()
	transition := func(operation *persistence.Operation) error {
		if operation.State == "succeeded" || operation.State == "failed" {
			return fmt.Errorf("operation is already final")
		}
		operation.State, operation.Stage = state, stage
		if state == "running" && operation.StartedAt == nil {
			operation.StartedAt = &now
		}
		if state == "failed" {
			operation.SafeError = &safe
			operation.FinishedAt = &now
		}
		if modify != nil {
			modify(operation)
		}
		return nil
	}
	var changed, diagnosticCommitted bool
	var err error
	if _, stamped := deliverydiagnostic.ExecutionStampFromContext(ctx); stamped && facts != nil {
		diagnosticRepository, ok := repository.(interface {
			FailOperationForDeliveryWithDiagnostic(context.Context, uuid.UUID, int, int64, deliverydiagnostic.Facts, func(*persistence.Operation) error) (bool, bool, error)
		})
		if !ok {
			return fmt.Errorf("terminal operation diagnostic settlement is unavailable")
		}
		changed, diagnosticCommitted, err = diagnosticRepository.FailOperationForDeliveryWithDiagnostic(ctx, expected.ID, expected.Attempt, *expected.RiverJobID, *facts, transition)
	} else {
		changed, err = repository.TransitionOperationForDelivery(ctx, expected.ID, expected.Attempt, *expected.RiverJobID, transition)
	}
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("operation delivery is no longer current")
	}
	if diagnosticCommitted {
		deliverydiagnostic.ReportCommittedFailure(ctx, *facts)
	}
	s.notify(expected.ID)
	return nil
}
func (s *Operations) Progress(ctx context.Context, id uuid.UUID, stage string, completed int64, total *int64) error {
	return s.transition(ctx, id, "running", stage, "", func(o *persistence.Operation) { o.BytesCompleted = completed; o.BytesTotal = total })
}
func (s *Operations) Succeed(ctx context.Context, id uuid.UUID, stage string) error {
	return s.transition(ctx, id, "succeeded", stage, "", nil)
}
func (s *Operations) Fail(ctx context.Context, id uuid.UUID, stage, safe string) error {
	if safe == "" {
		return fmt.Errorf("operation failures require a safe error")
	}
	return s.transition(ctx, id, "failed", stage, safe, nil)
}

// publicationSourceCleanupOperationKind is the stored kind of a publication
// source cleanup. Its River delivery uses its own kind, so the generic
// operation retry would hand the job to the install/move dispatcher.
const publicationSourceCleanupOperationKind = "cleanup_publication_sources_v1"
const publicationSourceCleanupRecoveryOperationKind = "retry_publication_sources_v1"

// publicationSourceCleanupRetryError refuses a generic retry for publication
// source cleanup work before any state, attempt, or River job mutation. Retries
// of this kind are only admitted by the dedicated explicit recovery flow.
func publicationSourceCleanupRetryError(kind string) error {
	if kind != publicationSourceCleanupOperationKind && kind != publicationSourceCleanupRecoveryOperationKind {
		return nil
	}
	return fmt.Errorf("retry operation: publication source cleanup requires an explicit recovery")
}

func libraryDeletionRetryError(kind string) error {
	if kind == persistence.LibraryDeletionOperationKind {
		return fmt.Errorf("retry operation: library deletion requires explicit recovery")
	}
	return nil
}

func (s *Operations) Retry(ctx context.Context, id uuid.UUID) (*persistence.Operation, error) {
	if s.enqueuer != nil {
		return s.retryEnqueued(ctx, id)
	}
	existing, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := libraryDeletionRetryError(existing.Kind); err != nil {
		return nil, err
	}
	// Checked before the state gate so an incomplete cleanup operation gets the
	// same rejection as a failed one.
	if err := publicationSourceCleanupRetryError(existing.Kind); err != nil {
		return nil, err
	}
	if existing.MandatoryArtistSearch {
		return nil, persistence.ErrMandatoryArtistSearchParentRetry
	}
	if existing.Kind == "publish_track_v1" {
		return nil, fmt.Errorf("retry operation: publication retry requires a River client")
	}
	if existing.State != "failed" {
		return nil, fmt.Errorf("only failed operations can be retried")
	}
	if existing.Kind == SourceAnalysisArtifactCleanupOperationKind {
		return nil, fmt.Errorf("cleanup failures require a new explicit artifact selection")
	}
	if existing.Kind == SourceAnalysisOperationKind {
		return s.retryAnalysis(ctx, existing)
	}
	// A matching retry advances the run's delivery epoch and registers its next
	// River job; the generic fallback would flip the operation back to queued
	// while the run's fence stays stale, so refuse it before any state mutation.
	if existing.Kind == "matching_evaluation_v1" {
		return nil, fmt.Errorf("retry operation: matching delivery repository is unavailable")
	}
	if existing.Kind == persistence.MatchingApplyOperationKind {
		return nil, fmt.Errorf("retry operation: matching apply repository is unavailable")
	}
	existing.State = "queued"
	if !strings.HasPrefix(existing.Stage, "retry:") {
		existing.Stage = "retry:" + existing.Stage
	}
	existing.SafeError = nil
	existing.StartedAt = nil
	existing.FinishedAt = nil
	existing.BytesCompleted = 0
	if err := s.repository.UpdateOperation(ctx, existing); err != nil {
		return nil, err
	}
	s.notify(id)
	return existing, nil
}

// retryEnqueued re-queues one failed operation with a new River job. The kind of
// an operation never changes, so reading it here routes the retry; whether a
// retry is allowed at all is decided again inside the transaction that does the
// work.
func (s *Operations) retryEnqueued(ctx context.Context, id uuid.UUID) (*persistence.Operation, error) {
	existing, err := s.repository.GetOperation(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := libraryDeletionRetryError(existing.Kind); err != nil {
		return nil, err
	}
	operation, err := s.enqueueRetry(ctx, existing)
	if err != nil {
		return nil, err
	}
	if operation == nil {
		return nil, fmt.Errorf("retry operation: repository returned no operation")
	}
	s.notify(operation.ID)
	return operation, nil
}

// enqueueRetry keeps the generic retry only for the kinds the install/move
// dispatcher owns. A scan retry is a new complete traversal of its root;
// normalized analysis retries are delegated to the source-analysis service;
// cleanup retries require the dedicated explicit recovery flow. Any other kind
// fails closed before the attempt changes or a River job is inserted.
func (s *Operations) enqueueRetry(ctx context.Context, existing *persistence.Operation) (*persistence.Operation, error) {
	if existing.MandatoryArtistSearch {
		return nil, persistence.ErrMandatoryArtistSearchParentRetry
	}
	if existing.Kind == "refresh_genre_catalog_v1" {
		return nil, fmt.Errorf("genre catalog refreshes must be started as new operations")
	}
	if err := publicationSourceCleanupRetryError(existing.Kind); err != nil {
		return nil, err
	}
	switch existing.Kind {
	case "matching_evaluation_v1":
		matching, ok := s.enqueuer.(matchingRetryEnqueuer)
		if !ok || s.river == nil {
			return nil, fmt.Errorf("retry operation: matching delivery repository is unavailable")
		}
		return matching.RetryMatchingEvaluationOperationAndEnqueue(ctx, existing.ID, s.river, MatchingEvaluationOperationArgs{OperationID: existing.ID}, nil)
	case persistence.MatchingApplyOperationKind:
		apply, ok := s.enqueuer.(matchingApplyRetryEnqueuer)
		if !ok || s.river == nil {
			return nil, fmt.Errorf("retry operation: matching apply repository is unavailable")
		}
		return apply.RequeueMatchingApplyOperation(ctx, existing.ID, s.river, persistence.MatchingApplyOperationArgs{OperationID: existing.ID}, nil, false)
	case "publish_track_v1":
		publication, ok := s.enqueuer.(publicationRetryEnqueuer)
		if !ok || s.river == nil {
			return nil, fmt.Errorf("retry operation: publication retry repository is unavailable")
		}
		return publication.RetryPublicationOperationAndEnqueue(ctx, existing.ID, s.river)
	case acoustIDLookupOperationKind:
		return s.enqueuer.RetryOperationAndEnqueue(ctx, existing.ID, s.river, ProviderFetchOperationArgs{OperationID: existing.ID}, acoustIDFetchInsertOpts())
	case "provider_release_lookup", "provider_recording_lookup", "provider_release_search", "provider_recording_search", "provider_artist_search", "provider_artist_lookup", "provider_artist_release_browse":
		discography := existing.Kind == artistDiscographyOperationKind &&
			existing.ProviderCacheKey != nil && strings.HasPrefix(*existing.ProviderCacheKey, artistDiscographyCachePrefix)
		args := ProviderFetchOperationArgs{OperationID: existing.ID, Discography: discography}
		return s.enqueuer.RetryOperationAndEnqueue(ctx, existing.ID, s.river, args, nil)
	case SourceScanOperationKind:
		if s.scanRetry == nil {
			return nil, fmt.Errorf("retry operation: the repository cannot re-queue a source scan")
		}
		return s.scanRetry.RetrySourceScanOperationAndEnqueue(ctx, existing.ID, s.river, ScanSourceJobArgs{OperationID: existing.ID}, nil)
	case SourceAnalysisOperationKind:
		return s.retryAnalysis(ctx, existing)
	case SourceAnalysisArtifactCleanupOperationKind:
		return nil, fmt.Errorf("cleanup failures require a new explicit artifact selection")
	case "install", "move_tools_root":
		return s.enqueuer.RetryOperationAndEnqueue(ctx, existing.ID, s.river, OperationJobArgs{OperationID: existing.ID}, nil)
	default:
		return nil, fmt.Errorf("retry operation: unsupported operation kind %q", existing.Kind)
	}
}

func (s *Operations) retryAnalysis(ctx context.Context, existing *persistence.Operation) (*persistence.Operation, error) {
	if existing.State != "failed" {
		return nil, fmt.Errorf("only failed operations can be retried")
	}
	snapshot, err := persistence.ValidateSourceAnalysisOperationContract(existing)
	if err != nil {
		return nil, fmt.Errorf("retry operation: %w", err)
	}
	if snapshot.Mode != persistence.SourceAnalysisModeSingleStep &&
		(snapshot.Mode != persistence.SourceAnalysisModeBatch || len(snapshot.WorkIDs) != 1) {
		return nil, fmt.Errorf("retry operation: source analysis batch operations with multiple works cannot be retried")
	}
	if s.analysisRetry == nil {
		return nil, fmt.Errorf("retry operation: source analysis retry is unavailable")
	}
	return s.analysisRetry.RetryOperation(ctx, existing.ID)
}
func (s *Operations) Dismiss(ctx context.Context, id uuid.UUID) error {
	return s.repository.DismissOperation(ctx, id)
}
func (s *Operations) Cleanup(ctx context.Context) error {
	return s.repository.DeleteSucceededBefore(ctx, s.now().Add(-24*time.Hour))
}
func (s *Operations) transition(ctx context.Context, id uuid.UUID, state, stage, safe string, modify func(*persistence.Operation)) error {
	var pendingRootID uuid.UUID
	err := s.repository.TransitionOperation(ctx, id, func(o *persistence.Operation) error {
		if o.State == "succeeded" || o.State == "failed" {
			return fmt.Errorf("operation is already final")
		}
		now := s.now()
		if (state == "succeeded" || state == "failed") && o.TargetSourceRootID != nil {
			pendingRootID = *o.TargetSourceRootID
		}
		o.State = state
		o.Stage = stage
		if state == "running" && o.StartedAt == nil {
			o.StartedAt = &now
		}
		if state == "failed" {
			o.SafeError = &safe
			o.FinishedAt = &now
		}
		if state == "succeeded" {
			o.FinishedAt = &now
		}
		if modify != nil {
			modify(o)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.notify(id)
	if pendingRootID != uuid.Nil && s.pending != nil {
		if _, err := s.pending.AdmitPending(context.WithoutCancel(ctx), pendingRootID); err != nil {
			slog.WarnContext(ctx, "pending source analysis admission failed after operation settled",
				"operation", id, "root", pendingRootID, "cause", err)
		}
	}
	return nil
}
func (s *Operations) Subscribe(id uuid.UUID) (<-chan struct{}, func()) {
	channel := make(chan struct{}, 1)
	s.mu.Lock()
	if s.watchers[id] == nil {
		s.watchers[id] = map[chan struct{}]struct{}{}
	}
	s.watchers[id][channel] = struct{}{}
	s.mu.Unlock()
	return channel, func() {
		s.mu.Lock()
		delete(s.watchers[id], channel)
		if len(s.watchers[id]) == 0 {
			delete(s.watchers, id)
		}
		close(channel)
		s.mu.Unlock()
	}
}

// SubscribeAll wakes for changes to any operation. Like Subscribe, it carries
// no operation data; clients must re-read snapshots through REST.
func (s *Operations) SubscribeAll() (<-chan struct{}, func()) {
	channel := make(chan struct{}, 1)
	s.mu.Lock()
	s.allWatchers[channel] = struct{}{}
	s.mu.Unlock()
	return channel, func() {
		s.mu.Lock()
		delete(s.allWatchers, channel)
		close(channel)
		s.mu.Unlock()
	}
}

func (s *Operations) Notify(id uuid.UUID) {
	s.notify(id)
}

func (s *Operations) notify(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for channel := range s.watchers[id] {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
	for channel := range s.allWatchers {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
}
