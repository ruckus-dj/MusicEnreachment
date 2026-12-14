package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

// PublicationLyricsLookup is the durable result of one exact provider lookup.
// The lookup key binds the request to the selected source authority and the
// complete LRCLIB request fields, so a result can never satisfy another source
// or another metadata revision.
type PublicationLyricsLookup struct {
	bun.BaseModel `bun:"table:publication_lyrics_lookup"`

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
func (repository *SetupManagerRepository) ReadPublicationLyricsPreviewContext(ctx context.Context, releaseID, positionID uuid.UUID) (*LibraryFirstPublicationContext, bool, error) {
	var snapshot *LibraryFirstPublicationContext
	var enabled bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, positionID, &snapshot); err != nil {
			return err
		}
		var err error
		enabled, err = readPublicationLyricsProviderEnabled(ctx, tx)
		return err
	})
	return snapshot, enabled, err
}

func (start PublicationLyricsLookupStart) Validate() error {
	if start.OperationID == uuid.Nil || start.LookupKey == "" || start.ReleaseID == uuid.Nil || start.PositionID == uuid.Nil ||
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
	if err := database.NewSelect().Model(lookup).Where("lookup_key = ?", key).Scan(ctx); err != nil {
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
		row := &PublicationLyricsLookup{
			ID: uuid.New(), LookupKey: start.LookupKey, ReleaseID: start.ReleaseID, PositionID: start.PositionID,
			CurrentGeneration: start.CurrentGeneration, SourceAuthorityRevision: start.SourceAuthorityRevision,
			AssociationID: start.AssociationID, CanonicalSourceSHA256: append([]byte{}, start.CanonicalSourceSHA256...),
			Lookup: start.Lookup, SourceTags: clonePublicationStringSliceMap(start.SourceTags),
			State: PublicationLyricsLookupQueued, OperationID: start.OperationID,
		}
		inserted, err := tx.NewInsert().Model(row).On("CONFLICT (lookup_key) DO NOTHING").Exec(ctx)
		if err != nil {
			return fmt.Errorf("start publication lyrics lookup: insert intent: %w", err)
		}
		affected, err := inserted.RowsAffected()
		if err != nil {
			return fmt.Errorf("start publication lyrics lookup: read insert result: %w", err)
		}
		if affected == 0 {
			existing := new(PublicationLyricsLookup)
			if err := tx.NewSelect().Model(existing).Where("lookup_key = ?", start.LookupKey).For("UPDATE").Scan(ctx); err != nil {
				return fmt.Errorf("start publication lyrics lookup: read existing intent: %w", err)
			}
			if err := validatePublicationLyricsLookupRow(existing); err != nil {
				return err
			}
			switch existing.State {
			case PublicationLyricsLookupReady, PublicationLyricsLookupQueued, PublicationLyricsLookupRunning:
				result = existing
				return nil
			case PublicationLyricsLookupFailed:
				updated, err := tx.NewRaw(`UPDATE publication_lyrics_lookup
					SET state='queued', operation_id=?, source='', lyrics='', sha256='', warning_code='', safe_error='', updated_at=now()
					WHERE id=? AND state='failed'`, start.OperationID, existing.ID).Exec(ctx)
				if err != nil {
					return fmt.Errorf("start publication lyrics lookup: reset failed intent: %w", err)
				}
				if changed, err := updated.RowsAffected(); err != nil || changed != 1 {
					return fmt.Errorf("start publication lyrics lookup: reset failed intent: rows=%d err=%v", changed, err)
				}
				existing.OperationID = start.OperationID
				existing.State = PublicationLyricsLookupQueued
				result = existing
			default:
				return fmt.Errorf("start publication lyrics lookup: unsupported state %q", existing.State)
			}
		} else {
			result = row
		}
		if result.OperationID != start.OperationID {
			return fmt.Errorf("start publication lyrics lookup: reserved operation identity changed")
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
		var operationKind, operationState string
		var operationAttempt int
		var operationJob *int64
		if err := tx.NewRaw(`SELECT kind,state,attempt,river_job_id FROM operation WHERE id=? FOR UPDATE`, operationID).
			Scan(ctx, &operationKind, &operationState, &operationAttempt, &operationJob); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication lyrics lookup: read operation: %w", err)
		}
		var riverKind, riverQueue, riverState string
		var riverJobAttempt int
		if err := tx.NewRaw(`SELECT kind,queue,state,attempt FROM river_job WHERE id=? AND args->>'operation_id'=?`, jobID, operationID.String()).
			Scan(ctx, &riverKind, &riverQueue, &riverState, &riverJobAttempt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication lyrics lookup: read River job: %w", err)
		}
		if operationKind != publication.LyricsPreparationOperationKind || operationState != "queued" && operationState != "running" ||
			operationAttempt < 1 || operationJob == nil || *operationJob != jobID ||
			riverKind != publication.LyricsPreparationOperationKind || riverQueue != publication.AssetsQueue ||
			riverState != "running" || riverJobAttempt != riverAttempt {
			return nil
		}
		lookup := new(PublicationLyricsLookup)
		if err := tx.NewSelect().Model(lookup).Where("operation_id = ?", operationID).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim publication lyrics lookup: read intent: %w", err)
		}
		if lookup.State != PublicationLyricsLookupQueued && lookup.State != PublicationLyricsLookupRunning {
			return nil
		}
		if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='running', stage='fetching_lyrics',
			started_at=COALESCE(started_at, now()), updated_at=now()
			WHERE id=? AND state IN ('queued','running') AND river_job_id=?`), operationID, jobID).Exec(ctx); err != nil {
			return fmt.Errorf("claim publication lyrics lookup: mark operation running: %w", err)
		}
		if _, err := tx.NewRaw(`UPDATE publication_lyrics_lookup SET state='running', updated_at=now()
			WHERE operation_id=? AND state IN ('queued','running')`, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("claim publication lyrics lookup: mark intent running: %w", err)
		}
		lookup.State = PublicationLyricsLookupRunning
		result = lookup
		return nil
	})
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
	if err := prepared.Validate(); err != nil {
		return false, fmt.Errorf("complete publication lyrics lookup: %w", err)
	}
	changed := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		operation, err := repository.GetOperationForUpdate(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if operation.Kind != publication.LyricsPreparationOperationKind || operation.RiverJobID == nil || *operation.RiverJobID != jobID ||
			operation.State != "running" {
			return nil
		}
		current, err := publicationLyricsRiverAttemptCurrent(ctx, tx, jobID, riverAttempt)
		if err != nil {
			return err
		}
		if !current {
			return nil
		}
		updated, err := tx.NewRaw(`UPDATE publication_lyrics_lookup
			SET state='ready', source=?, lyrics=?, sha256=?, warning_code='', safe_error='', updated_at=now()
			WHERE operation_id=? AND state IN ('queued','running')`,
			prepared.Source, prepared.Lyrics, prepared.SHA256, operationID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("complete publication lyrics lookup: save result: %w", err)
		}
		if affected, err := updated.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("complete publication lyrics lookup: save result: rows=%d err=%v", affected, err)
		}
		settled, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='succeeded', stage='lyrics_ready',
			finished_at=now(), updated_at=now() WHERE id=? AND state='running' AND river_job_id=?`), operationID, jobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("complete publication lyrics lookup: settle operation: %w", err)
		}
		if affected, err := settled.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("complete publication lyrics lookup: settle operation: rows=%d err=%v", affected, err)
		}
		changed = true
		return nil
	})
	return changed, err
}

