package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

var (
	// ErrGenreCatalogSetupIdentityStale reports that Setup's saved MusicBrainz
	// configuration no longer matches the identity being admitted or checked.
	ErrGenreCatalogSetupIdentityStale = errors.New("genre catalog setup configuration is stale")
	// ErrGenreCatalogRefreshConflict reports a durable refresh pinned to a
	// different configuration. It must settle before Setup can admit another.
	ErrGenreCatalogRefreshConflict = errors.New("genre catalog refresh is active for another configuration")
	// ErrGenreCatalogSetupCompleted reports that Setup already completed, so
	// its catalog admission is closed.
	ErrGenreCatalogSetupCompleted = errors.New("genre catalog setup is complete")
)

type GenreCatalogRefreshArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (GenreCatalogRefreshArgs) Kind() string { return "genre_catalog_refresh_v1" }

type GenreCatalogJobEnqueuer interface {
	InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error)
}

type GenreCatalogState struct {
	Items                 json.RawMessage
	ItemCount             int
	UpdatedAt             *time.Time
	LastAttemptAt         *time.Time
	LastError             *string
	ConfigurationIdentity string
	// PublishedConfigurationIdentity is the exact MusicBrainz configuration
	// whose complete catalog is currently served. It stays unchanged by a
	// failed attempt and is nil until the first successful publication.
	PublishedConfigurationIdentity *string
	RefreshRequest                 GenreCatalogRefreshRequest
	RefreshDueAt                   *time.Time
}

// GenreCatalogRefreshRequest records the durable singleton request and its
// current delivery fence. JobID remains set after completion for idempotence.
// ConfigurationIdentity is pinned only by the Setup admission; regular manual
// and scheduled refreshes leave it empty and read the current configuration.
type GenreCatalogRefreshRequest struct {
	JobID                 int64
	OperationID           uuid.UUID
	Token                 string
	Status                string
	ConfigurationIdentity string
	StartedIdentity       string
}

const genreCatalogRefreshDetails = `COALESCE(refresh_job_id, 0),
	COALESCE(refresh_operation_id, '00000000-0000-0000-0000-000000000000'),
	COALESCE(refresh_token, ''), COALESCE(refresh_configuration_identity, ''), COALESCE(refresh_started_identity, '')`

func (request *GenreCatalogRefreshRequest) scanFields() []any {
	return []any{&request.Status, &request.JobID, &request.OperationID, &request.Token, &request.ConfigurationIdentity, &request.StartedIdentity}
}

type GenreCatalogRepository struct {
	db         *bun.DB
	operations *SetupManagerRepository
}

func NewGenreCatalogRepository(db *bun.DB, operations ...*SetupManagerRepository) *GenreCatalogRepository {
	repository := &GenreCatalogRepository{db: db}
	if len(operations) != 0 {
		repository.operations = operations[0]
	}
	return repository
}

func (repository *GenreCatalogRepository) State(ctx context.Context) (GenreCatalogState, error) {
	var state GenreCatalogState
	var items string
	dest := []any{&items, &state.ItemCount, &state.UpdatedAt, &state.LastAttemptAt, &state.LastError, &state.ConfigurationIdentity, &state.PublishedConfigurationIdentity}
	dest = append(dest, state.RefreshRequest.scanFields()...)
	dest = append(dest, &state.RefreshDueAt)
	err := repository.db.NewRaw(`SELECT items::text, jsonb_array_length(items), updated_at, last_attempt_at, last_error, configuration_identity, published_configuration_identity,
		CASE WHEN refresh_status IN ('queued','running') AND NOT EXISTS (
			SELECT 1 FROM operation o JOIN river_job j ON j.id=o.river_job_id
			WHERE o.id=refresh_operation_id AND o.kind='refresh_genre_catalog_v1'
				AND o.state IN ('queued','running') AND o.attempt=1
				AND o.river_job_id=refresh_job_id
				AND j.kind='genre_catalog_refresh_v1' AND j.args->>'operation_id'=o.id::text
				AND j.state IN ('available','pending','running','retryable','scheduled')
		) THEN 'finished' ELSE refresh_status END, `+genreCatalogRefreshDetails+`,
		refresh_due_at FROM genre_catalog WHERE singleton=true`).Scan(ctx, dest...)
	if err != nil {
		return state, fmt.Errorf("read genre catalog: %w", err)
	}
	state.Items = json.RawMessage(items)
	return state, nil
}

