package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// Allow large selected editions to hydrate through the provider's shared rate
// gate, but never leave a matching run waiting on a lost provider delivery.
const matchingRecordingHydrationTimeout = 30 * time.Minute

// Required recording work has its own manifest and current-card readiness
// fence. Its historical requests remain in the delivery ledger, but must not
// block generic provider readiness after the coordinator validated the wave.
// The outer query must alias matching_provider_dependency as dependency.
const matchingNonRecordingWaveDependency = `NOT EXISTS (
	SELECT 1 FROM matching_acquisition_phase recording_phase
	CROSS JOIN LATERAL jsonb_array_elements(recording_phase.output->'recording_lookups') lookup
	WHERE recording_phase.run_id=dependency.parent_run_id
		AND recording_phase.phase='artist_recording_hydration'
		AND recording_phase.output->>'recording_hydration_deadline' IS NOT NULL
		AND dependency.request_id=(lookup->>'request_id')::uuid
		AND dependency.cache_key=('recording-lookup:' || (lookup->>'recording_id'))
)`

func countPendingNonRecordingWaveDependencies(ctx context.Context, database bun.IDB, runID uuid.UUID, pending *int) error {
	return database.NewRaw(`SELECT count(*) FROM matching_provider_dependency dependency
		WHERE dependency.parent_run_id=? AND dependency.terminal_outcome IS NULL AND `+
		matchingNonRecordingWaveDependency, runID).Scan(ctx, pending)
}

// MatchingRecordingHydrationWaitManifest is embedded in an acquisition output
// while it owns a wave of required recording lookups.
type MatchingRecordingHydrationWaitManifest struct {
	RecordingLookups           *[]MatchingRecordingLookup `json:"recording_lookups,omitempty"`
	RecordingHydrationDeadline *time.Time                 `json:"recording_hydration_deadline,omitempty"`
}

type MatchingRecordingLookup struct {
	RecordingID string    `json:"recording_id"`
	RequestID   uuid.UUID `json:"request_id"`
}

func (claim MatchingDeliveryClaim) artistRecordingDeadline(admittedAt time.Time) time.Time {
	if !claim.RecordingDeadline.IsZero() {
		return claim.RecordingDeadline
	}
	return admittedAt.UTC().Truncate(time.Microsecond).Add(matchingRecordingHydrationTimeout)
}

func scheduleMatchingRecordingHydrationDeadline(ctx context.Context, tx bun.Tx, client RiverInserter, runID uuid.UUID, attempt int, deadline time.Time) error {
	inserted, err := client.InsertTx(ctx, tx.Tx, MatchingEvaluationWakeArgs{OperationID: runID}, &river.InsertOpts{Queue: MatchingLocalQueue, ScheduledAt: deadline})
	if err != nil {
		return fmt.Errorf("enqueue required recording deadline wake: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID < 1 {
		return errors.New("required recording deadline wake has no River job")
	}
	if _, err := artistSearchWrite(tx, artistSearchRunChildMutation, `INSERT INTO matching_delivery(run_id, river_job_id, operation_attempt) VALUES (?, ?, ?)`,
		runID, inserted.Job.ID, attempt).Exec(ctx); err != nil {
		return fmt.Errorf("register required recording deadline wake: %w", err)
	}
	return nil
}

type MatchingRecordingHydrationWait struct {
	Pending bool
	Failed  bool
	Expired bool
	// RecordingID names one failed, pending, or late card in stable order.
	RecordingID string
	// FailedRequestID names the failed request for RecordingID, when the
	// blocking condition was an exact failed delivery rather than expiry.
	FailedRequestID uuid.UUID
}

// GetMatchingRecordingHydrationWait checks the current wave before the worker
// consumes a pending wake. A wave completed within its budget remains ready
// even if the matching queue does not process its wake until after the deadline.
func (repository *SetupManagerRepository) GetMatchingRecordingHydrationWait(ctx context.Context, runID uuid.UUID) (MatchingRecordingHydrationWait, error) {
	var wait MatchingRecordingHydrationWait
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		wait, err = readMatchingRecordingHydrationWait(ctx, tx, runID)
		return err
	})
	return wait, err
}

