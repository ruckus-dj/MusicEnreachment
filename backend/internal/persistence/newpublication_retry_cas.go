package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type publicationRetryJob struct {
	ID          int64
	Kind        string
	Queue       string
	State       string
	Attempt     int
	AttemptedAt *time.Time
	ArgsMatch   bool
}

func readPublicationRetryJob(ctx context.Context, tx bun.Tx, id uuid.UUID, jobID int64) (publicationRetryJob, error) {
	job := publicationRetryJob{ID: jobID}
	err := tx.NewRaw(`SELECT kind,queue,state,attempt,attempted_at,args=jsonb_build_object('operation_id',?::text) AS args_match
		FROM river_job WHERE id=?`, id, jobID).Scan(ctx, &job)
	if errors.Is(err, sql.ErrNoRows) {
		job.State = "missing"
		return job, nil
	}
	return job, err
}

const publicationRetryJobIdentity = `id=? AND kind=? AND queue=? AND state=?::river_job_state
	AND attempt=? AND attempted_at IS NOT DISTINCT FROM ?::timestamptz AND args=jsonb_build_object('operation_id',?::text)`

func (job publicationRetryJob) identity(operationID uuid.UUID) []any {
	return []any{job.ID, job.Kind, job.Queue, job.State, job.Attempt, job.AttemptedAt, operationID}
}

func (job publicationRetryJob) terminal() bool {
	return job.State == "completed" || job.State == "cancelled" || job.State == "discarded"
}

// River's retry API changes a job by ID alone. Rearm the exact terminal
// execution instead; the scheduling and attempt-budget changes mirror River.
func (job publicationRetryJob) rearm(ctx context.Context, tx bun.Tx, operationID uuid.UUID) error {
	if !job.terminal() || !job.ArgsMatch {
		return ErrPublicationAdmissionConflict
	}
	res, err := tx.ExecContext(ctx, `UPDATE river_job SET state='available',finalized_at=NULL,scheduled_at=now(),
		max_attempts=CASE WHEN attempt=max_attempts THEN max_attempts+1 ELSE max_attempts END
		WHERE `+publicationRetryJobIdentity, job.identity(operationID)...)
	return publicationRetryWrite(res, err, 1, "rearm terminal publication River job")
}

type publicationRetryClaim struct {
	PublicationExecutionClaim
	RetrySnapshot string
}

func readPublicationRetryClaim(ctx context.Context, tx bun.Tx, id uuid.UUID) (publicationRetryClaim, error) {
	var claim publicationRetryClaim
	err := tx.NewRaw(`SELECT c.*,to_jsonb(c)::text AS retry_snapshot
		FROM publication_execution_claim c WHERE operation_id=?`, id).Scan(ctx, &claim)
	if errors.Is(err, sql.ErrNoRows) {
		return claim, nil
	}
	return claim, err
}

func (claim publicationRetryClaim) delete(ctx context.Context, tx bun.Tx) error {
	if claim.RetrySnapshot == "" {
		return nil
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM publication_execution_claim c
		WHERE operation_id=? AND application_attempt=? AND state='quiescent' AND to_jsonb(c)=?::jsonb`,
		claim.OperationID, claim.ApplicationAttempt, claim.RetrySnapshot)
	return publicationRetryWrite(res, err, 1, "clear exact quiescent publication claim")
}

type publicationRetryHold struct {
	PublicationSourceHold
	RetrySnapshot string
}

func readPublicationRetryHold(ctx context.Context, tx bun.Tx, id uuid.UUID) (*publicationRetryHold, error) {
	hold := new(publicationRetryHold)
	err := tx.NewRaw(`SELECT h.operation_id,h.application_attempt,h.river_job_id,h.epoch,h.hold_uuid,
		h.source_root_id,h.source_location_id,h.work_id,h.media_variant_id,h.configured_path,h.inventory_path,
		h.relative_path,h.size_bytes,h.mtime,h.receipt_track_source_id,h.receipt_track_id,to_jsonb(h)::text AS retry_snapshot
		FROM publication_source_hold h WHERE operation_id=?`, id).Scan(ctx, hold)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return hold, err
}

func (hold *publicationRetryHold) delete(ctx context.Context, tx bun.Tx) error {
	if hold == nil {
		return nil
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM publication_source_hold h
		WHERE operation_id=? AND hold_uuid=? AND to_jsonb(h)=?::jsonb`+holdReleaseWakeSQL,
		hold.OperationID, hold.HoldUUID, hold.RetrySnapshot)
	return publicationRetryWrite(res, err, 1, "release exact previous publication source hold")
}

func (hold *publicationRetryHold) transfer(ctx context.Context, tx bun.Tx, operation *Operation) error {
	if hold == nil {
		return nil
	}
	hold.ApplicationAttempt = operation.Attempt
	hold.RiverJobID = *operation.RiverJobID
	res, err := tx.NewInsert().Model(&hold.PublicationSourceHold).On("CONFLICT DO NOTHING").Exec(ctx)
	return publicationRetryWrite(res, err, 1, "transfer publication source hold")
}