// GenreCatalogItems exposes the validated catalog entries used to canonicalize
// manually selected metadata genres.
func (repository *GenreCatalogRepository) GenreCatalogItems(ctx context.Context) ([]librarymetadata.GenreReference, error) {
	return readGenreCatalogItems(ctx, repository.db)
}

func readGenreCatalogItems(ctx context.Context, db bun.IDB) ([]librarymetadata.GenreReference, error) {
	var encoded string
	if err := db.NewRaw(`SELECT items::text FROM genre_catalog WHERE singleton=true`).Scan(ctx, &encoded); err != nil {
		return nil, fmt.Errorf("read metadata genre catalog: %w", err)
	}
	var items []librarymetadata.GenreReference
	if encoded == "" || encoded == "null" {
		return []librarymetadata.GenreReference{}, nil
	}
	if err := json.Unmarshal([]byte(encoded), &items); err != nil {
		return nil, fmt.Errorf("decode persisted genre catalog: %w", err)
	}
	return items, nil
}

// Replace publishes a complete catalog in one statement. Failed and stale
// refreshes never replace the last known good items. An empty catalog is stored
// as an empty JSON array rather than SQL/JSON null.
func (repository *GenreCatalogRepository) Replace(ctx context.Context, identity string, items json.RawMessage, at time.Time) (bool, error) {
	result, err := repository.db.NewRaw(`UPDATE genre_catalog SET items=?::jsonb, updated_at=?, last_error=NULL, published_configuration_identity=? WHERE singleton=true AND configuration_identity=?`, string(normalizeGenreCatalogItems(items)), at, identity, identity).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("replace genre catalog: %w", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// normalizeGenreCatalogItems keeps a valid empty catalog representable: the
// items column is an array and a nil/JSON-null complete list means no genres.
func normalizeGenreCatalogItems(items json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(items))
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage("[]")
	}
	return items
}

func (repository *GenreCatalogRepository) EnqueueRefresh(ctx context.Context, client GenreCatalogJobEnqueuer) error {
	_, err := repository.AdmitRefresh(ctx, client, time.Now().UTC(), nil)
	return err
}

