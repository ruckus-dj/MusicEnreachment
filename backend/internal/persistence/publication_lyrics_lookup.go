package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

const (
	PublicationLyricsLookupQueued  = "queued"
	PublicationLyricsLookupRunning = "running"
	PublicationLyricsLookupReady   = "ready"
	PublicationLyricsLookupFailed  = "failed"
)

// PublicationLyricsLookup belongs either to a selected source or to a
// temporary metadata preview. The latter never carries source authority.
type PublicationLyricsLookup struct {
	bun.BaseModel `bun:"table:publication_lyrics_lookup"`

	MetadataIntent          *MetadataSourceIntent            `bun:"metadata_intent,type:jsonb,nullzero"`
	MetadataResult          *PublicationPreparedLyrics       `bun:"metadata_result,type:jsonb,nullzero"`
	ID                      uuid.UUID                        `bun:"id,pk,type:uuid"`
	LookupKey               string                           `bun:"lookup_key"`
	ReleaseID               uuid.UUID                        `bun:"release_id,type:uuid"`
	PositionID              uuid.UUID                        `bun:"position_id,type:uuid"`
	CurrentGeneration       uuid.UUID                        `bun:"current_generation,type:uuid"`
	SourceAuthorityRevision uuid.UUID                        `bun:"source_authority_revision,type:uuid"`
	AssociationID           uuid.UUID                        `bun:"association_id,type:uuid"`
	CanonicalSourceSHA256   []byte                           `bun:"canonical_source_sha256"`
	Lookup                  PublicationRepublishLyricsLookup `bun:"lookup,type:jsonb"`
	SourceTags              map[string][]string              `bun:"source_tags,type:jsonb"`
	State                   string                           `bun:"state"`
	OperationID             uuid.UUID                        `bun:"operation_id,type:uuid"`
	Source                  string                           `bun:"source"`
	Lyrics                  string                           `bun:"lyrics"`
	SHA256                  string                           `bun:"sha256"`
	WarningCode             string                           `bun:"warning_code"`
	SafeError               string                           `bun:"safe_error"`
	CreatedAt               time.Time                        `bun:"created_at,nullzero"`
	UpdatedAt               time.Time                        `bun:"updated_at,nullzero"`
}

// PublicationLyricsLookupStart is the immutable admission intent for one
// explicit background lookup. OperationID identifies the durable operation and
// River delivery created atomically with the row.
type PublicationLyricsLookupStart struct {
	OperationID             uuid.UUID
	LookupKey               string
	ReleaseID               uuid.UUID
	PositionID              uuid.UUID
	CurrentGeneration       uuid.UUID
	SourceAuthorityRevision uuid.UUID
	AssociationID           uuid.UUID
	CanonicalSourceSHA256   []byte
	Lookup                  PublicationRepublishLyricsLookup
	SourceTags              map[string][]string
}

// ReadPublicationLyricsPreviewContext captures the retained-source facts and
// provider enablement together, without retaining a transaction during HTTP.
func (repository *SetupManagerRepository) ReadPublicationLyricsPreviewContext(ctx context.Context, releaseID, positionID uuid.UUID) (*LibraryFirstPublicationContext, bool, string, error) {
	var snapshot *LibraryFirstPublicationContext
	var enabled bool
	var mode string
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, positionID, &snapshot); err != nil {
			return err
		}
		var err error
		enabled, mode, err = readPublicationLyricsPolicy(ctx, tx)
		return err
	})
	return snapshot, enabled, mode, err
}

