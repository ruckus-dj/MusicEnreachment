package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/uptrace/bun"
)

const (
	SourceAnalysisArtifactAcquiring       = "acquiring"
	SourceAnalysisArtifactReady           = "ready"
	SourceAnalysisArtifactCleanupEligible = "cleanup_eligible"
	SourceAnalysisArtifactCleanupFailed   = "cleanup_failed"
)

// SourceAnalysisArtifactFence identifies the running delivery that owns an
// artifact acquisition. JobID is the River job id, not an application UUID.
type SourceAnalysisArtifactFence struct {
	WorkID           uuid.UUID
	OperationID      uuid.UUID
	OperationAttempt int
	JobID            int64
}

// SourceAnalysisArtifact is the database ownership record for one staged copy.
// RelativeOutputPath is always relative to the configured work directory.
type SourceAnalysisArtifact struct {
	bun.BaseModel `bun:"table:source_analysis_artifact"`

	ID                    uuid.UUID                   `bun:"id,pk,type:uuid"`
	WorkID                uuid.UUID                   `bun:"work_id,type:uuid"`
	RelativeOutputPath    string                      `bun:"relative_output_path"`
	SourceSizeBytes       int64                       `bun:"source_size_bytes"`
	SourceMtime           time.Time                   `bun:"source_mtime"`
	OwnerOperationID      uuid.UUID                   `bun:"owner_operation_id,type:uuid"`
	OwnerOperationAttempt int                         `bun:"owner_operation_attempt"`
	OwnerJobID            int64                       `bun:"owner_job_id"`
	State                 string                      `bun:"state"`
	RequestedSteps        []string                    `bun:"requested_steps,array"`
	RequestedStepsKnown   bool                        `bun:"requested_steps_known"`
	FileWitness           *sourcefs.StagedFileWitness `bun:"file_witness,type:jsonb,nullzero"`
	CleanupError          *string                     `bun:"cleanup_error,nullzero"`
	CleanupAt             *time.Time                  `bun:"cleanup_at,nullzero"`
	CreatedAt             time.Time                   `bun:"created_at,nullzero"`
	UpdatedAt             time.Time                   `bun:"updated_at,nullzero"`
	CleanupWorkDirectory  string                      `bun:"-"`
}

// RecordFileWitness binds a file created exclusively by this delivery to its
// acquisition before any copying begins. No subsequent attempt may replace it.
func (repository *SourceAnalysisArtifactRepository) RecordFileWitness(ctx context.Context, artifactID uuid.UUID, fence SourceAnalysisArtifactFence, witness sourcefs.StagedFileWitness) error {
	if artifactID == uuid.Nil || !validSourceAnalysisArtifactFence(fence) || !witness.Valid() {
		return fmt.Errorf("record staged file witness: valid artifact, delivery, and identity are required")
	}
	raw, err := json.Marshal(witness)
	if err != nil {
		return err
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		work, _, _, operation, err := lockSourceAnalysisArtifactOwner(ctx, tx, fence)
		if err != nil {
			return err
		}
		if operation.State != "running" || operation.Attempt != fence.OperationAttempt ||
			operation.RiverJobID == nil || *operation.RiverJobID != fence.JobID {
			return ErrSourceAnalysisStale
		}
		result, err := tx.NewRaw(`UPDATE source_analysis_artifact SET file_witness=?::jsonb,updated_at=now()
			WHERE id=? AND work_id=? AND owner_operation_id=? AND owner_operation_attempt=? AND owner_job_id=?
			  AND state='acquiring' AND (file_witness IS NULL OR file_witness=?::jsonb)`,
			string(raw), artifactID, work.ID, fence.OperationID, fence.OperationAttempt, fence.JobID, string(raw)).Exec(ctx)
		if err != nil {
			return fmt.Errorf("record staged file witness: %w", err)
		}
		return requireOneRow(result, "record staged file witness")
	})
}

// SourceAnalysisArtifactRepository owns the database registry for staged
// source-analysis copies. Filesystem operations are intentionally outside it.
type SourceAnalysisArtifactRepository struct {
	db bun.IDB
}

func NewSourceAnalysisArtifactRepository(db *bun.DB) *SourceAnalysisArtifactRepository {
	return &SourceAnalysisArtifactRepository{db: db}
}