// AdmitSetupRefresh admits the initial Setup download only for the exact saved,
// verified MusicBrainz configuration. The setup-completion and configuration
// locks serialize admission with completion and configuration writes, and the
// singleton row is locked before admission, so neither can race the admitted
// delivery. No provider request runs while these locks are held.
func (repository *GenreCatalogRepository) AdmitSetupRefresh(ctx context.Context, client GenreCatalogJobEnqueuer, identity string) (uuid.UUID, error) {
	if client == nil {
		return uuid.Nil, fmt.Errorf("enqueue genre catalog refresh: River is unavailable")
	}
	if identity == "" {
		return uuid.Nil, ErrGenreCatalogSetupIdentityStale
	}
	var operationID uuid.UUID
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("lock output admission for setup genre catalog: %w", err)
		}
		if err := lockSetupCompletion(ctx, tx); err != nil {
			return fmt.Errorf("lock setup completion for setup genre catalog: %w", err)
		}
		var completed bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM app_setting WHERE setting_name=?)`, settings.SetupCompletedAtKey).Scan(ctx, &completed); err != nil {
			return fmt.Errorf("read setup completion for genre catalog: %w", err)
		}
		if completed {
			return ErrGenreCatalogSetupCompleted
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock MusicBrainz configuration for setup genre catalog: %w", err)
		}
		savedIdentity, verified, err := readSetupMusicBrainzConfiguration(ctx, tx)
		if err != nil {
			return err
		}
		if savedIdentity == "" || savedIdentity != identity || !verified {
			return ErrGenreCatalogSetupIdentityStale
		}
		var request GenreCatalogRefreshRequest
		if err := tx.NewRaw(`SELECT refresh_status, `+genreCatalogRefreshDetails+` FROM genre_catalog WHERE singleton=true FOR UPDATE`).Scan(ctx, request.scanFields()...); err != nil {
			return fmt.Errorf("read genre catalog refresh request: %w", err)
		}
		active, err := genreCatalogJobActive(ctx, tx, request)
		if err != nil {
			return fmt.Errorf("reconcile genre catalog refresh request: %w", err)
		}
		if active {
			if request.ConfigurationIdentity == "" || request.OperationID == uuid.Nil {
				return ErrGenreCatalogRefreshConflict
			}
			if request.ConfigurationIdentity == identity {
				operationID = request.OperationID
				return nil
			}
			if _, err := repository.retireRefreshOperation(ctx, tx, request, "MusicBrainz configuration changed during genre catalog refresh"); err != nil {
				return err
			}
		} else if _, err := repository.retireMissingRefreshOperation(ctx, tx, request); err != nil {
			return err
		}
		_, operationID, err = repository.createRefreshOperation(ctx, tx, client, nil, identity)
		return err
	})
	if err != nil {
		return uuid.Nil, err
	}
	return operationID, nil
}

// RetireLostSetupRefresh settles a pinned request with no live delivery. It
// never replaces it: retrying an unfinished Setup requires a user action.
func (repository *GenreCatalogRepository) RetireLostSetupRefresh(ctx context.Context) (uuid.UUID, error) {
	return repository.recoverTerminalRefresh(ctx, 0, true)
}

// RecoverTerminalRefresh settles the exact lost or exhausted catalog delivery
// without changing the last accepted catalog. jobID=0 is reconnect catch-up.
func (repository *GenreCatalogRepository) RecoverTerminalRefresh(ctx context.Context, jobID int64) (uuid.UUID, error) {
	return repository.recoverTerminalRefresh(ctx, jobID, false)
}

func (repository *GenreCatalogRepository) recoverTerminalRefresh(ctx context.Context, jobID int64, setupOnly bool) (uuid.UUID, error) {
	var retiredID uuid.UUID
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("lock output admission for genre catalog recovery: %w", err)
		}
		var request GenreCatalogRefreshRequest
		if err := tx.NewRaw(`SELECT refresh_status, `+genreCatalogRefreshDetails+` FROM genre_catalog WHERE singleton=true
			AND (NOT ? OR refresh_configuration_identity IS NOT NULL)
			AND (?=0 OR refresh_job_id=?)
			AND refresh_status IN ('queued','running') FOR UPDATE`, setupOnly, jobID, jobID).Scan(ctx, request.scanFields()...); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("read genre catalog refresh request: %w", err)
		}
		active, err := genreCatalogJobActive(ctx, tx, request)
		if err != nil || active {
			return err
		}
		retiredID, err = repository.retireMissingRefreshOperation(ctx, tx, request)
		return err
	})
	if err != nil {
		return uuid.Nil, err
	}
	return retiredID, nil
}

func readSetupMusicBrainzConfiguration(ctx context.Context, tx bun.Tx) (identity string, verified bool, err error) {
	savedIdentity, err := readOptionalSetting(ctx, tx, settings.MusicBrainzConfigIdentityKey)
	if err != nil {
		return "", false, fmt.Errorf("read saved MusicBrainz configuration identity: %w", err)
	}
	verifiedAt, err := readOptionalSetting(ctx, tx, settings.MusicBrainzVerifiedAtKey)
	if err != nil {
		return "", false, fmt.Errorf("read saved MusicBrainz verification: %w", err)
	}
	if savedIdentity == nil {
		return "", false, nil
	}
	if verifiedAt == nil {
		return *savedIdentity, false, nil
	}
	_, parseErr := time.Parse(time.RFC3339Nano, *verifiedAt)
	return *savedIdentity, parseErr == nil, nil
}

// AdmitRefresh coalesces callers onto the active durable request. The request
// row and River insertion share a transaction, so neither can exist alone.
func (repository *GenreCatalogRepository) AdmitRefresh(ctx context.Context, client GenreCatalogJobEnqueuer, now time.Time, dueAt *time.Time) (int64, error) {
	if client == nil {
		return 0, fmt.Errorf("enqueue genre catalog refresh: River is unavailable")
	}
	var jobID int64
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("lock output admission gate: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock MusicBrainz configuration for genre catalog: %w", err)
		}
		var request GenreCatalogRefreshRequest
		if err := tx.NewRaw(`SELECT refresh_status, `+genreCatalogRefreshDetails+` FROM genre_catalog WHERE singleton=true FOR UPDATE`).Scan(ctx, request.scanFields()...); err != nil {
			return fmt.Errorf("read genre catalog refresh request: %w", err)
		}
		active, err := genreCatalogJobActive(ctx, tx, request)
		if err != nil {
			return fmt.Errorf("reconcile genre catalog refresh request: %w", err)
		}
		if active {
			current, err := readOptionalSetting(ctx, tx, settings.MusicBrainzConfigIdentityKey)
			if err != nil {
				return err
			}
			if request.ConfigurationIdentity != "" || request.StartedIdentity == "" || current != nil && request.StartedIdentity == *current {
				jobID = request.JobID
				return nil
			}
			if _, err := repository.retireRefreshOperation(ctx, tx, request, "MusicBrainz configuration changed during genre catalog refresh"); err != nil {
				return err
			}
		} else if _, err := repository.retireMissingRefreshOperation(ctx, tx, request); err != nil {
			return err
		}
		jobID, _, err = repository.createRefreshOperation(ctx, tx, client, dueAt, "")
		return err
	})
	if err != nil {
		return 0, err
	}
	return jobID, nil
}

// DispatchDueRefresh admits a weekly request only when its persistent deadline
// has elapsed. It does not move the deadline when a manual request is coalesced.
func (repository *GenreCatalogRepository) DispatchDueRefresh(ctx context.Context, client GenreCatalogJobEnqueuer, now time.Time, nextDue time.Time) (int64, bool, error) {
	jobID, dispatched, _, err := repository.DispatchDueRefreshWithRetired(ctx, client, now, nextDue)
	return jobID, dispatched, err
}

// DispatchDueRefreshWithRetired reports the operation retired while recovering
// a lost delivery. The caller must publish notifications only after this method
// returns successfully, which means the transaction has committed.
func (repository *GenreCatalogRepository) DispatchDueRefreshWithRetired(ctx context.Context, client GenreCatalogJobEnqueuer, now time.Time, nextDue time.Time) (int64, bool, uuid.UUID, error) {
	var jobID int64
	var retiredID uuid.UUID
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("lock output admission gate: %w", err)
		}
		if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
			if errors.Is(err, ErrCatalogDisabled) {
				return nil
			}
			return err
		}
		var dueAt *time.Time
		var request GenreCatalogRefreshRequest
		dest := append(request.scanFields(), &dueAt)
		if err := tx.NewRaw(`SELECT refresh_status, `+genreCatalogRefreshDetails+`, refresh_due_at FROM genre_catalog WHERE singleton=true FOR UPDATE`).Scan(ctx, dest...); err != nil {
			return fmt.Errorf("read genre catalog refresh request and deadline: %w", err)
		}
		active, err := genreCatalogJobActive(ctx, tx, request)
		if err != nil {
			return fmt.Errorf("reconcile genre catalog refresh request: %w", err)
		}
		if active {
			if dueAt != nil && now.Before(*dueAt) {
				return nil
			}
			if client == nil {
				return fmt.Errorf("dispatch genre catalog refresh: River is unavailable")
			}
			jobID = request.JobID
			if _, err := tx.NewRaw(`UPDATE genre_catalog SET refresh_due_at=? WHERE singleton=true`, nextDue).Exec(ctx); err != nil {
				return fmt.Errorf("advance genre catalog refresh deadline: %w", err)
			}
			return nil
		}
		retiredID, err = repository.retireMissingRefreshOperation(ctx, tx, request)
		if err != nil {
			return err
		}
		if dueAt != nil && now.Before(*dueAt) {
			return nil
		}
		if client == nil {
			return fmt.Errorf("dispatch genre catalog refresh: River is unavailable")
		}
		jobID, _, err = repository.createRefreshOperation(ctx, tx, client, &nextDue, "")
		if err != nil {
			return err
		}
		if _, err := tx.NewRaw(`UPDATE genre_catalog SET refresh_due_at=? WHERE singleton=true`, nextDue).Exec(ctx); err != nil {
			return fmt.Errorf("advance genre catalog refresh deadline: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, false, uuid.Nil, err
	}
	return jobID, jobID != 0, retiredID, nil
}

func (repository *GenreCatalogRepository) retireMissingRefreshOperation(ctx context.Context, tx bun.Tx, request GenreCatalogRefreshRequest) (uuid.UUID, error) {
	return repository.retireRefreshOperation(ctx, tx, request, "Genre catalog refresh delivery was lost")
}

func (repository *GenreCatalogRepository) retireRefreshOperation(ctx context.Context, tx bun.Tx, request GenreCatalogRefreshRequest, message string) (uuid.UUID, error) {
	if request.OperationID == uuid.Nil || (request.Status != "queued" && request.Status != "running") {
		return uuid.Nil, nil
	}
	result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed', stage='failed', safe_error=?, finished_at=now(), updated_at=now() WHERE id=? AND kind='refresh_genre_catalog_v1' AND state IN ('queued','running') AND attempt=1 AND river_job_id=?`), message, request.OperationID, request.JobID).Exec(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("retire missing genre catalog operation: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return uuid.Nil, err
	}
	result, err = tx.NewRaw(`UPDATE genre_catalog SET refresh_status='finished',
		last_attempt_at=COALESCE(last_attempt_at, now()), last_error=?
		WHERE singleton=true AND refresh_operation_id=? AND refresh_job_id=? AND refresh_status=?`,
		message, request.OperationID, request.JobID, request.Status).Exec(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("finish missing genre catalog request: %w", err)
	}
	if err := requireGenreCatalogRefreshUpdate(result); err != nil {
		return uuid.Nil, err
	}
	if count == 1 {
		return request.OperationID, nil
	}
	return uuid.Nil, nil
}