func (start PublicationLyricsLookupStart) Validate() error {
	if start.OperationID == uuid.Nil || start.LookupKey == "" || strings.HasPrefix(start.LookupKey, "metadata:") || start.ReleaseID == uuid.Nil || start.PositionID == uuid.Nil ||
		start.CurrentGeneration == uuid.Nil || start.SourceAuthorityRevision == uuid.Nil || start.AssociationID == uuid.Nil ||
		len(start.CanonicalSourceSHA256) != 0 && len(start.CanonicalSourceSHA256) != sha256.Size || !start.Lookup.Enabled ||
		start.Lookup.Artist == "" || start.Lookup.Track == "" || start.Lookup.DurationSeconds == nil || *start.Lookup.DurationSeconds <= 0 {
		return errors.New("publication lyrics lookup start is incomplete")
	}
	if start.SourceTags == nil {
		return errors.New("publication lyrics lookup source tags are required")
	}
	return nil
}

// ReadPublicationLyricsLookup returns the exact saved lookup result, if any.
// A result row is never mutated after it becomes ready, so callers may use its
// lyrics as the exact preview witness for the same key.
func (repository *SetupManagerRepository) ReadPublicationLyricsLookup(ctx context.Context, key string) (*PublicationLyricsLookup, error) {
	if repository == nil || repository.db == nil {
		return nil, errors.New("read publication lyrics lookup: repository is unavailable")
	}
	return readPublicationLyricsLookup(ctx, repository.db, key)
}

func readPublicationLyricsLookup(ctx context.Context, database bun.IDB, key string) (*PublicationLyricsLookup, error) {
	if key == "" {
		return nil, errors.New("read publication lyrics lookup: key is required")
	}
	lookup := new(PublicationLyricsLookup)
	if err := database.NewSelect().Model(lookup).Where("metadata_intent IS NULL AND lookup_key = ?", key).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read publication lyrics lookup: %w", err)
	}
	if err := validatePublicationLyricsLookupRow(lookup); err != nil {
		return nil, err
	}
	return lookup, nil
}