// Acquire records exclusive database ownership for the canonical staged path.
// It has no filesystem side effects; callers create the path only after this
// transaction succeeds.
func (repository *SourceAnalysisArtifactRepository) Acquire(ctx context.Context, artifactID uuid.UUID, fence SourceAnalysisArtifactFence) (*SourceAnalysisArtifact, error) {
	if artifactID == uuid.Nil || !validSourceAnalysisArtifactFence(fence) {
		return nil, fmt.Errorf("acquire source analysis artifact: valid artifact and delivery fence are required")
	}
	var artifact *SourceAnalysisArtifact
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		work, root, location, operation, err := lockSourceAnalysisArtifactOwner(ctx, tx, fence)
		if err != nil {
			return fmt.Errorf("acquire source analysis artifact: %w", err)
		}
		if !sourceAnalysisArtifactOwnerCurrent(work, root, location) ||
			work.SourceRootID != root.ID || work.LocationID != location.ID || work.ConfiguredPath != root.ConfiguredPath || work.InventoryPath != *root.InventoryPath ||
			location.SourceRootID != root.ID {
			return fmt.Errorf("acquire source analysis artifact: %w", ErrSourceAnalysisStale)
		}
		if operation.Kind != analysisSourceOperationKind || operation.State != "running" || operation.Attempt != fence.OperationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != fence.JobID || operation.SourceAnalysisMode == "" {
			return fmt.Errorf("acquire source analysis artifact: delivery is not current and running")
		}
		if err := verifySourceAnalysisArtifactExecution(ctx, tx, fence); err != nil {
			return err
		}
		execution, err := getSourceAnalysisWorkExecution(ctx, tx, fence)
		if err != nil {
			return fmt.Errorf("acquire source analysis artifact: %w", err)
		}
		if execution.ProcessingMode != "staged" {
			return fmt.Errorf("acquire source analysis artifact: execution was not started in staged mode")
		}

		artifact = new(SourceAnalysisArtifact)
		readErr := tx.NewRaw(`SELECT * FROM source_analysis_artifact WHERE id=? FOR UPDATE`, artifactID).Scan(ctx, artifact)
		if readErr == nil {
			if artifact.WorkID != work.ID || !sourcefs.MatchesStagedArtifactPath(artifact.RelativeOutputPath, root.ID, work.ID, artifactID, work.RelativePath) ||
				artifact.SourceSizeBytes != work.SizeBytes || !sourceAnalysisMtime(artifact.SourceMtime).Equal(sourceAnalysisMtime(work.Mtime)) ||
				!artifactOwnedByFence(artifact, fence) || (artifact.State != SourceAnalysisArtifactAcquiring && artifact.State != SourceAnalysisArtifactReady) {
				return fmt.Errorf("acquire source analysis artifact: artifact identity is already owned or incompatible")
			}
			return bindAcquiredArtifact(ctx, tx, work, artifact, operation, fence)
		}
		if readErr != sql.ErrNoRows {
			return fmt.Errorf("acquire source analysis artifact: read existing artifact: %w", readErr)
		}

		artifact = &SourceAnalysisArtifact{
			ID: artifactID, WorkID: work.ID,
			RelativeOutputPath: sourcefs.StagedArtifactPath(root.ID, work.ID, artifactID, work.RelativePath),
			SourceSizeBytes:    work.SizeBytes, SourceMtime: work.Mtime,
			OwnerOperationID: fence.OperationID, OwnerOperationAttempt: fence.OperationAttempt,
			OwnerJobID: fence.JobID, State: SourceAnalysisArtifactAcquiring,
			RequestedSteps: []string{}, RequestedStepsKnown: false,
		}
		if _, err := tx.NewInsert().Model(artifact).Exec(ctx); err != nil {
			return fmt.Errorf("acquire source analysis artifact: insert ownership record: %w", err)
		}
		return bindAcquiredArtifact(ctx, tx, work, artifact, operation, fence)
	})
	if err != nil {
		return nil, err
	}
	return artifact, nil
}

