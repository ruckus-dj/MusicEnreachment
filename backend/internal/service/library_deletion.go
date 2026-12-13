package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

const libraryDeletionFailureMessage = "library deletion could not safely remove all captured publications"

const LibraryDeletionOperationKind = persistence.LibraryDeletionOperationKind

var ErrLibraryDeletionConflict = persistence.ErrLibraryDeletionConflict
var ErrLibraryDeletionBlocked = persistence.ErrLibraryDeletionBlocked
var ErrLibraryDeletionReleaseNotFound = persistence.ErrLibraryReleaseNotFound
var ErrLibraryDeletionConfirmationUnavailable = errors.New("library deletion confirmation is unavailable or expired")

type libraryDeletionRepository interface {
	publicationFileKeyReader
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	CaptureLibraryDeletionPreview(context.Context, string, uuid.UUID, uuid.UUID, func(context.Context, string, persistence.LibraryDeletionPreview, map[uuid.UUID]uuid.UUID) ([]json.RawMessage, error)) (persistence.LibraryDeletionPreview, []json.RawMessage, error)
	FindLibraryDeletionConfirmation(context.Context, uuid.UUID, string) (*persistence.Operation, error)
	AdmitLibraryDeletionOperation(context.Context, uuid.UUID, string, time.Time, persistence.LibraryDeletionPreview, []json.RawMessage, persistence.RiverInserter, *river.InsertOpts) (*persistence.Operation, error)
	ClaimLibraryDeletionDelivery(context.Context, persistence.LibraryDeletionDeliveryGuard) (persistence.LibraryDeletionDeliveryClaimOutcome, error)
	SettleLibraryDeletionPublication(context.Context, persistence.LibraryDeletionDeliveryGuard, uuid.UUID, func(context.Context, json.RawMessage) error) (bool, error)
	FinalizeLibraryDeletion(context.Context, persistence.LibraryDeletionDeliveryGuard) (bool, error)
	FailLibraryDeletionDelivery(context.Context, persistence.LibraryDeletionDeliveryGuard, string, deliverydiagnostic.Facts) (bool, error)
	RetryLibraryDeletionOperationAndEnqueue(context.Context, uuid.UUID, persistence.RiverInserter) (*persistence.Operation, error)
}

type LibraryDeletionBlocker struct {
	PositionID uuid.UUID `json:"position_id,omitempty"`
	Code       string    `json:"code"`
	Message    string    `json:"message"`
}

type LibraryDeletionOutputFact struct {
	PositionID   uuid.UUID `json:"position_id"`
	RelativePath string    `json:"relative_path"`
	Capturable   bool      `json:"capturable"`
}

type LibraryDeletionArtistRelease struct {
	Title string `json:"title"`
}

type LibraryDeletionCoartistWarning struct {
	ReleaseTitle string   `json:"release_title"`
	ArtistNames  []string `json:"artist_names"`
}

// LibraryDeletionPreview is an explicit-confirmation capability. Its frozen
// witnesses are private and cannot be replaced by a caller before admission.
type LibraryDeletionPreview struct {
	Kind               string                           `json:"kind"`
	ReleaseID          uuid.UUID                        `json:"release_id"`
	Title              string                           `json:"title"`
	ArtistReleases     []LibraryDeletionArtistRelease   `json:"artist_releases"`
	CoartistWarnings   []LibraryDeletionCoartistWarning `json:"coartist_warnings"`
	PublicationIDs     []uuid.UUID                      `json:"publication_ids"`
	RecordingIDs       []uuid.UUID                      `json:"recording_ids"`
	RecordingCount     int                              `json:"recording_count"`
	OutputFacts        []LibraryDeletionOutputFact      `json:"outputs"`
	Blockers           []LibraryDeletionBlocker         `json:"blockers"`
	ConfirmationDigest string                           `json:"confirmation_digest"`
	persistencePreview persistence.LibraryDeletionPreview
	witnesses          []json.RawMessage
	expiresAt          time.Time
}

// LibraryDeletionService owns only publication cleanup and library row removal.
// The supplied coordinator must be the same instance used by publication flows.
type LibraryDeletionService struct {
	repository  libraryDeletionRepository
	coordinator *publication.Coordinator
	bootUUID    uuid.UUID
	opener      sourcefs.OutputOpener
	previewsMu  sync.Mutex
	previews    map[string]cachedLibraryDeletionPreview
}