type publicationRetrySnapshot struct {
	*TrackPublicationAttempt
	RetrySnapshot    string
	OrdinarySnapshot string
	PreparedSnapshot string
	outputRoot       string
	predecessor      *TrackPublication
}

func readPublicationRetrySnapshot(ctx context.Context, tx bun.Tx, id uuid.UUID) (*publicationRetrySnapshot, error) {
	snapshot := &publicationRetrySnapshot{TrackPublicationAttempt: new(TrackPublicationAttempt)}
	err := tx.NewRaw(`SELECT a.*,to_jsonb(a)::text AS retry_snapshot,
		COALESCE(to_jsonb(ordinary)::text,'') AS ordinary_snapshot,
		COALESCE(to_jsonb(prepared)::text,'') AS prepared_snapshot
		FROM track_publication_attempt a
		LEFT JOIN publication_ordinary_install_permit ordinary ON ordinary.operation_id=a.operation_id
		LEFT JOIN publication_prepared_install_permit prepared ON prepared.operation_id=a.operation_id
		WHERE a.operation_id=?`, id).Scan(ctx, snapshot)
	return snapshot, err
}

func publicationRetryWrite(result sql.Result, err error, want int64, action string) error {
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	if rows != want {
		return fmt.Errorf("%s: %w", action, ErrPublicationAdmissionConflict)
	}
	return nil
}

// Preserve the full frozen attempt evidence as part of the retry decision.
// The final operation write repeats the predicate after any queue/permit
// changes made by this transaction.
func (snapshot *publicationRetrySnapshot) queue(ctx context.Context, tx bun.Tx) error {
	if snapshot.Phase == "queued" {
		return nil
	}
	err := tx.NewRaw(`UPDATE track_publication_attempt a SET phase='queued'
		WHERE operation_id=? AND to_jsonb(a)=?::jsonb RETURNING to_jsonb(a)::text`,
		snapshot.OperationID, snapshot.RetrySnapshot).Scan(ctx, &snapshot.RetrySnapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("queue exact publication attempt: %w", ErrPublicationAdmissionConflict)
	}
	return err
}

func (snapshot *publicationRetrySnapshot) updateOperation(ctx context.Context, tx bun.Tx, previous Operation, operation *Operation,
	job publicationRetryJob, claim publicationRetryClaim, hold *publicationRetryHold, columns ...string,
) error {
	opID := previous.ID
	write := tx.NewUpdate().Model(operation).Column(columns...).WherePK().
		Where("operation.kind=? AND operation.state='failed' AND operation.stage=? AND operation.attempt=? AND operation.river_job_id=? AND operation.updated_at=?",
			previous.Kind, previous.Stage, previous.Attempt, job.ID, previous.UpdatedAt).
		Where(`EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.operation_id=? AND to_jsonb(a)=?::jsonb)
			AND EXISTS (SELECT 1 FROM publication_namespace_state WHERE singleton AND output_epoch=?)
			AND EXISTS (SELECT 1 FROM release_track WHERE id=?)
			AND (SELECT generation FROM track_publication WHERE position_id=?) IS NOT DISTINCT FROM ?::uuid`,
			opID, snapshot.RetrySnapshot, snapshot.Epoch, snapshot.PositionID, snapshot.PositionID, snapshot.ExpectedGeneration).
		Where(`COALESCE((SELECT to_jsonb(p)::text FROM publication_ordinary_install_permit p WHERE operation_id=?),'')=?
			AND COALESCE((SELECT to_jsonb(p)::text FROM publication_prepared_install_permit p WHERE operation_id=?),'')=?`,
			opID, snapshot.OrdinarySnapshot, opID, snapshot.PreparedSnapshot).
		Where(`COALESCE((SELECT to_jsonb(c)::text FROM publication_execution_claim c WHERE operation_id=?),'')=?`, opID, claim.RetrySnapshot)
	if hold == nil {
		write.Where(`NOT EXISTS (SELECT 1 FROM publication_source_hold WHERE operation_id=?)`, opID)
	} else {
		write.Where(`EXISTS (SELECT 1 FROM publication_source_hold h WHERE operation_id=? AND to_jsonb(h)=?::jsonb)`, opID, hold.RetrySnapshot)
	}
	if job.State == "missing" {
		write.Where(`NOT EXISTS (SELECT 1 FROM river_job WHERE id=?)`, job.ID)
	} else {
		write.Where(`EXISTS (SELECT 1 FROM river_job WHERE `+publicationRetryJobIdentity+`)`, job.identity(opID)...)
	}
	if snapshot.outputRoot != "" {
		write.Where(`EXISTS (SELECT 1 FROM app_setting WHERE setting_name='output_directory' AND setting_value=?)`, snapshot.outputRoot)
	}
	if old := snapshot.predecessor; old != nil {
		write.Where(`EXISTS (SELECT 1 FROM track_publication WHERE position_id=? AND epoch=? AND generation=? AND relative_path=? AND ownership=?::jsonb)`,
			old.PositionID, old.Epoch, old.Generation, old.RelativePath, string(old.Ownership))
	}
	result, err := execOperationUpdate(ctx, tx, write)
	return publicationRetryWrite(result, err, 1, "update exact failed publication operation")
}
