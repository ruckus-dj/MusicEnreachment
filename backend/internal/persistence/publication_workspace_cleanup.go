package persistence

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
)

// PublicationWorkspaceCleanupPhase records durable intent before an unlink.
type PublicationWorkspaceCleanupPhase string

const (
	PublicationWorkspaceCleanupPhasePending       PublicationWorkspaceCleanupPhase = "pending"
	PublicationWorkspaceCleanupPhasePayloadUnlink PublicationWorkspaceCleanupPhase = "payload_unlink"
	PublicationWorkspaceCleanupPhaseMarkerUnlink  PublicationWorkspaceCleanupPhase = "marker_unlink"
)

// PublicationWorkspaceCleanupPayload is the measured payload retained at handoff.
type PublicationWorkspaceCleanupPayload struct {
	FileName string
	Stamp    fileversion.Stamp
	SHA256   string
}

// PublicationWorkspaceCleanupRow carries the facts for one registered path.
type PublicationWorkspaceCleanupRow struct {
	Workspace PublicationWorkspace
	Kind      PublicationWorkspaceKind
	Bootstrap PublicationWorkspaceBootstrap
	Phase     PublicationWorkspaceCleanupPhase
	Payload   *PublicationWorkspaceCleanupPayload
}

// PublicationWorkspaceCleanupJournal is valid only during the cleanup callback.
// Each change is committed before returning; the caller must prove the
// corresponding filesystem preconditions and stop on an ambiguous commit.
type PublicationWorkspaceCleanupJournal interface {
	Advance(ctx context.Context, from, to PublicationWorkspaceCleanupPhase) error
	// Retire requires verified absence of the entire registered directory.
	// An absent directory needs no further unlink intent, regardless of phase.
	Retire(ctx context.Context) error
}

// ListPublicationWorkspaceCleanupPage enumerates registrations, never observed
// directory names. Eligibility is checked independently under the session lock.
func (repository *SetupManagerRepository) ListPublicationWorkspaceCleanupPage(
	ctx context.Context, kind PublicationWorkspaceKind, after uuid.UUID, limit int,
) ([]PublicationWorkspace, error) {
	if kind != PublicationWorkspaceOrdinary && kind != PublicationWorkspacePrepared {
		return nil, errors.New("invalid publication workspace cleanup kind")
	}
	if limit < 1 || limit > 500 {
		return nil, errors.New("publication workspace cleanup page limit must be between 1 and 500")
	}
	var page []PublicationWorkspace
	if err := repository.db.NewRaw(`SELECT id,root_path,relative_path FROM publication_workspace
		WHERE kind=? AND id>? ORDER BY id LIMIT ?`, kind, after, limit).Scan(ctx, &page); err != nil {
		return nil, fmt.Errorf("list publication workspace cleanup page: %w", err)
	}
	return page, nil
}

// WithPublicationWorkspaceCleanup pins the shared reset gate and a nonblocking
// exclusive workspace lock across the callback without holding a transaction
// across native I/O. The bool reports whether the callback was invoked.
func (repository *SetupManagerRepository) WithPublicationWorkspaceCleanup(
	ctx context.Context, workspace PublicationWorkspace,
	callback func(context.Context, PublicationWorkspaceCleanupRow, PublicationWorkspaceCleanupJournal) error,
) (bool, error) {
	if workspace.ID == uuid.Nil || workspace.RootPath == "" || workspace.RelativePath == "" || callback == nil {
		return false, errors.New("publication workspace cleanup requires an exact registration and callback")
	}
	invoked := false
	err := repository.WithOutputAdmissionSession(ctx, func(session *OutputAdmissionSession) (resultErr error) {
		key := publicationWorkspaceCleanupLockKey(workspace.ID)
		var locked bool
		if err := session.conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
			// A cancelled reply can leave ownership of a session lock unknown.
			_ = session.conn.Raw(func(any) error { return driver.ErrBadConn })
			return fmt.Errorf("acquire publication workspace cleanup lock: %w", err)
		}
		if !locked {
			return nil
		}
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var unlocked bool
			err := session.conn.QueryRowContext(unlockCtx, `SELECT pg_advisory_unlock($1)`, key).Scan(&unlocked)
			if err != nil || !unlocked {
				_ = session.conn.Raw(func(any) error { return driver.ErrBadConn })
				if err == nil {
					err = errors.New("session lock was not held")
				}
				resultErr = errors.Join(resultErr, fmt.Errorf("release publication workspace cleanup lock: %w", err))
			}
		}()

		journal := publicationWorkspaceCleanupJournal{session: session, workspace: workspace}
		var row PublicationWorkspaceCleanupRow
		var eligible bool
		if err := session.RunInTx(ctx, func(tx *sql.Tx) error {
			var err error
			row, eligible, err = journal.readEligible(ctx, tx)
			return err
		}); err != nil || !eligible {
			return err
		}
		journal.phase = row.Phase
		invoked = true
		return callback(ctx, row, &journal)
	})
	return invoked, err
}