type cachedLibraryDeletionPreview struct {
	preview LibraryDeletionPreview
	expires time.Time
}

const libraryDeletionPreviewLifetime = 10 * time.Minute
const libraryDeletionPreviewCacheLimit = 128

func NewLibraryDeletionService(repository *persistence.SetupManagerRepository, coordinator *publication.Coordinator, bootUUID uuid.UUID, opener sourcefs.OutputOpener) *LibraryDeletionService {
	var repositoryDependency libraryDeletionRepository
	if repository != nil {
		repositoryDependency = repository
	}
	if opener == nil {
		opener = sourcefs.NewOutputOpener()
	}
	return &LibraryDeletionService{repository: repositoryDependency, coordinator: coordinator, bootUUID: bootUUID, opener: opener, previews: make(map[string]cachedLibraryDeletionPreview)}
}

// Preview captures witnessed output versions from a database snapshot. It
// excludes output reset, but a concurrent mutation of a position can only make
// the preview ineligible at capture or at the exact confirmation check.
func (service *LibraryDeletionService) Preview(ctx context.Context, kind string, releaseID, positionID uuid.UUID) (*LibraryDeletionPreview, error) {
	if err := service.validateDependencies(ctx); err != nil {
		return nil, err
	}
	unlock, err := service.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Shared}})
	if err != nil {
		return nil, err
	}
	defer unlock()
	var facts []LibraryDeletionOutputFact
	blockers := make([]LibraryDeletionBlocker, 0)
	preview, witnesses, err := service.repository.CaptureLibraryDeletionPreview(ctx, kind, releaseID, positionID,
		func(ctx context.Context, outputRoot string, preview persistence.LibraryDeletionPreview, claimIDs map[uuid.UUID]uuid.UUID) ([]json.RawMessage, error) {
			facts = make([]LibraryDeletionOutputFact, 0, len(preview.Publications))
			witnesses := make([]json.RawMessage, 0, len(preview.Publications))
			for _, current := range preview.Publications {
				fact := LibraryDeletionOutputFact{PositionID: current.PositionID, RelativePath: current.RelativePath}
				if slices.Contains(preview.Blockers, current.PositionID.String()) {
					facts = append(facts, fact)
					continue
				}
				claimID := claimIDs[current.PositionID]
				if claimID == uuid.Nil {
					fact.Capturable = false
					facts = append(facts, fact)
					continue
				}
				root, openErr := service.opener.OpenRoot(ctx, outputRoot)
				if openErr != nil {
					facts = append(facts, fact)
					blockers = append(blockers, LibraryDeletionBlocker{PositionID: current.PositionID, Code: "output_root_unavailable", Message: "output root is unavailable for safe verification"})
					continue
				}
				captured, captureErr := captureObsoletePublicationOutput(ctx, root, outputRoot, current, claimID)
				closeErr := root.Close()
				if captureErr != nil || closeErr != nil {
					facts = append(facts, fact)
					blockers = append(blockers, LibraryDeletionBlocker{PositionID: current.PositionID, Code: "output_not_capturable", Message: "current output does not match its registered ownership"})
					continue
				}
				fact.Capturable = true
				facts = append(facts, fact)
				mtime := captured.ModifiedAt.UnixMicro()
				witness := persistence.LibraryDeletionPublicationWitness{
					PositionID: current.PositionID, Epoch: current.Epoch, Generation: current.Generation,
					RelativePath: current.RelativePath, OutputRoot: filepath.Clean(outputRoot), NativePath: captured.NativePath,
					FileSize: &captured.FileSize, ModifiedAt: &mtime,
				}
				raw, marshalErr := json.Marshal(witness)
				if marshalErr != nil {
					return nil, fmt.Errorf("encode frozen library deletion output: %w", marshalErr)
				}
				witnesses = append(witnesses, raw)
			}
			for _, id := range preview.Blockers {
				positionID, parseErr := uuid.Parse(id)
				if parseErr != nil {
					return nil, fmt.Errorf("decode library deletion blocker identity: %w", parseErr)
				}
				blockers = append(blockers, LibraryDeletionBlocker{PositionID: positionID, Code: "publication_blocked", Message: "publication cannot be safely deleted"})
			}
			return witnesses, nil
		})
	if err != nil {
		return nil, fmt.Errorf("capture library deletion preview: %w", err)
	}
	confirmationDigest, err := libraryDeletionConfirmationDigest(preview.ScopeDigest, witnesses, uuid.NewString())
	if err != nil {
		return nil, err
	}
	artistReleases := make([]LibraryDeletionArtistRelease, 0, len(preview.ArtistReleases))
	for _, release := range preview.ArtistReleases {
		artistReleases = append(artistReleases, LibraryDeletionArtistRelease{Title: release.Title})
	}
	coartistWarnings := make([]LibraryDeletionCoartistWarning, 0, len(preview.CoartistWarnings))
	for _, warning := range preview.CoartistWarnings {
		coartistWarnings = append(coartistWarnings, LibraryDeletionCoartistWarning{
			ReleaseTitle: warning.ReleaseTitle, ArtistNames: slices.Clone(warning.ArtistNames),
		})
	}
	result := &LibraryDeletionPreview{
		Kind: kind, ReleaseID: releaseID, Title: preview.Title,
		ArtistReleases: artistReleases, CoartistWarnings: coartistWarnings,
		PublicationIDs: slices.Clone(preview.PositionIDs),
		RecordingIDs:   slices.Clone(preview.RecordingIDs), RecordingCount: preview.RecordingCount,
		OutputFacts: facts, Blockers: blockers, ConfirmationDigest: confirmationDigest,
		persistencePreview: preview, witnesses: witnesses, expiresAt: time.Now().Add(libraryDeletionPreviewLifetime),
	}
	service.cachePreview(*result)
	return result, nil
}