// createRefreshOperation persists the operation, River delivery, and durable
// singleton request together. The caller holds the singleton row lock.
func (repository *GenreCatalogRepository) createRefreshOperation(
	ctx context.Context, tx bun.Tx, client GenreCatalogJobEnqueuer, dueAt *time.Time, identity string,
) (int64, uuid.UUID, error) {
	if repository.operations == nil {
		return 0, uuid.Nil, fmt.Errorf("genre catalog operation repository is unavailable")
	}
	if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
		return 0, uuid.Nil, err
	}
	operation := &Operation{ID: uuid.New(), Kind: "refresh_genre_catalog_v1", State: "queued", Stage: "queued", InputSnapshot: json.RawMessage(`{}`), Attempt: 1}
	if err := repository.operations.CreateOperationWith(ctx, tx, operation); err != nil {
		return 0, uuid.Nil, err
	}
	result, err := client.InsertTx(ctx, tx.Tx, GenreCatalogRefreshArgs{OperationID: operation.ID}, nil)
	if err != nil {
		return 0, uuid.Nil, fmt.Errorf("enqueue genre catalog refresh: %w", err)
	}
	jobID := result.Job.ID
	if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET river_job_id=? WHERE id=?`), jobID, operation.ID).Exec(ctx); err != nil {
		return 0, uuid.Nil, fmt.Errorf("bind genre catalog operation delivery: %w", err)
	}
	updated, err := tx.NewRaw(`UPDATE genre_catalog SET refresh_status='queued', refresh_job_id=?, refresh_operation_id=?,
		refresh_token=?, refresh_configuration_identity=NULLIF(?, ''), refresh_started_identity=NULL,
		refresh_due_at=COALESCE(refresh_due_at, ?)
		WHERE singleton=true AND refresh_status IN ('idle','finished')`,
		jobID, operation.ID, uuid.NewString(), identity, dueAt).Exec(ctx)
	if err != nil {
		return 0, uuid.Nil, fmt.Errorf("persist genre catalog refresh request: %w", err)
	}
	if err := requireGenreCatalogRefreshUpdate(updated); err != nil {
		return 0, uuid.Nil, err
	}
	return jobID, operation.ID, nil
}

// An unexpected miss after locking the singleton must roll back any paired
// operation/River changes rather than leaving the two lifecycle records split.
func requireGenreCatalogRefreshUpdate(result sql.Result) error {
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("locked genre catalog refresh was not updated")
	}
	return nil
}

func genreCatalogJobActive(ctx context.Context, tx bun.Tx, request GenreCatalogRefreshRequest) (bool, error) {
	if request.Status != "queued" && request.Status != "running" || request.JobID <= 0 {
		return false, nil
	}
	var active bool
	err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM operation o JOIN river_job j ON j.id=o.river_job_id
		WHERE o.id=? AND o.kind='refresh_genre_catalog_v1' AND o.state IN ('queued','running')
			AND o.attempt=1 AND o.river_job_id=? AND j.kind='genre_catalog_refresh_v1'
			AND j.args->>'operation_id'=o.id::text AND j.state IN ('available','pending','running','retryable','scheduled')
	)`, request.OperationID, request.JobID).Scan(ctx, &active)
	if err != nil {
		return false, fmt.Errorf("read River genre catalog job: %w", err)
	}
	return active, nil
}