func publicationWorkspaceCleanupLockKey(id uuid.UUID) int64 {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte("publication-workspace-cleanup:"))
	_, _ = hash.Write(id[:])
	return int64(hash.Sum64())
}

type publicationWorkspaceCleanupJournal struct {
	session   *OutputAdmissionSession
	workspace PublicationWorkspace
	phase     PublicationWorkspaceCleanupPhase
}

func (j *publicationWorkspaceCleanupJournal) readEligible(ctx context.Context, tx *sql.Tx) (PublicationWorkspaceCleanupRow, bool, error) {
	row := PublicationWorkspaceCleanupRow{Workspace: j.workspace}
	var markerSize, payloadSize sql.NullInt64
	var markerMTime, payloadMTime sql.NullTime
	var payloadName, payloadDigest sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT kind,cleanup_phase,directory_created,marker_size_bytes,marker_mtime,
		payload_file_name,payload_size_bytes,payload_mtime,payload_sha256 FROM publication_workspace
		WHERE id=$1 AND root_path=$2 AND relative_path=$3 FOR UPDATE`,
		j.workspace.ID, j.workspace.RootPath, j.workspace.RelativePath).
		Scan(&row.Kind, &row.Phase, &row.Bootstrap.DirectoryCreated, &markerSize, &markerMTime,
			&payloadName, &payloadSize, &payloadMTime, &payloadDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, fmt.Errorf("lock publication workspace cleanup row: %w", err)
	}
	if markerSize.Valid && markerMTime.Valid {
		row.Bootstrap.Marker = &fileversion.Stamp{
			SizeBytes: markerSize.Int64, MTime: fileversion.NormalizeMTime(markerMTime.Time),
		}
	}
	if payloadName.Valid && payloadSize.Valid && payloadMTime.Valid && payloadDigest.Valid {
		row.Payload = &PublicationWorkspaceCleanupPayload{
			FileName: payloadName.String, SHA256: payloadDigest.String,
			Stamp: fileversion.Stamp{SizeBytes: payloadSize.Int64, MTime: fileversion.NormalizeMTime(payloadMTime.Time)},
		}
	}

	// Use a fresh statement after locking the workspace: a handoff that
	// committed while we waited must be visible. Do not lock producer rows
	// here; they take their operation and claim locks before the workspace.
	// Failed operations can keep retryable prepared authority, but a stale
	// execution claim alone cannot keep a failed, terminal delivery alive.
	var blocked bool
	err = tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM output_reset_journal WHERE state <> 'finished')
		OR EXISTS (SELECT 1 FROM river_job job WHERE job.id=w.river_job_id
			AND job.state NOT IN ('completed','cancelled','discarded'))
		OR EXISTS (SELECT 1 FROM operation op JOIN publication_execution_claim claim
				ON claim.operation_id=op.id AND claim.application_attempt=op.attempt AND claim.river_job_id=op.river_job_id
			WHERE op.id=w.operation_id AND op.state IN ('queued','running')
				AND claim.application_attempt=w.application_attempt AND claim.river_job_id=w.river_job_id
				AND claim.river_attempt=w.river_attempt AND claim.claim_uuid=w.claim_uuid AND claim.epoch=w.epoch
				AND claim.state <> 'quiescent')
		OR EXISTS (SELECT 1 FROM publication_ordinary_install_permit permit WHERE permit.operation_id=w.operation_id)
		OR EXISTS (SELECT 1 FROM publication_prepared_install_permit permit WHERE permit.operation_id=w.operation_id)
		OR (w.kind='prepared' AND (
			EXISTS (SELECT 1 FROM track_publication_attempt attempt JOIN operation op ON op.id=attempt.operation_id
				WHERE op.state IN ('queued','running','failed')
					AND attempt.prepared_candidate IS NOT NULL AND attempt.prepared_candidate->>'output_path'=w.root_path
					AND attempt.prepared_candidate->>'directory_name'=w.id::text)
			OR EXISTS (SELECT 1 FROM output_reset_journal reset
				CROSS JOIN LATERAL jsonb_array_elements(reset.cleanup_outcomes->'publication_staging') entry
				WHERE reset.old_root=w.root_path AND entry->>'directory_name'=w.id::text)))
		FROM publication_workspace w WHERE w.id=$1`, j.workspace.ID).Scan(&blocked)
	if err != nil {
		return row, false, fmt.Errorf("check publication workspace cleanup ownership: %w", err)
	}
	return row, !blocked, nil
}