// MarkReady publishes the completed-copy state only for its exact current
// delivery. copiedBytes must equal the authoritative observed source size.
func (repository *SourceAnalysisArtifactRepository) MarkReady(ctx context.Context, artifactID uuid.UUID, fence SourceAnalysisArtifactFence, copiedBytes int64) (*SourceAnalysisArtifact, error) {
	if artifactID == uuid.Nil || !validSourceAnalysisArtifactFence(fence) {
		return nil, fmt.Errorf("mark source analysis artifact ready: valid artifact and delivery fence are required")
	}
	var artifact *SourceAnalysisArtifact
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		work, root, location, operation, err := lockSourceAnalysisArtifactOwner(ctx, tx, fence)
		if err != nil {
			return fmt.Errorf("mark source analysis artifact ready: %w", err)
		}
		if !sourceAnalysisArtifactOwnerCurrent(work, root, location) || operation.Kind != analysisSourceOperationKind || operation.State != "running" || operation.Attempt != fence.OperationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != fence.JobID || operation.SourceAnalysisMode == "" {
			return fmt.Errorf("mark source analysis artifact ready: delivery or source is stale")
		}
		if err := verifySourceAnalysisArtifactExecution(ctx, tx, fence); err != nil {
			return err
		}
		execution, err := getSourceAnalysisWorkExecution(ctx, tx, fence)
		if err != nil {
			return fmt.Errorf("mark source analysis artifact ready: %w", err)
		}
		if execution.ProcessingMode != "staged" {
			return fmt.Errorf("mark source analysis artifact ready: execution was not started in staged mode")
		}
		artifact = new(SourceAnalysisArtifact)
		if err := tx.NewRaw(`SELECT * FROM source_analysis_artifact WHERE id=? FOR UPDATE`, artifactID).Scan(ctx, artifact); err != nil {
			return fmt.Errorf("mark source analysis artifact ready: read artifact: %w", err)
		}
		if artifact.WorkID != work.ID || !artifactOwnedByFence(artifact, fence) ||
			!sourcefs.MatchesStagedArtifactPath(artifact.RelativeOutputPath, root.ID, work.ID, artifactID, work.RelativePath) ||
			artifact.SourceSizeBytes != work.SizeBytes || !sourceAnalysisMtime(artifact.SourceMtime).Equal(sourceAnalysisMtime(work.Mtime)) {
			return fmt.Errorf("mark source analysis artifact ready: artifact ownership or source identity mismatch")
		}
		if err := requireCurrentArtifactBinding(ctx, tx, artifactID, fence); err != nil {
			return fmt.Errorf("mark source analysis artifact ready: %w", err)
		}
		if copiedBytes != artifact.SourceSizeBytes {
			return fmt.Errorf("mark source analysis artifact ready: copied length %d does not match expected length %d", copiedBytes, artifact.SourceSizeBytes)
		}
		if artifact.State == SourceAnalysisArtifactReady {
			return nil
		}
		if artifact.State != SourceAnalysisArtifactAcquiring {
			return fmt.Errorf("mark source analysis artifact ready: artifact is not acquiring")
		}
		if _, err := tx.NewRaw(`UPDATE source_analysis_artifact SET state='ready', updated_at=now() WHERE id=? AND state='acquiring'`, artifactID).Exec(ctx); err != nil {
			return fmt.Errorf("mark source analysis artifact ready: update state: %w", err)
		}
		artifact.State = SourceAnalysisArtifactReady
		return nil
	})
	if err != nil {
		return nil, err
	}
	return artifact, nil
}

// ForgetUncreated forgets only the exact fence's acquiring row. It deliberately
// never accesses the filesystem; callers may use it only when no file was
// created.
func (repository *SourceAnalysisArtifactRepository) ForgetUncreated(ctx context.Context, artifactID uuid.UUID, fence SourceAnalysisArtifactFence) error {
	if artifactID == uuid.Nil || !validSourceAnalysisArtifactFence(fence) {
		return fmt.Errorf("forget uncreated source analysis artifact: valid artifact and delivery fence are required")
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		work, _, _, _, err := lockSourceAnalysisArtifactOwner(ctx, tx, fence)
		if err != nil {
			return fmt.Errorf("forget uncreated source analysis artifact: %w", err)
		}
		artifact := new(SourceAnalysisArtifact)
		if err := tx.NewRaw(`SELECT * FROM source_analysis_artifact WHERE id=? FOR UPDATE`, artifactID).Scan(ctx, artifact); err != nil {
			return fmt.Errorf("forget uncreated source analysis artifact: read artifact: %w", err)
		}
		if artifact.WorkID != work.ID || !artifactOwnedByFence(artifact, fence) || artifact.State != SourceAnalysisArtifactAcquiring {
			return fmt.Errorf("forget uncreated source analysis artifact: artifact is not an acquiring row owned by this delivery")
		}
		if err := requireCurrentArtifactBinding(ctx, tx, artifactID, fence); err != nil {
			return fmt.Errorf("forget uncreated source analysis artifact: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM source_analysis_work_artifact_binding WHERE work_id=? AND artifact_id=? AND borrower_operation_id=? AND borrower_operation_attempt=? AND borrower_job_id=?`,
			work.ID, artifactID, fence.OperationID, fence.OperationAttempt, fence.JobID).Exec(ctx); err != nil {
			return fmt.Errorf("forget uncreated source analysis artifact: delete binding: %w", err)
		}
		if _, err := tx.NewRaw(`DELETE FROM source_analysis_artifact WHERE id=? AND state='acquiring' AND owner_operation_id=? AND owner_operation_attempt=? AND owner_job_id=?`,
			artifactID, fence.OperationID, fence.OperationAttempt, fence.JobID).Exec(ctx); err != nil {
			return fmt.Errorf("forget uncreated source analysis artifact: delete ownership record: %w", err)
		}
		return nil
	})
}

func validSourceAnalysisArtifactFence(fence SourceAnalysisArtifactFence) bool {
	return fence.WorkID != uuid.Nil && fence.OperationID != uuid.Nil && fence.OperationAttempt > 0 && fence.JobID > 0
}