// Confirm admits exactly the preview capability supplied by the service and
// requires the caller to repeat its digest explicitly.
func (service *LibraryDeletionService) Confirm(ctx context.Context, confirmationDigest string, client persistence.RiverInserter, options *river.InsertOpts) (*persistence.Operation, error) {
	if err := service.validateDependencies(ctx); err != nil {
		return nil, err
	}
	operationID, err := persistence.LibraryDeletionOperationID(confirmationDigest)
	if err != nil {
		return nil, fmt.Errorf("confirm library deletion: %w", err)
	}
	// Confirmation never touches the filesystem. Admission rechecks the
	// confirmed scope under the release/position locks; only another use of
	// this same confirmation needs to wait for the in-memory capability.
	unlock, err := service.acquireDelivery(ctx, operationID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	existing, err := service.repository.FindLibraryDeletionConfirmation(ctx, operationID, confirmationDigest)
	if err != nil {
		return nil, fmt.Errorf("resolve library deletion confirmation: %w", err)
	}
	if existing != nil {
		service.removePreview(confirmationDigest)
		return existing, nil
	}
	preview, ok := service.previewForConfirmation(confirmationDigest)
	if !ok || !preview.expiresAt.After(time.Now()) || len(preview.Blockers) != 0 || len(preview.witnesses) != len(preview.persistencePreview.Publications) {
		return nil, fmt.Errorf("confirm library deletion: %w", ErrLibraryDeletionConfirmationUnavailable)
	}
	operation, err := service.repository.AdmitLibraryDeletionOperation(ctx, operationID, confirmationDigest, preview.expiresAt,
		preview.persistencePreview, preview.witnesses, client, options)
	if err != nil {
		return nil, err
	}
	service.removePreview(confirmationDigest)
	return operation, nil
}

// ExecuteDelivery executes one actual River delivery. Interrupted, completed,
// stale, or already-owned deliveries never enter the filesystem callback.
func (service *LibraryDeletionService) ExecuteDelivery(ctx context.Context, operationID uuid.UUID, riverJobID int64, riverAttempt int) error {
	if err := service.validateDependencies(ctx); err != nil {
		return err
	}
	if operationID == uuid.Nil || riverJobID <= 0 || riverAttempt <= 0 {
		return errors.New("library deletion delivery identity is invalid")
	}
	unlock, err := service.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Shared}})
	if err != nil {
		return err
	}
	defer unlock()
	releaseDelivery, err := service.acquireDelivery(ctx, operationID)
	if err != nil {
		return err
	}
	defer releaseDelivery()
	operation, err := service.repository.GetOperation(ctx, operationID)
	if err != nil {
		return fmt.Errorf("read library deletion operation: %w", err)
	}
	if operation == nil || operation.Kind != persistence.LibraryDeletionOperationKind || operation.RiverJobID == nil || *operation.RiverJobID != riverJobID {
		return nil
	}
	if operation.State == "succeeded" || operation.State == "dismissed" || operation.State == "failed" {
		return nil
	}
	guard := persistence.LibraryDeletionDeliveryGuard{
		OperationID: operationID, ApplicationAttempt: operation.Attempt, RiverJobID: riverJobID,
		RiverAttempt: riverAttempt, ClaimUUID: uuid.New(), BootUUID: service.bootUUID, DeliveryToken: uuid.NewString(),
	}
	outcome, err := service.repository.ClaimLibraryDeletionDelivery(ctx, guard)
	if err != nil {
		return fmt.Errorf("claim library deletion delivery: %w", err)
	}
	if outcome != persistence.LibraryDeletionDeliveryAcquired {
		switch outcome {
		case persistence.LibraryDeletionDeliveryRecoveryRequired, persistence.LibraryDeletionDeliveryInterrupted:
			return filedecision.WithKind(fmt.Errorf("library deletion delivery requires explicit recovery"), filedecision.RecoveryRequired)
		case persistence.LibraryDeletionDeliveryAlreadyOwned:
			return filedecision.WithKind(errors.New("library deletion delivery is already owned"), filedecision.Wait)
		case persistence.LibraryDeletionDeliveryAlreadyTerminal, persistence.LibraryDeletionDeliveryStale:
			return nil
		case persistence.LibraryDeletionDeliveryBlocked:
			return errors.New("library deletion delivery was blocked without a durable recovery outcome")
		default:
			return fmt.Errorf("library deletion delivery returned unknown claim outcome %q", outcome)
		}
	}
	operation, err = service.repository.GetOperation(ctx, operationID)
	if err != nil {
		return service.fail(ctx, guard, fmt.Errorf("read claimed library deletion snapshot: %w", err))
	}
	var snapshot persistence.LibraryDeletionOperationSnapshot
	if operation == nil || json.Unmarshal(operation.InputSnapshot, &snapshot) != nil {
		return service.fail(ctx, guard, errors.New("claimed deletion snapshot is unavailable"))
	}
	resources := make([]publication.ResourceLock, 0, len(snapshot.Scope.PublicationIDs))
	for _, position := range snapshot.Scope.PublicationIDs {
		resources = append(resources, publicationWriterResources(uuid.Nil, position, "")...)
	}
	witnesses := make(map[uuid.UUID]persistence.LibraryDeletionPublicationWitness, len(snapshot.ResidualPublicationIDs))
	for _, raw := range snapshot.OwnershipWitnesses {
		witness, err := persistence.DecodeLibraryDeletionPublicationWitness(raw)
		if err != nil {
			return service.fail(ctx, guard, err)
		}
		if !slices.Contains(snapshot.ResidualPublicationIDs, witness.PositionID) {
			continue
		}
		keys, err := registeredPublicationWriterResources(ctx, service.repository, witness.Epoch, witness.PositionID, witness.Generation, witness.RelativePath)
		if err != nil {
			return service.fail(ctx, guard, err)
		}
		witnesses[witness.PositionID] = witness
		resources = append(resources, keys...)
	}
	unlockWriters, err := service.coordinator.Acquire(ctx, resources)
	if err != nil {
		return service.fail(ctx, guard, err)
	}
	defer unlockWriters()
	for _, positionID := range slices.Clone(snapshot.ResidualPublicationIDs) {
		var observedRemoval bool
		settled, settleErr := service.repository.SettleLibraryDeletionPublication(ctx, guard, positionID,
			func(callbackCtx context.Context, raw json.RawMessage) error {
				witness, err := persistence.DecodeLibraryDeletionPublicationWitness(raw)
				if err != nil {
					return fmt.Errorf("decode frozen output authority: %w", err)
				}
				expected, ok := witnesses[positionID]
				if !ok || witness.PositionID != expected.PositionID || witness.Epoch != expected.Epoch ||
					witness.Generation != expected.Generation || witness.RelativePath != expected.RelativePath {
					return filedecision.WithKind(persistence.ErrLibraryDeletionConflict, filedecision.RefusedBeforeMutation)
				}
				removeErr := removeRegisteredOutput(callbackCtx, service.opener, witness.OutputRoot, witness.RelativePath, witness.NativePath, *witness.FileSize, *witness.ModifiedAt)
				observedRemoval = removeErr == nil
				return removeErr
			})
		if settleErr != nil {
			switch {
			case observedRemoval:
				settleErr = filedecision.WithKind(settleErr, filedecision.RecoveryRequired)
			case errors.Is(settleErr, persistence.ErrOrdinaryPublicationInstallPending), errors.Is(settleErr, persistence.ErrPreparedPublicationInstallPending):
				// Deletion cannot own an installation permit. This conflict
				// is checked before invoking removal for this item.
				settleErr = filedecision.WithKind(settleErr, filedecision.Wait)
			case errors.Is(settleErr, persistence.ErrLibraryDeletionConflict):
				settleErr = filedecision.WithKind(settleErr, filedecision.RefusedBeforeMutation)
			}
			return service.fail(ctx, guard, settleErr)
		}
		if !settled {
			err := errors.New("library deletion delivery no longer owns publication settlement")
			if observedRemoval {
				err = filedecision.WithKind(err, filedecision.RecoveryRequired)
			}
			return service.fail(ctx, guard, err)
		}
	}
	finalized, err := service.repository.FinalizeLibraryDeletion(ctx, guard)
	if err != nil {
		return service.fail(ctx, guard, err)
	}
	if !finalized {
		return service.fail(ctx, guard, errors.New("library deletion delivery could not finalize its frozen scope"))
	}
	return nil
}