func (j *publicationWorkspaceCleanupJournal) Advance(ctx context.Context, from, to PublicationWorkspaceCleanupPhase) error {
	switch {
	case from == PublicationWorkspaceCleanupPhasePending && to == PublicationWorkspaceCleanupPhasePayloadUnlink,
		from == PublicationWorkspaceCleanupPhasePending && to == PublicationWorkspaceCleanupPhaseMarkerUnlink,
		from == PublicationWorkspaceCleanupPhasePayloadUnlink && to == PublicationWorkspaceCleanupPhaseMarkerUnlink:
	default:
		return fmt.Errorf("invalid publication workspace cleanup transition: %w", ErrPublicationAdmissionConflict)
	}
	err := j.session.RunInTx(ctx, func(tx *sql.Tx) error {
		row, eligible, err := j.readEligible(ctx, tx)
		if err != nil {
			return err
		}
		if !eligible || row.Phase != from || from != j.phase || to == PublicationWorkspaceCleanupPhasePayloadUnlink && row.Payload == nil {
			return ErrPublicationAdmissionConflict
		}
		result, err := tx.ExecContext(ctx, `UPDATE publication_workspace SET cleanup_phase=$1
			WHERE id=$2 AND root_path=$3 AND relative_path=$4 AND cleanup_phase=$5`,
			to, j.workspace.ID, j.workspace.RootPath, j.workspace.RelativePath, from)
		if err != nil {
			return fmt.Errorf("advance publication workspace cleanup: %w", err)
		}
		return publicationWorkspaceRequireChange(result, "advance publication workspace cleanup")
	})
	if err == nil {
		j.phase = to
	}
	return err
}

func (j *publicationWorkspaceCleanupJournal) Retire(ctx context.Context) error {
	return j.session.RunInTx(ctx, func(tx *sql.Tx) error {
		row, eligible, err := j.readEligible(ctx, tx)
		if err != nil {
			return err
		}
		if !eligible || row.Phase != j.phase {
			return ErrPublicationAdmissionConflict
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM publication_workspace
			WHERE id=$1 AND root_path=$2 AND relative_path=$3 AND cleanup_phase=$4`,
			j.workspace.ID, j.workspace.RootPath, j.workspace.RelativePath, j.phase)
		if err != nil {
			return fmt.Errorf("retire publication workspace cleanup: %w", err)
		}
		return publicationWorkspaceRequireChange(result, "retire publication workspace cleanup")
	})
}

func publicationWorkspaceRequireChange(result sql.Result, action string) error {
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: count changed rows: %w", action, err)
	}
	if count != 1 {
		return ErrPublicationAdmissionConflict
	}
	return nil
}