// ClaimRefresh rotates the delivery token on every attempt; duplicate or stale
// workers therefore cannot publish or fail the current job.
func (repository *GenreCatalogRepository) ClaimRefresh(ctx context.Context, jobID int64) (string, bool, error) {
	token := uuid.NewString()
	var claimed bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock MusicBrainz configuration for genre catalog delivery: %w", err)
		}
		identity, err := readOptionalSetting(ctx, tx, settings.MusicBrainzConfigIdentityKey)
		if err != nil {
			return err
		}
		var operationID uuid.UUID
		if err := tx.NewRaw(`SELECT refresh_operation_id FROM genre_catalog
			WHERE singleton=true AND refresh_job_id=? AND refresh_status IN ('queued','running') FOR UPDATE`, jobID).Scan(ctx, &operationID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("read genre catalog operation: %w", err)
		}
		result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='running', stage='refreshing', started_at=COALESCE(started_at, now()), updated_at=now() WHERE id=? AND kind='refresh_genre_catalog_v1' AND state IN ('queued','running') AND attempt=1 AND river_job_id=?`), operationID, jobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("claim genre catalog operation: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return nil
		}
		result, err = tx.NewRaw(`UPDATE genre_catalog SET refresh_token=?, refresh_status='running', refresh_started_identity=?
			WHERE singleton=true AND refresh_job_id=? AND refresh_operation_id=?
			AND refresh_status IN ('queued','running')`, token, identity, jobID, operationID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("claim genre catalog refresh: %w", err)
		}
		if err := requireGenreCatalogRefreshUpdate(result); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return token, claimed, nil
}

func (repository *GenreCatalogRepository) BeginClaimedRefresh(ctx context.Context, jobID int64, token, identity string, at time.Time) (bool, error) {
	result, err := repository.db.NewRaw(`UPDATE genre_catalog SET configuration_identity=?, last_attempt_at=?,
		refresh_started_identity=?
		WHERE singleton=true AND refresh_job_id=? AND refresh_token=? AND refresh_status='running'`,
		identity, at, identity, jobID, token).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("begin genre catalog refresh: %w", err)
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// ReplaceFenced atomically publishes only the currently claimed delivery and
// matching provider configuration. Completion is retained for duplicate jobs.
func (repository *GenreCatalogRepository) ReplaceFenced(ctx context.Context, jobID int64, token, identity string, items json.RawMessage, at time.Time) (bool, error) {
	var replaced bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("replace genre catalog: lock configuration: %w", err)
		}
		var currentIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &currentIdentity); err != nil {
			return fmt.Errorf("replace genre catalog: read current configuration: %w", err)
		}
		if currentIdentity != identity {
			return nil
		}
		var operationID uuid.UUID
		var pinnedIdentity string
		if err := tx.NewRaw(`SELECT refresh_operation_id, COALESCE(refresh_configuration_identity, '')
			FROM genre_catalog WHERE singleton=true AND refresh_job_id=?
			AND refresh_token=? AND refresh_status='running'
			AND configuration_identity=? FOR UPDATE`, jobID, token, identity).Scan(ctx, &operationID, &pinnedIdentity); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("read genre catalog operation: %w", err)
		}
		if pinnedIdentity != "" {
			_, verified, err := readSetupMusicBrainzConfiguration(ctx, tx)
			if err != nil {
				return err
			}
			if pinnedIdentity != identity || !verified {
				return nil
			}
		}
		result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='succeeded', stage='finished', finished_at=?, updated_at=?, safe_error=NULL WHERE id=? AND kind='refresh_genre_catalog_v1' AND state='running' AND attempt=1 AND river_job_id=?`), at, at, operationID, jobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("complete genre catalog operation: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return nil
		}
		result, err = tx.NewRaw(`UPDATE genre_catalog SET items=?::jsonb, updated_at=?, last_error=NULL,
			published_configuration_identity=?, refresh_status='finished'
			WHERE singleton=true AND refresh_job_id=? AND refresh_token=?
			AND refresh_status='running' AND refresh_operation_id=? AND configuration_identity=?`,
			string(normalizeGenreCatalogItems(items)), at, identity, jobID, token, operationID, identity).Exec(ctx)
		if err != nil {
			return fmt.Errorf("replace genre catalog: %w", err)
		}
		if err := requireGenreCatalogRefreshUpdate(result); err != nil {
			return err
		}
		replaced = true
		return nil
	})
	return replaced, err
}