func (service *LibraryDeletionService) Retry(ctx context.Context, operationID uuid.UUID, client persistence.RiverInserter) (*persistence.Operation, error) {
	if err := service.validateDependencies(ctx); err != nil {
		return nil, err
	}
	unlock, err := service.coordinator.Acquire(ctx, []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Shared}})
	if err != nil {
		return nil, err
	}
	defer unlock()
	releaseDelivery, err := service.acquireDelivery(ctx, operationID)
	if err != nil {
		return nil, err
	}
	defer releaseDelivery()
	return service.repository.RetryLibraryDeletionOperationAndEnqueue(ctx, operationID, client)
}

// DeliveryFailureWasRecorded reports whether ExecuteDelivery has already
// transitioned this exact River delivery to the durable explicit-recovery
// state. Workers use it to ACK handled failures without asking River to retry.
func (service *LibraryDeletionService) DeliveryFailureWasRecorded(ctx context.Context, operationID uuid.UUID, riverJobID int64) (bool, error) {
	if err := service.validateDependencies(ctx); err != nil {
		return false, err
	}
	if operationID == uuid.Nil || riverJobID < 1 {
		return false, errors.New("library deletion delivery identity is invalid")
	}
	operation, err := service.repository.GetOperation(ctx, operationID)
	if err != nil {
		return false, fmt.Errorf("read failed library deletion delivery: %w", err)
	}
	return operation != nil && operation.Kind == persistence.LibraryDeletionOperationKind &&
		operation.State == "failed" && operation.Stage == "deletion_recovery_required" &&
		operation.SafeError != nil && strings.TrimSpace(*operation.SafeError) != "" &&
		operation.RiverJobID != nil && *operation.RiverJobID == riverJobID, nil
}

