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
	"github.com/uptrace/bun"
)

const MandatoryArtistSearchMaxAttempts = 3

var (
	ErrMandatoryArtistSearchTooEarly        = errors.New("mandatory artist search retry is not due")
	ErrMandatoryArtistSearchExhausted       = errors.New("mandatory artist search attempt budget exhausted")
	ErrMandatoryArtistSearchAlreadyReserved = errors.New("mandatory artist search attempt already reserved for this execution")
	ErrMandatoryArtistSearchExpired         = errors.New("mandatory artist search execution claim expired")
	ErrMandatoryArtistSearchStale           = errors.New("mandatory artist search execution is stale")
	ErrMandatoryArtistSearchDeliveryChanged = fmt.Errorf("%w: delivery claim changed", ErrMandatoryArtistSearchStale)
	errMandatoryArtistSearchBusy            = errors.New("mandatory artist search operation changed during reservation")
	errMandatoryArtistSearchDispatchRace    = errors.New("matching parent delivery changed during mandatory artist search")
)

// MandatoryArtistSearchBudget is the durable upstream request budget of an
// automatic matching run's initial artist search.
type MandatoryArtistSearchBudget struct {
	Attempts int
	RetryAt  *time.Time

	// Only the delivery that read this snapshot may undo its unsent charge.
	fence            ProviderDeliveryFence
	lastChargedEpoch *int64
}

// ClaimMandatoryArtistSearchDelivery starts only the exact current owned
// search. Proving that matching still owns the request precedes any write.
func (repository *ProviderCacheRepository) ClaimMandatoryArtistSearchDelivery(ctx context.Context, id uuid.UUID, attempt int, jobID int64) (ProviderDeliveryFence, ProviderSource, error) {
	var fence ProviderDeliveryFence
	var source ProviderSource
	err := runLiveMandatoryArtistSearchTx(ctx, repository.db, func(ctx context.Context, tx bun.Tx, retry *mandatoryArtistSearchRetry) error {
		fence, source = ProviderDeliveryFence{}, ProviderSource{}
		scope, err := retry.observe(ctx, tx, id)
		if err != nil {
			return err
		}
		if scope == nil || scope.Outcome.Valid || !scope.parentActive() {
			return ErrMandatoryArtistSearchStale
		}
		child := scope.Operation
		if !matchesMandatoryArtistSearchDelivery(child, attempt, jobID) {
			return ErrMandatoryArtistSearchDeliveryChanged
		}
		if scope.claimLive() {
			return nil
		}
		var epoch int64
		var live bool
		err = tx.NewRaw(operationWriteReturningSQL(`UPDATE operation SET state='running', stage='fetching_provider',
			started_at=COALESCE(started_at,clock_timestamp()), updated_at=clock_timestamp(),
			provider_delivery_claimed_at=clock_timestamp(), provider_execution_epoch=provider_execution_epoch+1`+
			mandatoryArtistSearchCASWhere+`
			AND (provider_delivery_claimed_at IS NULL OR provider_delivery_claimed_at < clock_timestamp() - interval '5 minutes')`, "provider_execution_epoch, provider_delivery_claimed_at >= clock_timestamp() - interval '5 minutes' AS live, id", "provider_execution_epoch, live"),
			mandatoryArtistSearchCASArgs(child)...).Scan(ctx, &epoch, &live)
		if errors.Is(err, sql.ErrNoRows) {
			if err := scope.refreshChild(ctx, tx); err != nil {
				return err
			}
			if !matchesMandatoryArtistSearchDelivery(scope.Operation, attempt, jobID) ||
				(!scope.claimLive() && scope.Operation.ProviderExecutionEpoch != child.ProviderExecutionEpoch) {
				return ErrMandatoryArtistSearchDeliveryChanged
			}
			return nil // No new fence: this observation lost to another writer.
		}
		if err != nil {
			return fmt.Errorf("claim mandatory artist search delivery: %w", err)
		}
		if !live {
			return ErrMandatoryArtistSearchExpired
		}
		if err := scope.confirmDelivery(ctx, tx); err != nil {
			return err
		}
		fence = ProviderDeliveryFence{OperationID: id, Attempt: attempt, RiverJobID: jobID, ExecutionEpoch: epoch}
		source = scope.Source
		return nil
	})
	if err != nil {
		return ProviderDeliveryFence{}, ProviderSource{}, err
	}
	return fence, source, nil
}