// FailPublicationLyricsLookup records a terminal preparation failure so the
// preview keeps reporting pending only for a retryable/active preparation.
// Diagnostic facts are supplied only for exhausted delivery attempts.
func (repository *SetupManagerRepository) FailPublicationLyricsLookup(ctx context.Context, operationID uuid.UUID, jobID int64, riverAttempt int, safe string, facts deliverydiagnostic.Facts) (bool, error) {
	if repository == nil || repository.db == nil || operationID == uuid.Nil || jobID <= 0 || riverAttempt <= 0 || safe == "" {
		return false, errors.New("fail publication lyrics lookup: invalid identity or empty error")
	}
	var changed, diagnosticWritten bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		operation, err := repository.GetOperationForUpdate(ctx, tx, operationID)
		if err != nil {
			return err
		}
		if operation.Kind != publication.LyricsPreparationOperationKind || operation.RiverJobID == nil || *operation.RiverJobID != jobID ||
			operation.State != "running" && operation.State != "queued" {
			return nil
		}
		current, err := publicationLyricsRiverAttemptCurrent(ctx, tx, jobID, riverAttempt)
		if err != nil {
			return err
		}
		if !current {
			return nil
		}
		if _, err := tx.NewRaw(`UPDATE publication_lyrics_lookup
			SET state='failed', source='', lyrics='', sha256='', warning_code=?, safe_error=?, updated_at=now()
			WHERE operation_id=? AND state IN ('queued','running')`, safe, safe, operationID).Exec(ctx); err != nil {
			return fmt.Errorf("fail publication lyrics lookup: save failure: %w", err)
		}
		if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed', stage='lyrics_preparation_failed',
			safe_error=?, finished_at=now(), updated_at=now()
			WHERE id=? AND state IN ('queued','running') AND river_job_id=?`), safe, operationID, jobID).Exec(ctx); err != nil {
			return fmt.Errorf("fail publication lyrics lookup: settle operation: %w", err)
		}
		if facts != (deliverydiagnostic.Facts{}) {
			diagnosticWritten, err = writeTerminalOperationDiagnosticTx(ctx, tx.Tx, OperationDiagnosticOwner{
				OperationID: operation.ID, OperationAttempt: operation.Attempt,
			}, jobID, facts)
			if err != nil {
				return fmt.Errorf("fail publication lyrics lookup: save diagnostic: %w", err)
			}
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if diagnosticWritten {
		deliverydiagnostic.ReportCommittedFailure(ctx, facts)
	}
	return changed, nil
}

func publicationLyricsRiverAttemptCurrent(ctx context.Context, tx bun.Tx, jobID int64, riverAttempt int) (bool, error) {
	var state string
	var attempt int
	if err := tx.NewRaw(`SELECT state,attempt FROM river_job WHERE id=? FOR UPDATE`, jobID).Scan(ctx, &state, &attempt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("read publication lyrics River attempt: %w", err)
	}
	return state == "running" && attempt == riverAttempt, nil
}

func validatePublicationLyricsLookupRow(row *PublicationLyricsLookup) error {
	if row == nil || row.LookupKey == "" || row.ReleaseID == uuid.Nil || row.PositionID == uuid.Nil ||
		row.CurrentGeneration == uuid.Nil || row.SourceAuthorityRevision == uuid.Nil || row.AssociationID == uuid.Nil ||
		len(row.CanonicalSourceSHA256) != 0 && len(row.CanonicalSourceSHA256) != sha256.Size || row.OperationID == uuid.Nil || !row.Lookup.Enabled ||
		row.SourceTags == nil {
		return errors.New("publication lyrics lookup row is incomplete")
	}
	switch row.State {
	case PublicationLyricsLookupQueued, PublicationLyricsLookupRunning:
		return nil
	case PublicationLyricsLookupReady:
		prepared := PublicationPreparedLyrics{Source: row.Source, Lyrics: row.Lyrics, SHA256: row.SHA256}
		if err := prepared.Validate(); err != nil {
			return fmt.Errorf("publication lyrics lookup row result is invalid: %w", err)
		}
		if row.WarningCode != "" || row.SafeError != "" {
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
	return PublicationPreparedLyrics{Source: row.Source, Lyrics: row.Lyrics, SHA256: row.SHA256, WarningCode: row.WarningCode}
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