func (service *LibraryDeletionService) fail(ctx context.Context, guard persistence.LibraryDeletionDeliveryGuard, cause error) error {
	safe := libraryDeletionFailureMessage
	facts := deliverydiagnostic.Facts{
		Reason: "reason_unknown", Stage: deliverydiagnostic.StageCleaningUp,
		Action: deliverydiagnostic.ActionCleanup, Role: deliverydiagnostic.RoleInstalledOutput,
		Impact: deliverydiagnostic.ImpactFailed, OSCode: deliverydiagnostic.OSCodeOf(cause),
		SQLState: deliverydiagnostic.SQLStateOf(cause), DatabaseAction: deliverydiagnostic.DatabaseActionOf(cause),
	}
	switch {
	case errors.Is(cause, persistence.ErrOrdinaryPublicationInstallPending), errors.Is(cause, persistence.ErrPreparedPublicationInstallPending):
		safe = "A publication installation must be resolved before deletion can continue. No conflicting file was removed."
		facts.Reason = "resource_busy"
	case errors.Is(cause, persistence.ErrRegisteredOutputChanged), errors.Is(cause, persistence.ErrLibraryDeletionConflict):
		safe = "The confirmed deletion scope or file changed. No conflicting file was removed."
		facts.Reason, facts.NextStep = "inputs_changed", deliverydiagnostic.NextCheckInputs
	case errors.Is(cause, persistence.ErrRegisteredOutputPathChanged):
		safe = "The confirmed output path changed. Deletion did not continue."
		facts.Reason, facts.NextStep = "inputs_changed", deliverydiagnostic.NextCheckInputs
	case errors.Is(cause, context.DeadlineExceeded):
		safe = "Library deletion timed out. Retry explicitly to verify and continue the confirmed scope."
		facts.Reason = "deadline_exceeded"
	case errors.Is(cause, context.Canceled):
		safe = "Library deletion was cancelled. Retry explicitly to verify and continue the confirmed scope."
		facts.Reason = "cancelled"
	case errors.Is(cause, os.ErrPermission):
		facts.Reason, facts.NextStep = deliverydiagnostic.ReasonPermissionDenied, deliverydiagnostic.NextCheckPermissions
	case deliverydiagnostic.IsContentionSQLState(facts.SQLState):
		facts.Reason = "database_contention"
	case facts.SQLState != "":
		facts.Reason = "database_error"
	case facts.OSCode != 0:
		facts.Reason = "filesystem_error"
	}
	settlementCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	failed, err := service.repository.FailLibraryDeletionDelivery(settlementCtx, guard, safe, facts)
	if err != nil {
		return deliverydiagnostic.WithCleanup(fmt.Errorf("library deletion failed: %w", cause), fmt.Errorf("record deletion failure: %w", err))
	}
	if failed {
		if _, tracked := deliverydiagnostic.ExecutionStampFromContext(settlementCtx); tracked {
			deliverydiagnostic.ReportCommittedFailure(ctx, facts)
		} else {
			deliverydiagnostic.ReportFailure(ctx, facts)
		}
	}
	return fmt.Errorf("library deletion failed: %w", cause)
}