// StartPublicationLyricsLookup atomically records one lookup intent and its
// durable River operation. A ready result or an active preparation is reused;
// only a failed result is replaced by a new operation.
func (repository *SetupManagerRepository) StartPublicationLyricsLookup(
	ctx context.Context,
	start PublicationLyricsLookupStart,
	client RiverInserter,
	args river.JobArgs,
	options *river.InsertOpts,
) (*PublicationLyricsLookup, error) {
	if repository == nil || repository.db == nil || client == nil {
		return nil, errors.New("start publication lyrics lookup: repository and River client are required")
	}
	if err := start.Validate(); err != nil {
		return nil, fmt.Errorf("start publication lyrics lookup: %w", err)
	}
	var result *PublicationLyricsLookup
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for {
			existing, err := readPublicationLyricsLookup(ctx, tx, start.LookupKey)
			if err != nil {
				return err
			}
			if existing == nil {
				row := &PublicationLyricsLookup{
					ID: uuid.New(), LookupKey: start.LookupKey, ReleaseID: start.ReleaseID, PositionID: start.PositionID,
					CurrentGeneration: start.CurrentGeneration, SourceAuthorityRevision: start.SourceAuthorityRevision,
					AssociationID: start.AssociationID, CanonicalSourceSHA256: append([]byte{}, start.CanonicalSourceSHA256...),
					Lookup: start.Lookup, SourceTags: clonePublicationStringSliceMap(start.SourceTags),
					State: PublicationLyricsLookupQueued, OperationID: start.OperationID,
				}
				inserted, err := tx.NewInsert().Model(row).On("CONFLICT (lookup_key) DO NOTHING").Exec(ctx)
				if err := checkPublicationLyricsLookupWrite("insert intent", inserted, err); err != nil {
					if errors.Is(err, errPublicationLyricsLookupChanged) {
						continue
					}
					return err
				}
				result = row
				break
			}
			if existing.State != PublicationLyricsLookupFailed {
				result = existing
				return nil
			}
			reset, err := tx.ExecContext(ctx, `UPDATE publication_lyrics_lookup
				SET state='queued', operation_id=?, source='', lyrics='', sha256='', warning_code='', safe_error='', updated_at=now()
				WHERE metadata_intent IS NULL AND id=? AND operation_id=? AND state='failed'`, start.OperationID, existing.ID, existing.OperationID)
			if err := checkPublicationLyricsLookupWrite("reset failed intent", reset, err); err != nil {
				if errors.Is(err, errPublicationLyricsLookupChanged) {
					continue
				}
				return err
			}
			result, err = readPublicationLyricsLookup(ctx, tx, start.LookupKey)
			if err != nil {
				return err
			}
			break
		}
		operation := &Operation{
			ID: start.OperationID, Kind: publication.LyricsPreparationOperationKind,
			State: "queued", Stage: "queued",
			InputSnapshot: mustPublicationLyricsLookupSnapshot(start.LookupKey),
		}
		if err := repository.createOperationAndEnqueueTx(ctx, tx, operation, client, args, options); err != nil {
			return fmt.Errorf("start publication lyrics lookup: enqueue preparation: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ClaimPublicationLyricsLookupDelivery validates the exact queued operation
// delivery and marks it running. A superseded delivery returns nil.
func (repository *SetupManagerRepository) ClaimPublicationLyricsLookupDelivery(ctx context.Context, operationID uuid.UUID, jobID int64, riverAttempt int) (*PublicationLyricsLookup, error) {
	if repository == nil || repository.db == nil || operationID == uuid.Nil || jobID <= 0 || riverAttempt <= 0 {
		return nil, errors.New("claim publication lyrics lookup: invalid identity")
	}
	var result *PublicationLyricsLookup
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		job, err := readPublicationLyricsExecution(ctx, tx, operationID, jobID, riverAttempt)
		if err != nil {
			return err
		}
		claimed, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state='running', stage='fetching_lyrics',
			started_at=COALESCE(started_at, now()), updated_at=now()
			WHERE id=? AND kind=? AND attempt>0 AND state IN ('queued','running') AND river_job_id=?`),
			operationID, publication.LyricsPreparationOperationKind, jobID)
		if err := checkPublicationLyricsLookupWrite("claim operation", claimed, err); err != nil {
			return err
		}
		updated, err := tx.ExecContext(ctx, `UPDATE publication_lyrics_lookup SET state='running', updated_at=now()
			WHERE operation_id=? AND state IN ('queued','running')`, operationID)
		if err := checkPublicationLyricsLookupWrite("claim intent", updated, err); err != nil {
			return err
		}
		if err := job.writeMilestone(ctx, tx, operationID, jobID, "fetching_lyrics"); err != nil {
			return err
		}
		result = new(PublicationLyricsLookup)
		return tx.NewSelect().Model(result).Where("operation_id = ?", operationID).Scan(ctx)
	})
	if errors.Is(err, errPublicationLyricsLookupChanged) || errors.Is(err, errPublicationLyricsExecutionStampChanged) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// CompletePublicationLyricsLookup saves the exact provider result and settles
// the operation. A stale delivery is ignored.
func (repository *SetupManagerRepository) CompletePublicationLyricsLookup(ctx context.Context, operationID uuid.UUID, jobID int64, riverAttempt int, prepared PublicationPreparedLyrics) (bool, error) {
	if repository == nil || repository.db == nil || operationID == uuid.Nil || jobID <= 0 || riverAttempt <= 0 {
		return false, errors.New("complete publication lyrics lookup: invalid identity")
	}
	if prepared.WarningCode != "" && prepared.WarningCode != "lyrics_instrumental" {
		return false, errors.New("failed lyrics lookup cannot be marked ready")
	}
	if err := prepared.Validate(); err != nil {
		return false, fmt.Errorf("complete publication lyrics lookup: %w", err)
	}
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		job, err := readPublicationLyricsExecution(ctx, tx, operationID, jobID, riverAttempt)
		if err != nil {
			return err
		}
		settled, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state='succeeded', stage='lyrics_ready',
			finished_at=now(), updated_at=now() WHERE id=? AND kind=? AND state='running' AND river_job_id=?`),
			operationID, publication.LyricsPreparationOperationKind, jobID)
		if err := checkPublicationLyricsLookupWrite("complete operation", settled, err); err != nil {
			return err
		}
		updated, err := tx.ExecContext(ctx, `UPDATE publication_lyrics_lookup
			SET state='ready', operation_id=NULL, source=?, lyrics=?, sha256=?, warning_code=?, safe_error='', updated_at=now()
			WHERE metadata_intent IS NULL AND operation_id=? AND state IN ('queued','running')`,
			prepared.Source, prepared.Lyrics, prepared.SHA256, prepared.WarningCode, operationID)
		if err := checkPublicationLyricsLookupWrite("save result", updated, err); err != nil {
			return err
		}
		return job.writeMilestone(ctx, tx, operationID, jobID, "lyrics_ready")
	})
	if errors.Is(err, errPublicationLyricsLookupChanged) || errors.Is(err, errPublicationLyricsExecutionStampChanged) {
		return false, nil
	}
	return err == nil, err
}