func readMatchingRecordingHydrationWait(ctx context.Context, database bun.IDB, runID uuid.UUID) (MatchingRecordingHydrationWait, error) {
	var row struct {
		SourceID   uuid.UUID       `bun:"provider_source_id"`
		ProviderID uuid.UUID       `bun:"provider_id"`
		Identity   string          `bun:"provider_configuration_identity"`
		Phase      string          `bun:"phase"`
		Output     json.RawMessage `bun:"output"`
		CheckedAt  time.Time       `bun:"checked_at"`
	}
	err := database.NewRaw(`SELECT run.provider_source_id,source.provider_id,run.provider_configuration_identity,
			phase.phase,phase.output,statement_timestamp() AS checked_at
		FROM matching_acquisition acquisition
		JOIN matching_run run ON run.id=acquisition.run_id
		JOIN provider_source source ON source.id=run.provider_source_id
		JOIN matching_acquisition_phase phase ON phase.run_id=acquisition.run_id AND phase.revision=acquisition.revision
		WHERE acquisition.run_id=? AND (phase.output->>'recording_hydration_deadline' IS NOT NULL
			OR (phase.phase='artist_recording_hydration' AND phase.output->>'handoff_recheck_deadline' IS NOT NULL))`, runID).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return MatchingRecordingHydrationWait{}, nil
	}
	if err != nil {
		return MatchingRecordingHydrationWait{}, fmt.Errorf("read required recording wait: %w", err)
	}
	var manifest MatchingArtistHydrationOutput
	if err := json.Unmarshal(row.Output, &manifest); err != nil {
		return MatchingRecordingHydrationWait{}, fmt.Errorf("decode required recording wait: %w", err)
	}
	if row.Phase == MatchingAcquisitionArtistRecordingHydration && manifest.HandoffRecheckDeadline != nil {
		if len(manifest.HandoffRecordingIDs) == 0 || !slices.IsSorted(manifest.HandoffRecordingIDs) {
			return MatchingRecordingHydrationWait{}, fmt.Errorf("required artist handoff wait has no valid recording scope")
		}
		source := ProviderSource{ID: row.SourceID, ProviderID: row.ProviderID, ConfigurationIdentity: row.Identity}
		_, err := readCurrentArtistMatchingRecordings(ctx, database, source, manifest.HandoffRecordingIDs)
		if err == nil {
			return MatchingRecordingHydrationWait{}, nil
		}
		var unavailable currentArtistRecordingUnavailable
		if !errors.As(err, &unavailable) {
			return MatchingRecordingHydrationWait{}, err
		}
		return MatchingRecordingHydrationWait{
			Pending: true, Expired: !row.CheckedAt.Before(*manifest.HandoffRecheckDeadline), RecordingID: unavailable.missing[0],
		}, nil
	}
	if manifest.RecordingLookups == nil || manifest.RecordingHydrationDeadline == nil {
		return MatchingRecordingHydrationWait{Failed: true}, nil
	}
	lookups := *manifest.RecordingLookups
	if len(lookups) == 0 {
		// The deadline still bounds handoff when browse covered every recording.
		return MatchingRecordingHydrationWait{}, nil
	}
	ids := make([]string, 0, len(lookups))
	for _, lookup := range lookups {
		ids = append(ids, lookup.RecordingID)
	}
	scope := MatchingCanonicalScope{ProviderSourceID: row.SourceID, ConfigurationIdentity: row.Identity}
	cards, err := readMatchingArtistRecordingCards(ctx, database, scope, row.ProviderID, ids, false)
	if err != nil {
		return MatchingRecordingHydrationWait{}, err
	}
	source := ProviderSource{ID: row.SourceID, ProviderID: row.ProviderID, ConfigurationIdentity: row.Identity}
	return readMatchingRecordingWave(ctx, database, runID, source, lookups, *manifest.RecordingHydrationDeadline, row.CheckedAt, cards.fetched)
}