func (service *LibraryDeletionService) validateDependencies(ctx context.Context) error {
	if service == nil || service.repository == nil || service.coordinator == nil || service.bootUUID == uuid.Nil || service.opener == nil {
		return errors.New("library deletion service dependencies are unavailable")
	}
	if ctx == nil {
		return errors.New("library deletion context is required")
	}
	return nil
}

// A rescued delivery can observe new River state while the old native callback
// is still returning after losing its database connection. Within this process,
// neither rescue nor explicit retry may settle that owner before it has stopped.
func (service *LibraryDeletionService) acquireDelivery(ctx context.Context, operationID uuid.UUID) (func(), error) {
	return service.coordinator.Acquire(ctx, []publication.ResourceLock{{
		Key: "library-deletion-delivery:" + operationID.String(), Mode: publication.Exclusive,
	}})
}

func (service *LibraryDeletionService) cachePreview(preview LibraryDeletionPreview) {
	service.previewsMu.Lock()
	defer service.previewsMu.Unlock()
	now := time.Now()
	for digest, cached := range service.previews {
		if !cached.expires.After(now) {
			delete(service.previews, digest)
		}
	}
	if len(service.previews) >= libraryDeletionPreviewCacheLimit {
		var oldestDigest string
		var oldestExpiry time.Time
		for digest, cached := range service.previews {
			if oldestDigest == "" || cached.expires.Before(oldestExpiry) {
				oldestDigest, oldestExpiry = digest, cached.expires
			}
		}
		delete(service.previews, oldestDigest)
	}
	service.previews[preview.ConfirmationDigest] = cachedLibraryDeletionPreview{preview: preview, expires: preview.expiresAt}
}

func (service *LibraryDeletionService) previewForConfirmation(digest string) (LibraryDeletionPreview, bool) {
	if digest == "" {
		return LibraryDeletionPreview{}, false
	}
	service.previewsMu.Lock()
	defer service.previewsMu.Unlock()
	cached, ok := service.previews[digest]
	if !ok || !cached.expires.After(time.Now()) {
		return LibraryDeletionPreview{}, false
	}
	return cached.preview, true
}

func (service *LibraryDeletionService) removePreview(digest string) {
	service.previewsMu.Lock()
	delete(service.previews, digest)
	service.previewsMu.Unlock()
}

func libraryDeletionConfirmationDigest(scopeDigest string, witnesses []json.RawMessage, nonce string) (string, error) {
	input, err := json.Marshal(struct {
		ScopeDigest string            `json:"scope_digest"`
		Witnesses   []json.RawMessage `json:"witnesses"`
		Nonce       string            `json:"nonce"`
	}{scopeDigest, witnesses, nonce})
	if err != nil {
		return "", fmt.Errorf("encode library deletion confirmation: %w", err)
	}
	digest := sha256.Sum256(input)
	return hex.EncodeToString(digest[:]), nil
}