type genreCatalogFailureFactsKey struct{}

// WithGenreCatalogFailureFacts carries bounded failure facts to the catalog transaction.
func WithGenreCatalogFailureFacts(ctx context.Context, facts deliverydiagnostic.Facts) context.Context {
	return context.WithValue(ctx, genreCatalogFailureFactsKey{}, facts.Safe())
}

func (repository *GenreCatalogRepository) RecordFailureFenced(ctx context.Context, jobID int64, token, identity string, at time.Time, message string) (bool, error) {
	facts, _ := ctx.Value(genreCatalogFailureFactsKey{}).(deliverydiagnostic.Facts)
	facts.FillMissing(deliverydiagnostic.Facts{Reason: "reason_unknown", Impact: deliverydiagnostic.ImpactFailed})
	var recorded, diagnosticWritten bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var operationID uuid.UUID
		if err := tx.NewRaw(`SELECT refresh_operation_id FROM genre_catalog
			WHERE singleton=true AND refresh_job_id=? AND refresh_token=? AND refresh_status='running' FOR UPDATE`, jobID, token).Scan(ctx, &operationID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("read genre catalog operation: %w", err)
		}
		result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed', stage='failed', safe_error=?, finished_at=?, updated_at=? WHERE id=? AND kind='refresh_genre_catalog_v1' AND state='running' AND attempt=1 AND river_job_id=?`), message, at, at, operationID, jobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail genre catalog operation: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return nil
		}
		result, err = tx.NewRaw(`UPDATE genre_catalog SET last_attempt_at=?, last_error=?, refresh_status='finished'
			WHERE singleton=true AND refresh_job_id=? AND refresh_token=? AND refresh_operation_id=? AND refresh_status='running'`,
			at, message, jobID, token, operationID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("record failed genre catalog refresh: %w", err)
		}
		if err := requireGenreCatalogRefreshUpdate(result); err != nil {
			return err
		}
		diagnosticWritten, err = writeTerminalOperationDiagnosticTx(ctx, tx.Tx,
			OperationDiagnosticOwner{OperationID: operationID, OperationAttempt: 1}, jobID, facts)
		if err != nil {
			return err
		}
		recorded = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if diagnosticWritten {
		deliverydiagnostic.ReportCommittedFailure(ctx, facts)
	}
	return recorded, nil
}