// ReadMandatoryArtistSearchBudget returns nil only for unrelated provider work.
// An owned operation that has lost its matching authority returns a stale error.
func (repository *ProviderCacheRepository) ReadMandatoryArtistSearchBudget(ctx context.Context, fence ProviderDeliveryFence) (*MandatoryArtistSearchBudget, error) {
	if !validMandatoryArtistSearchFence(fence) {
		return nil, ErrMandatoryArtistSearchStale
	}
	var budget *MandatoryArtistSearchBudget
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		scope, err := observeMandatoryArtistSearchCapture(ctx, tx, fence.OperationID)
		if err != nil || scope == nil {
			return err
		}
		if err := scope.validateDelivery(fence); err != nil {
			return err
		}
		budget = &MandatoryArtistSearchBudget{
			Attempts:         scope.Operation.MandatoryArtistSearchAttempts,
			RetryAt:          scope.Operation.MandatoryArtistSearchRetryAt,
			fence:            fence,
			lastChargedEpoch: scope.Operation.MandatoryArtistSearchLastChargedEpoch,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return budget, nil
}

// ReserveMandatoryArtistSearchAttempt charges the exact execution immediately
// before its upstream request. The transaction ends before the caller can send.
func (repository *ProviderCacheRepository) ReserveMandatoryArtistSearchAttempt(ctx context.Context, fence ProviderDeliveryFence) (int, error) {
	var attempts int
	err := runLiveMandatoryArtistSearchTx(ctx, repository.db, func(ctx context.Context, tx bun.Tx, retry *mandatoryArtistSearchRetry) error {
		scope, err := retry.observe(ctx, tx, fence.OperationID)
		if err != nil {
			return err
		}
		if scope == nil {
			return ErrMandatoryArtistSearchStale
		}
		if err := scope.validateReservation(fence); err != nil {
			return err
		}
		child := scope.Operation
		var live bool
		err = tx.NewRaw(operationWriteReturningSQL(`UPDATE operation SET mandatory_artist_search_attempts=mandatory_artist_search_attempts+1,
			mandatory_artist_search_last_charged_epoch=provider_execution_epoch, updated_at=clock_timestamp()`+
			mandatoryArtistSearchCASWhere+`
			AND provider_delivery_claimed_at >= clock_timestamp() - interval '5 minutes'
			AND (mandatory_artist_search_retry_at IS NULL OR mandatory_artist_search_retry_at <= clock_timestamp())`, "mandatory_artist_search_attempts, provider_delivery_claimed_at >= clock_timestamp() - interval '5 minutes' AS live, id", "mandatory_artist_search_attempts, live"),
			mandatoryArtistSearchCASArgs(child)...).Scan(ctx, &attempts, &live)
		if errors.Is(err, sql.ErrNoRows) {
			if err := scope.refreshChild(ctx, tx); err != nil {
				return err
			}
			if err := scope.validateDelivery(fence); err != nil {
				return err
			}
			if scope.chargedInEpoch(fence.ExecutionEpoch) {
				return ErrMandatoryArtistSearchAlreadyReserved
			}
			return errMandatoryArtistSearchBusy
		}
		if err != nil {
			return fmt.Errorf("reserve mandatory artist search attempt: %w", err)
		}
		// The WHERE check can precede a wait on a row locker that doesn't
		// change the row. Roll back the debit if the lease expired waiting.
		if !live {
			return ErrMandatoryArtistSearchExpired
		}
		if err := scope.confirmDelivery(ctx, tx); err != nil {
			return err
		}
		// A disable during the row-lock wait must roll back the debit.
		return CheckCatalogEnabled(ctx, tx, "musicbrainz")
	})
	if err != nil {
		return 0, err
	}
	return attempts, nil
}

// DeferMandatoryArtistSearch stores a monotonic deadline and releases the exact
// claim for a River snooze without completing any matching dependency. This
// also covers a provider cooldown that prevented a reservation in this epoch.
func (repository *ProviderCacheRepository) DeferMandatoryArtistSearch(ctx context.Context, fence ProviderDeliveryFence, attempts int, retryAt time.Time) (bool, error) {
	return repository.deferMandatoryArtistSearch(ctx, fence, attempts, retryAt, nil)
}

func (repository *ProviderCacheRepository) deferMandatoryArtistSearch(ctx context.Context, fence ProviderDeliveryFence, attempts int, retryAt time.Time, unsent *MandatoryArtistSearchBudget) (bool, error) {
	if attempts < 0 || attempts > MandatoryArtistSearchMaxAttempts || retryAt.IsZero() {
		return false, errors.New("defer mandatory artist search: invalid attempt count or retry time")
	}
	if !validMandatoryArtistSearchFence(fence) {
		return false, ErrMandatoryArtistSearchStale
	}
	var released bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		scope, err := observeMandatoryArtistSearchCapture(ctx, tx, fence.OperationID)
		if err != nil || scope == nil {
			return err
		}
		if err := scope.validateDelivery(fence); err != nil {
			return err
		}
		child := scope.Operation
		if child.MandatoryArtistSearchAttempts != attempts {
			return nil
		}
		var epoch int64
		var live bool
		chargedEpoch := child.MandatoryArtistSearchLastChargedEpoch
		if unsent != nil {
			if unsent.fence != fence || !scope.chargedInEpoch(fence.ExecutionEpoch) || attempts != unsent.Attempts+1 {
				return ErrMandatoryArtistSearchDeliveryChanged
			}
			attempts, chargedEpoch = unsent.Attempts, unsent.lastChargedEpoch
		}
		args := append([]any{retryAt, attempts, chargedEpoch}, mandatoryArtistSearchCASArgs(child)...)
		args = append(args, child.ProviderDeliveryClaimedAt)
		err = tx.NewRaw(operationWriteReturningSQL(`UPDATE operation SET mandatory_artist_search_retry_at=GREATEST(mandatory_artist_search_retry_at, ?::timestamptz),
			mandatory_artist_search_attempts=?, mandatory_artist_search_last_charged_epoch=?,
			provider_delivery_claimed_at=NULL, provider_execution_epoch=provider_execution_epoch+1, updated_at=clock_timestamp()`+
			mandatoryArtistSearchCASWhere+`
			AND provider_delivery_claimed_at >= clock_timestamp() - interval '5 minutes'`, "provider_execution_epoch, ?::timestamptz >= clock_timestamp() - interval '5 minutes' AS live, id", "provider_execution_epoch, live"),
			args...).Scan(ctx, &epoch, &live)
		if errors.Is(err, sql.ErrNoRows) {
			if err := scope.refreshChild(ctx, tx); err != nil {
				return err
			}
			// A still-live fence with a different observation is busy, not
			// confirmation that the retry deadline was saved.
			return scope.validateDelivery(fence)
		}
		if err != nil {
			return fmt.Errorf("defer mandatory artist search: %w", err)
		}
		if !live {
			return ErrMandatoryArtistSearchExpired
		}
		released = true
		return scope.confirm(ctx, tx)
	})
	return released && err == nil, err
}