// FailPublicationLyricsLookup records a terminal preparation failure so the
// preview keeps reporting pending only for a retryable/active preparation.
// Diagnostic facts are supplied only for exhausted delivery attempts.
func (repository *SetupManagerRepository) FailPublicationLyricsLookup(ctx context.Context, operationID uuid.UUID, jobID int64, riverAttempt int, safe string, facts deliverydiagnostic.Facts) (bool, error) {
	if repository == nil || repository.db == nil || operationID == uuid.Nil || jobID <= 0 || riverAttempt <= 0 || safe == "" {
		return false, errors.New("fail publication lyrics lookup: invalid identity or empty error")
	}
	var diagnosticWritten bool
	hasFacts := facts != (deliverydiagnostic.Facts{})
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		job, err := readPublicationLyricsExecution(ctx, tx, operationID, jobID, riverAttempt)
		if err != nil {
			return err
		}
		failure, err := repository.lyricsFailure(ctx, tx, operationID, safe)
		if err != nil {
			return err
		}
		settled, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state='failed', stage='lyrics_preparation_failed',
			safe_error=?, finished_at=now(), updated_at=now()
			WHERE id=? AND kind=? AND state IN ('queued','running') AND river_job_id=?`),
			safe, operationID, publication.LyricsPreparationOperationKind, jobID)
		if err := checkPublicationLyricsLookupWrite("fail operation", settled, err); err != nil {
			return err
		}
		if err := failure.apply(ctx, tx, operationID); err != nil {
			return err
		}
		if hasFacts {
			var owner OperationDiagnosticOwner
			owner.OperationID = operationID
			if err := tx.NewRaw(`SELECT attempt FROM operation WHERE id=?`, operationID).Scan(ctx, &owner.OperationAttempt); err != nil {
				return fmt.Errorf("fail publication lyrics lookup: read diagnostic owner: %w", err)
			}
			diagnosticWritten, err = writeTerminalOperationDiagnosticTx(ctx, tx.Tx, owner, jobID, facts)
			if err != nil {
				return fmt.Errorf("fail publication lyrics lookup: save diagnostic: %w", err)
			}
		}
		// The diagnostic revision is itself a guarded write on River's exact execution.
		if !diagnosticWritten {
			return job.writeMilestone(ctx, tx, operationID, jobID, "lyrics_preparation_failed")
		}
		return nil
	})
	if errors.Is(err, errPublicationLyricsLookupChanged) {
		return false, nil
	}
	if errors.Is(err, errPublicationLyricsExecutionStampChanged) {
		if hasFacts {
			return false, fmt.Errorf("fail publication lyrics lookup: diagnostic execution changed: %w", sql.ErrNoRows)
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if diagnosticWritten {
		deliverydiagnostic.ReportCommittedFailure(ctx, facts)
	}
	return true, nil
}

var (
	errPublicationLyricsLookupChanged         = errors.New("publication lyrics lookup authority changed")
	errPublicationLyricsExecutionStampChanged = errors.New("publication lyrics lookup execution stamp changed")
)

func checkPublicationLyricsLookupWrite(action string, result sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("publication lyrics lookup: %s: %w", action, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("publication lyrics lookup: count %s: %w", action, err)
	}
	switch rows {
	case 0:
		return errPublicationLyricsLookupChanged
	case 1:
		return nil
	default:
		return fmt.Errorf("publication lyrics lookup: %s affected %d rows", action, rows)
	}
}

type lyricsLookupFailure struct {
	safe    string
	discard *PublicationLyricsLookup
}

// Lock the catalog before the operation for metadata intents. Source
// republish retains its original operation, lookup and River write order.
func (repository *SetupManagerRepository) lyricsFailure(ctx context.Context, tx bun.Tx, operationID uuid.UUID, safe string) (lyricsLookupFailure, error) {
	var row PublicationLyricsLookup
	err := tx.NewSelect().Model(&row).Where("metadata_intent IS NOT NULL AND operation_id=?", operationID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return lyricsLookupFailure{safe: safe}, nil
	}
	if err != nil {
		return lyricsLookupFailure{}, err
	}
	plan, err := repository.metadataLyricsDelivery(ctx, tx, &row, true)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, ErrPublicationPositionNotFound) {
		return lyricsLookupFailure{}, err
	}
	if plan == nil {
		return lyricsLookupFailure{discard: &row}, nil
	}
	return lyricsLookupFailure{safe: "lyrics_lookup_failed"}, nil
}

func (failure lyricsLookupFailure) apply(ctx context.Context, tx bun.Tx, operationID uuid.UUID) error {
	if failure.discard != nil {
		return discardMetadataLyrics(ctx, tx, failure.discard)
	}
	updated, err := tx.ExecContext(ctx, `UPDATE publication_lyrics_lookup
		SET state='failed', source='', lyrics='', sha256='', warning_code=?, safe_error=?, updated_at=now()
		WHERE operation_id=? AND state IN ('queued','running')`, failure.safe, failure.safe, operationID)
	return checkPublicationLyricsLookupWrite("save failure", updated, err)
}

type publicationLyricsJob struct {
	state       string
	attempt     int
	attemptedAt *time.Time
}

func readPublicationLyricsJob(ctx context.Context, tx bun.Tx, operationID uuid.UUID, jobID *int64) (publicationLyricsJob, error) {
	var job publicationLyricsJob
	if jobID == nil {
		return job, nil
	}
	err := tx.NewRaw(`SELECT state,attempt,attempted_at FROM river_job WHERE id=? AND kind=? AND queue=? AND args->>'operation_id'=?`,
		*jobID, publication.LyricsPreparationOperationKind, publication.AssetsQueue, operationID.String()).
		Scan(ctx, &job.state, &job.attempt, &job.attemptedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return job, nil
	}
	if err != nil {
		return job, fmt.Errorf("read publication lyrics River job: %w", err)
	}
	return job, nil
}

func readPublicationLyricsExecution(ctx context.Context, tx bun.Tx, operationID uuid.UUID, jobID int64, attempt int) (publicationLyricsJob, error) {
	job, err := readPublicationLyricsJob(ctx, tx, operationID, &jobID)
	if err != nil {
		return job, err
	}
	if job.state != "running" || job.attempt != attempt {
		return job, errPublicationLyricsLookupChanged
	}
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok &&
		(!stamp.Valid() || stamp.JobID != jobID || stamp.Attempt != attempt || job.attemptedAt == nil || !stamp.AttemptedAt.Equal(*job.attemptedAt)) {
		return job, errPublicationLyricsExecutionStampChanged
	}
	return job, nil
}

// Record the actual lookup milestone on the River execution. Cross-table
// predicates alone cannot fence a River state or execution change while a
// domain write waits. A miss here rolls back the operation and lookup writes.
func (job publicationLyricsJob) writeMilestone(ctx context.Context, tx bun.Tx, operationID uuid.UUID, jobID int64, milestone string) error {
	updated, err := tx.ExecContext(ctx, `UPDATE river_job SET metadata=jsonb_set(metadata,'{melotrove_lyrics_lookup}',receipt.value)
		FROM (SELECT jsonb_build_object('milestone',?::text,'attempt',?::int,'attempted_at',?::timestamptz) AS value) receipt
		WHERE id=? AND kind=? AND queue=? AND args->>'operation_id'=? AND state=? AND attempt=?
		AND attempted_at IS NOT DISTINCT FROM ? AND metadata->'melotrove_lyrics_lookup' IS DISTINCT FROM receipt.value`,
		milestone, job.attempt, job.attemptedAt, jobID, publication.LyricsPreparationOperationKind, publication.AssetsQueue,
		operationID.String(), job.state, job.attempt, job.attemptedAt)
	return checkPublicationLyricsLookupWrite("record River milestone", updated, err)
}

func validatePublicationLyricsLookupRow(row *PublicationLyricsLookup) error {
	if row == nil || row.MetadataIntent != nil || row.MetadataResult != nil || row.LookupKey == "" || row.ReleaseID == uuid.Nil || row.PositionID == uuid.Nil ||
		row.CurrentGeneration == uuid.Nil || row.SourceAuthorityRevision == uuid.Nil || row.AssociationID == uuid.Nil ||
		len(row.CanonicalSourceSHA256) != 0 && len(row.CanonicalSourceSHA256) != sha256.Size ||
		(row.State == PublicationLyricsLookupReady) != (row.OperationID == uuid.Nil) || !row.Lookup.Enabled ||
		row.SourceTags == nil {
		return errors.New("publication lyrics lookup row is incomplete")
	}
	switch row.State {
	case PublicationLyricsLookupQueued, PublicationLyricsLookupRunning:
		return nil
	case PublicationLyricsLookupReady:
		prepared := row.Prepared()
		if err := prepared.Validate(); err != nil {
			return fmt.Errorf("publication lyrics lookup row result is invalid: %w", err)
		}
		if row.WarningCode != "" && row.WarningCode != "lyrics_instrumental" || row.SafeError != "" {
			return errors.New("ready publication lyrics lookup row carries failure state")
		}
		return nil
	case PublicationLyricsLookupFailed:
		if row.SafeError == "" || row.Source != "" || row.Lyrics != "" || row.SHA256 != "" {
			return errors.New("failed publication lyrics lookup row carries result state")
		}
		return nil
	default:
		return fmt.Errorf("publication lyrics lookup row has unsupported state %q", row.State)
	}
}

// PublicationLyricsLookupPrepared converts a ready row to the shared bounded
// receipt shape.
func (row *PublicationLyricsLookup) Prepared() PublicationPreparedLyrics {
	return PublicationPreparedLyrics{Mode: row.Lookup.Mode, Source: row.Source, Lyrics: row.Lyrics, SHA256: row.SHA256, WarningCode: row.WarningCode}
}

func mustPublicationLyricsLookupSnapshot(key string) json.RawMessage {
	encoded, err := json.Marshal(struct {
		Version   int    `json:"version"`
		LookupKey string `json:"lookup_key"`
	}{1, key})
	if err != nil {
		panic(err)
	}
	return encoded
}

func clonePublicationStringSliceMap(values map[string][]string) map[string][]string {
	if values == nil {
		return map[string][]string{}
	}
	clone := make(map[string][]string, len(values))
	for key, item := range values {
		clone[key] = append([]string(nil), item...)
	}
	return clone
}