// Each exact, in-budget recording card satisfies its manifest entry, regardless
// of the nominated request's outcome. Keep the delivery ledger truthful; only
// entries without proof still depend on that request's pending/terminal state.
func readMatchingRecordingWave(ctx context.Context, database bun.IDB, runID uuid.UUID, source ProviderSource, lookups []MatchingRecordingLookup, deadline, checkedAt time.Time, fetched map[string]time.Time) (MatchingRecordingHydrationWait, error) {
	requestIDs := make([]uuid.UUID, 0, len(lookups))
	for _, lookup := range lookups {
		requestIDs = append(requestIDs, lookup.RequestID)
	}
	var rows []struct {
		RequestID   uuid.UUID  `bun:"request_id"`
		RecordingID string     `bun:"recording_id"`
		Outcome     *string    `bun:"terminal_outcome"`
		SettledAt   *time.Time `bun:"settled_at"`
	}
	if err := database.NewRaw(`SELECT dependency.request_id,child.input_snapshot->>'mbid' AS recording_id,
			dependency.terminal_outcome,dependency.settled_at
		FROM matching_provider_dependency dependency JOIN operation child ON child.id=dependency.request_id
		WHERE dependency.parent_run_id=? AND dependency.request_id IN (?)
			AND child.kind='provider_recording_lookup' AND child.provider_source_id=? AND child.provider_configuration_identity=?
			AND child.provider_cache_key=dependency.cache_key
			AND dependency.cache_key=('recording-lookup:' || (child.input_snapshot->>'mbid'))`,
		runID, bun.List(requestIDs), source.ID, source.ConfigurationIdentity).Scan(ctx, &rows); err != nil {
		return MatchingRecordingHydrationWait{}, fmt.Errorf("read selected recording deliveries: %w", err)
	}
	byRequest := make(map[uuid.UUID]int, len(rows))
	for i, row := range rows {
		byRequest[row.RequestID] = i
	}
	var result MatchingRecordingHydrationWait
	var failedID, expiredID string
	for _, lookup := range lookups {
		i, exists := byRequest[lookup.RequestID]
		if !exists || rows[i].RecordingID != lookup.RecordingID || !validCanonicalID(lookup.RecordingID) {
			result.Failed = true
			if first := firstMatchingRecordingID(failedID, lookup.RecordingID); first != failedID {
				failedID, result.FailedRequestID = first, uuid.Nil
			}
			continue
		}
		delete(byRequest, lookup.RequestID)
		cardAt := fetched[lookup.RecordingID]
		if !cardAt.IsZero() && !cardAt.After(deadline) {
			continue
		}
		row := rows[i]
		state := matchingRecordingWaitState(row.Outcome == nil, row.Outcome != nil, deadline, checkedAt, row.SettledAt)
		if cardAt.After(deadline) || state.Expired {
			result.Expired = true
			expiredID = firstMatchingRecordingID(expiredID, lookup.RecordingID)
		}
		if state.Pending {
			result.Pending = true
		} else {
			result.Failed = true
			if first := firstMatchingRecordingID(failedID, lookup.RecordingID); first != failedID {
				failedID, result.FailedRequestID = first, uuid.Nil
				if row.Outcome != nil && *row.Outcome == "failed" && row.SettledAt != nil && !state.Expired && cardAt.IsZero() {
					result.FailedRequestID = lookup.RequestID
				}
			}
		}
	}
	result.RecordingID = failedID
	if result.RecordingID == "" {
		result.RecordingID = expiredID
	}
	return result, nil
}

func firstMatchingRecordingID(current, candidate string) string {
	if validCanonicalID(candidate) && (current == "" || candidate < current) {
		return candidate
	}
	return current
}

func matchingRecordingWaitState(pending, failed bool, deadline, checkedAt time.Time, lastSettle *time.Time) MatchingRecordingHydrationWait {
	return MatchingRecordingHydrationWait{
		Pending: pending, Failed: failed,
		Expired: (pending && !checkedAt.Before(deadline)) || (lastSettle != nil && lastSettle.After(deadline)),
	}
}