// These joins keep list queries bounded while checking the same exact
// ownership paths as MatchesStagedArtifactPath. Both queries alias the rows
// as artifact and work.
const stagedArtifactPathJoins = `
	CROSS JOIN LATERAL (
		SELECT 'analysis/staging/' || work.source_root_id::text || '/' || work.id::text || '/' || artifact.id::text AS stem,
			substring(work.relative_path COLLATE "C" FROM ?) AS suffix
	) AS staged_path`

const stagedArtifactPathPredicate = `
	(artifact.relative_output_path = staged_path.stem || CASE
		WHEN octet_length(staged_path.suffix) <= ? THEN staged_path.suffix
		ELSE ''
	END)`

func artifactOwnedByFence(artifact *SourceAnalysisArtifact, fence SourceAnalysisArtifactFence) bool {
	return artifact.OwnerOperationID == fence.OperationID && artifact.OwnerOperationAttempt == fence.OperationAttempt && artifact.OwnerJobID == fence.JobID
}

func sourceAnalysisArtifactOwnerCurrent(work *SourceAnalysisWork, root *SourceRoot, location *SourceLocation) bool {
	return work.InvalidatedAt == nil && !root.Stale() && root.InventoryPath != nil && *root.InventoryPath == root.ConfiguredPath &&
		work.SourceRootID == root.ID && work.ConfiguredPath == root.ConfiguredPath && work.InventoryPath == *root.InventoryPath && work.CurrentLocationID != nil && *work.CurrentLocationID == work.LocationID && *work.CurrentLocationID == location.ID &&
		location.SourceRootID == root.ID && location.RelativePath == work.RelativePath && location.SizeBytes == work.SizeBytes &&
		sourceAnalysisMtime(location.Mtime).Equal(sourceAnalysisMtime(work.Mtime))
}

// Lock order is root, location, work, operation, artifact. The initial work
// lookup is intentionally unlocked and is revalidated after acquiring locks.
func lockSourceAnalysisArtifactOwner(ctx context.Context, tx bun.Tx, fence SourceAnalysisArtifactFence) (*SourceAnalysisWork, *SourceRoot, *SourceLocation, *Operation, error) {
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("lock output admission gate: %w", err)
	}
	initial := new(SourceAnalysisWork)
	if err := tx.NewSelect().Model(initial).Column("source_root_id", "current_location_id").Where("id=?", fence.WorkID).Where("current_location_id IS NOT NULL AND current_location_id=location_id AND invalidated_at IS NULL").Scan(ctx); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read work identity: %w", err)
	}
	root := new(SourceRoot)
	if err := tx.NewRaw(`SELECT * FROM source_root WHERE id=? FOR SHARE`, initial.SourceRootID).Scan(ctx, root); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("lock source root: %w", err)
	}
	location := new(SourceLocation)
	if err := tx.NewRaw(`SELECT * FROM source_location WHERE id=? AND source_root_id=? FOR UPDATE`, *initial.CurrentLocationID, root.ID).Scan(ctx, location); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("lock source location: %w", err)
	}
	work := new(SourceAnalysisWork)
	if err := tx.NewRaw(`SELECT * FROM source_analysis_work WHERE id=? AND source_root_id=? AND current_location_id=? AND current_location_id=location_id AND invalidated_at IS NULL FOR UPDATE`, fence.WorkID, root.ID, location.ID).Scan(ctx, work); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("lock source analysis work: %w", err)
	}
	operation := new(Operation)
	if err := tx.NewRaw(`SELECT * FROM operation WHERE id=? FOR UPDATE`, fence.OperationID).Scan(ctx, operation); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("lock operation: %w", err)
	}
	var held bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation_source_work_hold WHERE operation_id=? AND work_id=?)`, fence.OperationID, fence.WorkID).Scan(ctx, &held); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read work hold: %w", err)
	}
	if !held {
		return nil, nil, nil, nil, fmt.Errorf("delivery does not hold source analysis work")
	}
	return work, root, location, operation, nil
}

func verifySourceAnalysisArtifactExecution(ctx context.Context, tx bun.Tx, fence SourceAnalysisArtifactFence) error {
	var executing bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM source_analysis_step
		WHERE work_id=? AND execution_operation_id=? AND execution_operation_attempt=? AND execution_job_id=?
		  AND state IN ('queued','running')
	)`, fence.WorkID, fence.OperationID, fence.OperationAttempt, fence.JobID).Scan(ctx, &executing); err != nil {
		return fmt.Errorf("read source analysis execution fence: %w", err)
	}
	if !executing {
		return fmt.Errorf("source analysis delivery has no current work execution")
	}
	return nil
}