func validMandatoryArtistSearchFence(fence ProviderDeliveryFence) bool {
	return fence.OperationID != uuid.Nil && fence.Attempt > 0 && fence.RiverJobID > 0 && fence.ExecutionEpoch > 0
}

type mandatoryArtistSearchScope struct {
	Revision          int64
	AuthorityRevision int64
	retryDelivery     bool
	Operation         *Operation
	RunID             uuid.UUID
	ParentID          uuid.UUID
	RunState          string
	ParentState       string
	ParentAttempt     int
	ParentStage       string
	Source            ProviderSource
	Outcome           sql.NullString
	Receipt           sql.NullString
	Now               time.Time
}

// Compare the authority before our first write, even if a provisional edge
// or wake has already advanced the revision in this transaction.
func (scope *mandatoryArtistSearchScope) confirm(ctx context.Context, tx bun.Tx) error {
	matched, err := scope.confirmRevision(ctx, tx)
	if err != nil {
		return err
	}
	if !matched {
		return ErrMandatoryArtistSearchStale
	}
	return nil
}

func (scope *mandatoryArtistSearchScope) confirmRevision(ctx context.Context, tx bun.Tx) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE artist_search_revision
		SET revision=revision+1, last_writer=pg_current_xact_id(), base_revision=?
		WHERE run_id=? AND CASE WHEN last_writer=pg_current_xact_id()
			THEN base_revision ELSE revision END=?`, scope.Revision, scope.RunID, scope.Revision)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n > 1 {
		return false, errors.Join(ErrMandatoryArtistSearchStale, err)
	}
	return n == 1, nil
}

// Recovery and other direct callers retain strict revision semantics. Only a
// live retryable transaction can use dispatch-only changes to justify a retry.
func (scope *mandatoryArtistSearchScope) confirmDelivery(ctx context.Context, tx bun.Tx) error {
	if !scope.retryDelivery {
		return scope.confirm(ctx, tx)
	}
	matched, err := scope.confirmRevision(ctx, tx)
	if err != nil || matched {
		return err
	}
	var authorityRevision int64
	// Our provisional writes can advance the full (hard) revision, but never
	// delivery_bumps. Compare the authority as it was before those writes.
	err = tx.NewRaw(`SELECT (CASE WHEN last_writer=pg_current_xact_id() THEN base_revision ELSE revision END)
		- delivery_bumps FROM artist_search_revision WHERE run_id=?`, scope.RunID).Scan(ctx, &authorityRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMandatoryArtistSearchStale
	}
	if err != nil {
		return fmt.Errorf("classify mandatory artist search revision miss: %w", err)
	}
	if authorityRevision != scope.AuthorityRevision {
		return ErrMandatoryArtistSearchStale
	}
	return errMandatoryArtistSearchDispatchRace
}

// Keep the first authority observation across rolled back attempts: a fresh
// read must not accept true displacement (even if it cycles back) or claim a
// replacement epoch. The full scope and lease are still re-read every time.
type mandatoryArtistSearchRetry struct {
	runID             uuid.UUID
	parentID          uuid.UUID
	authorityRevision int64
	epoch             int64
}

func (retry *mandatoryArtistSearchRetry) observe(ctx context.Context, tx bun.Tx, id uuid.UUID) (*mandatoryArtistSearchScope, error) {
	scope, err := observeMandatoryArtistSearchCapture(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if retry.runID != uuid.Nil {
		if scope == nil || scope.RunID != retry.runID || scope.ParentID != retry.parentID ||
			scope.AuthorityRevision != retry.authorityRevision {
			return nil, ErrMandatoryArtistSearchStale
		}
		if scope.Operation.ProviderExecutionEpoch != retry.epoch {
			return nil, ErrMandatoryArtistSearchDeliveryChanged
		}
	} else if scope != nil {
		*retry = mandatoryArtistSearchRetry{
			runID: scope.RunID, parentID: scope.ParentID, authorityRevision: scope.AuthorityRevision,
			epoch: scope.Operation.ProviderExecutionEpoch,
		}
	}
	if scope != nil {
		scope.retryDelivery = true
	}
	return scope, nil
}

func runLiveMandatoryArtistSearchTx(ctx context.Context, db bun.IDB, run func(context.Context, bun.Tx, *mandatoryArtistSearchRetry) error) error {
	var retry mandatoryArtistSearchRetry
	return retryProviderDBRollback(ctx, func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return run(ctx, tx, &retry)
		})
	})
}

const mandatoryArtistSearchCASWhere = ` WHERE ` + mandatoryArtistSearchCAS
const mandatoryArtistSearchCAS = `id=? AND mandatory_artist_search AND kind=? AND state=? AND stage=?
		AND input_snapshot=?::jsonb AND provider_source_id=? AND provider_configuration_identity=? AND provider_cache_key=?
		AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND provider_delivery_claimed_at IS NOT DISTINCT FROM ?
		AND mandatory_artist_search_attempts=?
		AND mandatory_artist_search_last_charged_epoch IS NOT DISTINCT FROM ?
		AND mandatory_artist_search_retry_at IS NOT DISTINCT FROM ?`

func mandatoryArtistSearchCASArgs(child *Operation) []any {
	return []any{
		child.ID, child.Kind, child.State, child.Stage,
		string(child.InputSnapshot), child.ProviderSourceID, child.ProviderConfigurationIdentity, child.ProviderCacheKey,
		child.Attempt, child.RiverJobID, child.ProviderExecutionEpoch, child.ProviderDeliveryClaimedAt,
		child.MandatoryArtistSearchAttempts, child.MandatoryArtistSearchLastChargedEpoch, child.MandatoryArtistSearchRetryAt,
	}
}

func matchesMandatoryArtistSearchDelivery(child *Operation, attempt int, jobID int64) bool {
	return child.Attempt == attempt && child.RiverJobID != nil && *child.RiverJobID == jobID &&
		(child.State == "queued" || child.State == "running")
}

func (scope *mandatoryArtistSearchScope) claimLive() bool {
	claimedAt := scope.Operation.ProviderDeliveryClaimedAt
	return claimedAt != nil && !claimedAt.Before(scope.Now.Add(-5*time.Minute))
}

func (scope *mandatoryArtistSearchScope) chargedInEpoch(epoch int64) bool {
	charged := scope.Operation.MandatoryArtistSearchLastChargedEpoch
	return charged != nil && *charged == epoch
}

func (scope *mandatoryArtistSearchScope) validateDelivery(fence ProviderDeliveryFence) error {
	child := scope.Operation
	if scope.Outcome.Valid || !scope.parentActive() {
		return ErrMandatoryArtistSearchStale
	}
	if child.ID != fence.OperationID || !matchesMandatoryArtistSearchDelivery(child, fence.Attempt, fence.RiverJobID) ||
		child.ProviderExecutionEpoch != fence.ExecutionEpoch || child.ProviderDeliveryClaimedAt == nil {
		return ErrMandatoryArtistSearchDeliveryChanged
	}
	if !scope.claimLive() {
		return ErrMandatoryArtistSearchExpired
	}
	return nil
}

func (scope *mandatoryArtistSearchScope) validateReservation(fence ProviderDeliveryFence) error {
	if err := scope.validateDelivery(fence); err != nil {
		return err
	}
	receipt, err := acceptedMandatoryArtistSearch(scope)
	if err != nil {
		return err
	}
	child := scope.Operation
	switch {
	case receipt != nil || scope.chargedInEpoch(fence.ExecutionEpoch):
		return ErrMandatoryArtistSearchAlreadyReserved
	case child.MandatoryArtistSearchAttempts >= MandatoryArtistSearchMaxAttempts:
		return ErrMandatoryArtistSearchExhausted
	case child.MandatoryArtistSearchRetryAt != nil && child.MandatoryArtistSearchRetryAt.After(scope.Now):
		return ErrMandatoryArtistSearchTooEarly
	default:
		return nil
	}
}

// A lost CAS is classified in a new statement: the original observation can
// predate a concurrent child writer.
func (scope *mandatoryArtistSearchScope) refreshChild(ctx context.Context, tx bun.Tx) error {
	before := scope.Operation
	child, err := readMandatoryArtistSearchChild(ctx, tx, before.ID)
	if err != nil {
		return err
	}
	if !child.MandatoryArtistSearch || child.Kind != before.Kind ||
		child.ProviderSourceID == nil || *child.ProviderSourceID != *before.ProviderSourceID ||
		child.ProviderConfigurationIdentity == nil || *child.ProviderConfigurationIdentity != *before.ProviderConfigurationIdentity ||
		child.ProviderCacheKey == nil || *child.ProviderCacheKey != *before.ProviderCacheKey ||
		string(child.InputSnapshot) != string(before.InputSnapshot) {
		return ErrMandatoryArtistSearchStale
	}
	scope.Operation = child
	return scope.readClock(ctx, tx)
}

func (scope *mandatoryArtistSearchScope) readClock(ctx context.Context, tx bun.Tx) error {
	if err := tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &scope.Now); err != nil {
		return fmt.Errorf("read mandatory artist search clock: %w", err)
	}
	return nil
}

func (scope *mandatoryArtistSearchScope) parentActive() bool {
	return (scope.ParentState == "queued" || scope.ParentState == "running") &&
		(scope.RunState == "queued" || scope.RunState == "running" || scope.RunState == "waiting_provider")
}

func readMandatoryArtistSearchChild(ctx context.Context, tx bun.Tx, operationID uuid.UUID) (*Operation, error) {
	child := new(Operation)
	query := tx.NewSelect().Model(child).ColumnExpr("operation.*").Where("id=?", operationID)
	if err := query.Scan(ctx); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMandatoryArtistSearchStale
	} else if err != nil {
		return nil, fmt.Errorf("read mandatory artist search operation: %w", err)
	}
	return child, nil
}

// nil, nil means unrelated; a marked child never falls through as unrelated.
func observeMandatoryArtistSearchCapture(ctx context.Context, tx bun.Tx, operationID uuid.UUID) (*mandatoryArtistSearchScope, error) {
	var mandatory bool
	if err := tx.NewRaw(`SELECT mandatory_artist_search FROM operation WHERE id=?`, operationID).Scan(ctx, &mandatory); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMandatoryArtistSearchStale
	} else if err != nil {
		return nil, fmt.Errorf("classify mandatory artist search operation: %w", err)
	}
	if !mandatory {
		return nil, nil
	}
	var owners []uuid.UUID
	if err := tx.NewRaw(`SELECT run_id FROM matching_acquisition
		WHERE intent_version=2 AND intent->'initial_provider_inputs'->0->>'kind'='provider_artist_search'
		AND intent->'initial_provider_inputs'->0->>'operation_id'=?`, operationID.String()).Scan(ctx, &owners); err != nil {
		return nil, fmt.Errorf("find mandatory artist search owner: %w", err)
	}
	if len(owners) != 1 {
		return nil, ErrMandatoryArtistSearchStale
	}
	scope := &mandatoryArtistSearchScope{RunID: owners[0]}
	if err := tx.NewRaw(`SELECT revision, revision-delivery_bumps FROM artist_search_revision WHERE run_id=?`,
		scope.RunID).Scan(ctx, &scope.Revision, &scope.AuthorityRevision); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMandatoryArtistSearchStale
	} else if err != nil {
		return nil, err
	}
	source, err := readCurrentArtistSource(ctx, tx, false)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return nil, ErrMandatoryArtistSearchStale
	}
	if err != nil {
		return nil, fmt.Errorf("read mandatory artist search source: %w", err)
	}
	scope.Source = source
	child, err := readMandatoryArtistSearchChild(ctx, tx, operationID)
	if err != nil {
		return nil, err
	}
	if !child.MandatoryArtistSearch || child.Kind != "provider_artist_search" || child.ProviderSourceID == nil ||
		*child.ProviderSourceID != source.ID || child.ProviderConfigurationIdentity == nil ||
		*child.ProviderConfigurationIdentity != source.ConfigurationIdentity || child.ProviderCacheKey == nil {
		return nil, ErrMandatoryArtistSearchStale
	}
	var page struct {
		SchemaVersion int    `json:"schema_version"`
		Query         string `json:"query"`
		Offset        int    `json:"offset"`
		Limit         int    `json:"limit"`
	}
	if json.Unmarshal(child.InputSnapshot, &page) != nil || page.SchemaVersion != 1 || strings.TrimSpace(page.Query) == "" ||
		page.Offset != 0 || page.Limit < 1 || page.Limit > 100 ||
		*child.ProviderCacheKey != fmt.Sprintf("artist-search:0:%d:%s", page.Limit, strings.TrimSpace(page.Query)) {
		return nil, ErrMandatoryArtistSearchStale
	}
	scope.Operation = child
	if err := tx.NewRaw(`SELECT operation_id FROM matching_run WHERE id=?`, scope.RunID).Scan(ctx, &scope.ParentID); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMandatoryArtistSearchStale
	} else if err != nil {
		return nil, fmt.Errorf("find mandatory artist search parent: %w", err)
	}
	if err := tx.NewRaw(`SELECT state, attempt, stage FROM operation WHERE id=? AND kind='matching_evaluation_v1'`, scope.ParentID).Scan(ctx, &scope.ParentState, &scope.ParentAttempt, &scope.ParentStage); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMandatoryArtistSearchStale
	} else if err != nil {
		return nil, fmt.Errorf("read mandatory artist search parent: %w", err)
	}
	var version int
	err = tx.NewRaw(`SELECT run.fence_version, run.state
		FROM matching_run run JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
		WHERE run.id=? AND run.operation_id=? AND run.quiesced_at IS NULL
			AND run.state IN ('queued','running','waiting_provider','failed')
			AND run.provider_source_id=? AND run.provider_configuration_identity=?
			AND run.immutable_plan->>'intent'='automatic_artist_acquisition' AND run.immutable_plan->>'mode'='automatic'
			AND run.immutable_plan->'query_descriptor'=?::jsonb
			AND acquisition.intent_version=2 AND acquisition.revision=0 AND acquisition.current_phase='admitted'
			AND jsonb_typeof(acquisition.intent->'layout_target')='object'
			AND acquisition.intent->'query_descriptor'=?::jsonb
			AND acquisition.intent->'initial_provider_inputs'=jsonb_build_array(jsonb_build_object(
				'operation_id',?::text,'kind',?::text,'cache_key',?::text,'input',?::jsonb))
			AND EXISTS (SELECT 1 FROM matching_acquisition_phase phase
				WHERE phase.run_id=run.id AND phase.revision=0 AND phase.phase='admitted'
					AND phase.output->>'canonical_mode'='canonical_artist_v1')`,
		scope.RunID, scope.ParentID, source.ID, source.ConfigurationIdentity,
		string(child.InputSnapshot), string(child.InputSnapshot), child.ID.String(), child.Kind,
		*child.ProviderCacheKey, string(child.InputSnapshot)).Scan(ctx, &version, &scope.RunState)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMandatoryArtistSearchStale
	}
	if err != nil {
		return nil, fmt.Errorf("read frozen mandatory artist search authority: %w", err)
	}
	if version == 2 {
		if err := checkMatchingRunFence(ctx, tx, scope.RunID, 2, false, false, true, nil, false); err != nil {
			if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, ErrMatchingTargetNeedsRefresh) {
				return nil, ErrMandatoryArtistSearchStale
			}
			return nil, err
		}
	} else if version != 1 {
		return nil, ErrMandatoryArtistSearchStale
	}
	var current bool
	if err := tx.NewRaw(`SELECT count(*)=1 AND bool_and(
			generation.current_run_id IS NOT DISTINCT FROM target.run_id
			AND generation.high_water IS NOT DISTINCT FROM target.target_generation
			AND (target.reconciliation_generation IS NULL OR generation.requested_generation=target.reconciliation_generation)
			AND current_group.revision IS NOT DISTINCT FROM target.captured_group_revision
			AND COALESCE(authority.mode,'automatic')='automatic'
			AND COALESCE(authority.revision,0)=target.authority_revision)
		FROM matching_run_target target
		LEFT JOIN incoming_matching_generation generation ON generation.group_id=target.group_id
		LEFT JOIN incoming_group current_group ON current_group.id=target.group_id
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=target.group_id
		WHERE target.run_id=?`, scope.RunID).Scan(ctx, &current); err != nil {
		return nil, fmt.Errorf("validate mandatory artist search target: %w", err)
	}
	if !current {
		return nil, ErrMandatoryArtistSearchStale
	}
	query := `SELECT terminal_outcome, accepted_artist_response::text FROM matching_provider_dependency
		WHERE parent_run_id=? AND request_id=? AND cache_key=?`
	if err := tx.NewRaw(query,
		scope.RunID, child.ID, *child.ProviderCacheKey).Scan(ctx, &scope.Outcome, &scope.Receipt); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMandatoryArtistSearchStale
	} else if err != nil {
		return nil, fmt.Errorf("read mandatory artist search dependency: %w", err)
	}
	if err := scope.readClock(ctx, tx); err != nil {
		return nil, err
	}
	return scope, nil
}
