package service

import (
	"context"
	"errors"
	"sync"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// scriptedPublicationExecutorRepository exposes only explicit callbacks. An
// unconfigured call fails immediately instead of simulating persistence rules.
type scriptedPublicationExecutorRepository struct {
	guards                      []persistence.PublicationDeliveryGuard
	committedResult             *persistence.PublicationResult
	pendingOrdinary             *persistence.OrdinaryPublicationInstallReceipt
	getOperation                func(context.Context, uuid.UUID) (*persistence.Operation, error)
	readAttempt                 func(context.Context, uuid.UUID) (*persistence.TrackPublicationAttempt, error)
	claim                       func(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationDeliveryClaimOutcome, error)
	preparationInputs           func(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationInputs, bool, error)
	manualLyricsInputs          func(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationInputs, bool, error)
	coverInput                  func(context.Context, persistence.PublicationDeliveryGuard) (persistence.PublicationAttemptCoverInput, bool, error)
	sourceHold                  func(context.Context, persistence.PublicationDeliveryGuard) (uuid.UUID, bool, error)
	checkSourceHold             func(context.Context, persistence.PublicationDeliveryGuard, uuid.UUID) (persistence.PublicationSourceHold, bool, error)
	obsoleteOutput              func(context.Context, persistence.PublicationDeliveryGuard, string) (*persistence.PublicationObsoleteOutputCandidate, error)
	resultCurrent               func(context.Context, persistence.PublicationDeliveryGuard) (bool, error)
	commit                      func(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationResult) (bool, error)
	publicationToolsForDelivery func(context.Context, persistence.PublicationDeliveryGuard) ([]persistence.SourceAnalysisToolSelection, *persistence.ToolInstallation, string, bool, error)
	checkDelivery               func(context.Context, persistence.PublicationDeliveryGuard) (bool, error)
	registerWorkspace           func(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationWorkspaceKind, string) (persistence.PublicationWorkspace, error)
	confirmWorkspaceDirectory   func(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationWorkspaceKind, persistence.PublicationWorkspace) error
	confirmWorkspaceMarker      func(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationWorkspaceKind, persistence.PublicationWorkspace, fileversion.Stamp) error
}

func (repository *scriptedPublicationExecutorRepository) ConfirmPublicationWorkspaceDirectory(ctx context.Context, guard persistence.PublicationDeliveryGuard, kind persistence.PublicationWorkspaceKind, workspace persistence.PublicationWorkspace) error {
	if repository.confirmWorkspaceDirectory == nil {
		return errUnexpectedPublicationRepositoryCall
	}
	return repository.confirmWorkspaceDirectory(ctx, guard, kind, workspace)
}

func (repository *scriptedPublicationExecutorRepository) ConfirmPublicationWorkspaceMarker(ctx context.Context, guard persistence.PublicationDeliveryGuard, kind persistence.PublicationWorkspaceKind, workspace persistence.PublicationWorkspace, version fileversion.Stamp) error {
	if repository.confirmWorkspaceMarker == nil {
		return errUnexpectedPublicationRepositoryCall
	}
	return repository.confirmWorkspaceMarker(ctx, guard, kind, workspace, version)
}

var errUnexpectedPublicationRepositoryCall = errors.New("unexpected publication repository call")

func (repository *scriptedPublicationExecutorRepository) RegisterPublicationWorkspace(ctx context.Context, guard persistence.PublicationDeliveryGuard, kind persistence.PublicationWorkspaceKind, root string) (persistence.PublicationWorkspace, error) {
	if repository.registerWorkspace == nil {
		return persistence.PublicationWorkspace{}, errUnexpectedPublicationRepositoryCall
	}
	return repository.registerWorkspace(ctx, guard, kind, root)
}

var _ publicationExecutorRepository = (*scriptedPublicationExecutorRepository)(nil)

func (repository *scriptedPublicationExecutorRepository) record(guard persistence.PublicationDeliveryGuard) {
	repository.guards = append(repository.guards, guard)
}

func (repository *scriptedPublicationExecutorRepository) GetOperation(ctx context.Context, id uuid.UUID) (*persistence.Operation, error) {
	if repository.getOperation == nil {
		return nil, errUnexpectedPublicationRepositoryCall
	}
	return repository.getOperation(ctx, id)
}
func (repository *scriptedPublicationExecutorRepository) ReadPublicationAttempt(ctx context.Context, id uuid.UUID) (*persistence.TrackPublicationAttempt, error) {
	if repository.readAttempt == nil {
		return nil, errUnexpectedPublicationRepositoryCall
	}
	return repository.readAttempt(ctx, id)
}
func (repository *scriptedPublicationExecutorRepository) ClaimPublicationDelivery(ctx context.Context, guard persistence.PublicationDeliveryGuard) (persistence.PublicationDeliveryClaimOutcome, error) {
	repository.record(guard)
	if repository.claim == nil {
		return persistence.PublicationDeliveryBlocked, errUnexpectedPublicationRepositoryCall
	}
	return repository.claim(ctx, guard)
}
func (repository *scriptedPublicationExecutorRepository) PublicationPreparationInputs(ctx context.Context, guard persistence.PublicationDeliveryGuard) (persistence.PublicationInputs, bool, error) {
	repository.record(guard)
	if repository.preparationInputs == nil {
		return persistence.PublicationInputs{}, false, errUnexpectedPublicationRepositoryCall
	}
	return repository.preparationInputs(ctx, guard)
}
func (repository *scriptedPublicationExecutorRepository) PublicationManualLyricsPreparationInputs(ctx context.Context, guard persistence.PublicationDeliveryGuard) (persistence.PublicationInputs, bool, error) {
	repository.record(guard)
	if repository.manualLyricsInputs == nil {
		return persistence.PublicationInputs{}, false, errUnexpectedPublicationRepositoryCall
	}
	return repository.manualLyricsInputs(ctx, guard)
}
func (repository *scriptedPublicationExecutorRepository) PublicationAttemptCoverInputForDelivery(ctx context.Context, guard persistence.PublicationDeliveryGuard) (persistence.PublicationAttemptCoverInput, bool, error) {
	repository.record(guard)
	if repository.coverInput == nil {
		return persistence.PublicationAttemptCoverInput{}, false, errUnexpectedPublicationRepositoryCall
	}
	return repository.coverInput(ctx, guard)
}
func (repository *scriptedPublicationExecutorRepository) PublicationSourceHoldForDelivery(ctx context.Context, guard persistence.PublicationDeliveryGuard) (uuid.UUID, bool, error) {
	repository.record(guard)
	if repository.sourceHold == nil {
		return uuid.Nil, false, errUnexpectedPublicationRepositoryCall
	}
	return repository.sourceHold(ctx, guard)
}
func (repository *scriptedPublicationExecutorRepository) CheckPublicationSourceHoldForDelivery(ctx context.Context, guard persistence.PublicationDeliveryGuard, id uuid.UUID) (persistence.PublicationSourceHold, bool, error) {
	repository.record(guard)
	if repository.checkSourceHold == nil {
		return persistence.PublicationSourceHold{}, false, errUnexpectedPublicationRepositoryCall
	}
	return repository.checkSourceHold(ctx, guard, id)
}
func (repository *scriptedPublicationExecutorRepository) ReadPublicationObsoleteOutputCandidate(ctx context.Context, guard persistence.PublicationDeliveryGuard, path string) (*persistence.PublicationObsoleteOutputCandidate, error) {
	repository.record(guard)
	if repository.obsoleteOutput == nil {
		return nil, errUnexpectedPublicationRepositoryCall
	}
	return repository.obsoleteOutput(ctx, guard, path)
}
func (repository *scriptedPublicationExecutorRepository) CheckPublicationResultCurrent(ctx context.Context, guard persistence.PublicationDeliveryGuard) (bool, error) {
	repository.record(guard)
	if repository.resultCurrent == nil {
		return false, errUnexpectedPublicationRepositoryCall
	}
	return repository.resultCurrent(ctx, guard)
}

func (repository *scriptedPublicationExecutorRepository) CheckPublicationTargetReplacement(ctx context.Context, guard persistence.PublicationDeliveryGuard, relativePath string) (bool, error) {
	return true, nil
}

func (repository *scriptedPublicationExecutorRepository) MarkPublicationDeliveryReturned(ctx context.Context, guard persistence.PublicationDeliveryGuard) error {
	return nil
}

func (repository *scriptedPublicationExecutorRepository) CommitPublicationResult(ctx context.Context, guard persistence.PublicationDeliveryGuard, result persistence.PublicationResult) (bool, error) {
	repository.record(guard)
	repository.committedResult = &result
	if repository.commit == nil {
		return false, errUnexpectedPublicationRepositoryCall
	}
	return repository.commit(ctx, guard, result)
}
func (repository *scriptedPublicationExecutorRepository) BeginOrdinaryPublicationInstall(
	ctx context.Context, guard persistence.PublicationDeliveryGuard, _ persistence.PublicationInputs,
	receipt persistence.OrdinaryPublicationInstallReceipt,
) (*persistence.OrdinaryPublicationInstallReceipt, error) {
	current, err := repository.CheckPublicationResultCurrent(ctx, guard)
	if err != nil || !current {
		return nil, errors.Join(err, persistence.ErrPublicationAdmissionConflict, persistence.ErrOrdinaryPublicationInstallNotAdmitted)
	}
	if repository.pendingOrdinary != nil {
		return nil, persistence.ErrOrdinaryPublicationInstallPending
	}
	receipt.Token = uuid.New()
	repository.pendingOrdinary = &receipt
	return &receipt, nil
}
func (repository *scriptedPublicationExecutorRepository) PendingOrdinaryPublicationInstall(context.Context, persistence.PublicationDeliveryGuard) (*persistence.OrdinaryPublicationInstallReceipt, error) {
	return repository.pendingOrdinary, nil
}
func (repository *scriptedPublicationExecutorRepository) FinishOrdinaryPublicationInstall(ctx context.Context, guard persistence.PublicationDeliveryGuard, token uuid.UUID) (bool, error) {
	if repository.pendingOrdinary == nil || repository.pendingOrdinary.Token != token || guard.OrdinaryInstallLeaseToken != token {
		return false, errUnexpectedPublicationRepositoryCall
	}
	ok, err := repository.CommitPublicationResult(ctx, guard, repository.pendingOrdinary.Result)
	if err == nil && ok {
		repository.pendingOrdinary = nil
	}
	return ok, err
}
func (repository *scriptedPublicationExecutorRepository) AbortUnstartedOrdinaryPublicationInstall(_ context.Context, guard persistence.PublicationDeliveryGuard, token uuid.UUID) error {
	if repository.pendingOrdinary == nil || repository.pendingOrdinary.Token != token || guard.OrdinaryInstallLeaseToken != token {
		return errUnexpectedPublicationRepositoryCall
	}
	repository.pendingOrdinary = nil
	return nil
}
func (repository *scriptedPublicationExecutorRepository) ReadOrdinaryPublicationInstallState(_ context.Context, _ persistence.PublicationDeliveryGuard,
	receipt persistence.OrdinaryPublicationInstallReceipt,
) (persistence.OrdinaryPublicationInstallState, error) {
	if repository.pendingOrdinary != nil && persistence.SameOrdinaryPublicationInstallReceipt(*repository.pendingOrdinary, receipt) {
		return persistence.OrdinaryPublicationInstallPending, nil
	}
	return persistence.OrdinaryPublicationInstallUnknown, nil
}
func (repository *scriptedPublicationExecutorRepository) PublicationToolsForDelivery(ctx context.Context, guard persistence.PublicationDeliveryGuard) ([]persistence.SourceAnalysisToolSelection, *persistence.ToolInstallation, string, bool, error) {
	repository.record(guard)
	if repository.publicationToolsForDelivery == nil {
		return nil, nil, "", false, errUnexpectedPublicationRepositoryCall
	}
	return repository.publicationToolsForDelivery(ctx, guard)
}
func (repository *scriptedPublicationExecutorRepository) CheckPublicationDelivery(ctx context.Context, guard persistence.PublicationDeliveryGuard) (bool, error) {
	repository.record(guard)
	if repository.checkDelivery == nil {
		return false, errUnexpectedPublicationRepositoryCall
	}
	return repository.checkDelivery(ctx, guard)
}

type scriptedSettingsStore struct {
	mu     sync.RWMutex
	values map[string]string
}

func newScriptedSettingsStore(values map[string]string) *scriptedSettingsStore {
	copy := make(map[string]string, len(values))
	for key, value := range values {
		copy[key] = value
	}
	return &scriptedSettingsStore{values: copy}
}
func (store *scriptedSettingsStore) Get(_ context.Context, key string) (string, bool, error) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	value, exists := store.values[key]
	return value, exists, nil
}
func (store *scriptedSettingsStore) Set(_ context.Context, key, value string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.values[key] = value
	return nil
}
func (store *scriptedSettingsStore) SetMany(_ context.Context, values map[string]string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	for key, value := range values {
		store.values[key] = value
	}
	return nil
}
func (store *scriptedSettingsStore) SetIfAbsent(_ context.Context, key, value string) (string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, exists := store.values[key]; !exists {
		store.values[key] = value
	}
	return store.values[key], nil
}
func (store *scriptedSettingsStore) InitializePlatform(_ context.Context, goos, goarch string) (string, string, bool, error) {
	return goos, goarch, true, nil
}
