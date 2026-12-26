package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

const (
	manualRecordingLookupKind = "provider_recording_lookup"
	// Refuse exceptionally large repairs instead of truncating the edition's
	// exact missing set or admitting an unbounded number of requests.
	maxManualRecordingLookups = 100
)

var (
	ErrMatchingManualRecordingLayout      = errors.New("the selected edition no longer has a complete current layout")
	ErrMatchingManualRecordingLimit       = errors.New("the selected edition needs too many recording lookups")
	ErrMatchingManualRecordingOverdue     = errors.New("a recording request is overdue but still active; retry when it settles")
	ErrMatchingManualRecordingUnavailable = errors.New("selected edition recording recovery is unavailable")
)

type MatchingManualRecordingReadiness struct {
	State               string   `json:"state" enum:"ready,pending,incomplete"`
	MissingRecordingIDs []string `json:"missing_recording_ids"`
}

// Use the existing provider fetch worker. Recovery is not a matching run and
// has no delivery that can publish or replace the evaluation.
type manualRecordingLookupArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (manualRecordingLookupArgs) Kind() string { return "provider_fetch_v1" }

// MatchingManualRecordingData revalidates the same reviewed evaluation and
// live selected edition on every action or status read. The action holds that
// authority through atomic provider admission; the read never schedules work.
func (repository *IncomingMatchCandidateRepository) MatchingManualRecordingData(ctx context.Context, groupID uuid.UUID, revision string, releaseID uuid.UUID, prepare bool) (MatchingManualRecordingReadiness, error) {
	var result MatchingManualRecordingReadiness
	if groupID == uuid.Nil || revision == "" || releaseID == uuid.Nil {
		return result, ErrIncomingMatchConflict
	}
	options := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	if prepare {
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	err := repository.db.RunInTx(ctx, options, func(ctx context.Context, tx bun.Tx) error {
		// Status is only a snapshot. Admission must recheck the selected
		// edition under the write fences before scheduling any requests.
		if prepare {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			if err := lockMatchingGroupSourceEvidence(ctx, tx, groupID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
				return err
			}
		}
		source, missing, err := readManualEditionMissingRecordings(ctx, tx, groupID, revision, releaseID, prepare)
		if err != nil {
			return err
		}
		result.MissingRecordingIDs = append([]string{}, missing...)
		if len(missing) == 0 {
			result.State = "ready"
			return nil
		}
		if prepare {
			if len(missing) > maxManualRecordingLookups {
				return ErrMatchingManualRecordingLimit
			}
			if repository.riverInserter == nil {
				return ErrMatchingManualRecordingUnavailable
			}
			// Use the same keys as provider admission/retry. Missing IDs
			// are sorted and unique, also ordering overlapping batches.
			for _, id := range missing {
				key := fmt.Sprintf("%s:%s:%s:recording-lookup:%s", manualRecordingLookupKind, source.ID, source.ConfigurationIdentity, id)
				if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))`, "active-provider-operation", key); err != nil {
					return fmt.Errorf("lock selected edition recording request: %w", err)
				}
			}
		}
		active, err := readManualEditionActiveLookups(ctx, tx, source, missing)
		if err != nil {
			return err
		}
		if !prepare {
			result.State = "pending"
			for _, id := range missing {
				if !active["recording-lookup:"+id] {
					result.State = "incomplete"
					break
				}
			}
			return nil
		}
		for _, id := range missing {
			if recent, exists := active["recording-lookup:"+id]; exists && !recent {
				// Don't duplicate a live delivery even when it outlives the
				// status deadline. A terminal/lost delivery permits exact retry.
				return ErrMatchingManualRecordingOverdue
			}
		}
		setup := NewSetupManagerRepository(repository.db)
		for _, id := range missing {
			key := "recording-lookup:" + id
			if active[key] {
				continue
			}
			intent, err := json.Marshal(struct {
				SchemaVersion int    `json:"schema_version"`
				MBID          string `json:"mbid"`
			}{1, id})
			if err != nil {
				return err
			}
			op := &Operation{
				ID: uuid.New(), Kind: manualRecordingLookupKind, State: "queued", Stage: "queued", InputSnapshot: intent,
				ProviderID: &source.ProviderID, ProviderEndpoint: source.Endpoint, ProviderSourceID: &source.ID,
				ProviderConfigurationIdentity: &source.ConfigurationIdentity, ProviderCacheKey: &key,
				// A raw cached response may exist with no usable direct card.
				// In that case the standard worker must actually fetch it.
				ProviderExplicitRefresh: true,
			}
			if err := setup.createOperationAndEnqueueTx(ctx, tx, op, repository.riverInserter, manualRecordingLookupArgs{op.ID}, nil); err != nil {
				return err
			}
		}
		result.State = "pending"
		return nil
	})
	return result, err
}

func readManualEditionMissingRecordings(ctx context.Context, tx bun.Tx, groupID uuid.UUID, revision string, releaseID uuid.UUID, lock bool) (ProviderSource, []string, error) {
	var source ProviderSource
	target := CurrentArtistCalculationInput{GroupID: groupID}
	if err := readCurrentArtistTarget(ctx, tx, &target, uuid.Nil, true, lock); err != nil {
		if errors.Is(err, ErrMatchingTargetNeedsRefresh) || errors.Is(err, ErrIncomingMatchingTargetInactive) {
			return source, nil, ErrIncomingMatchConflict
		}
		return source, nil, err
	}
	source, err := readCurrentArtistSource(ctx, tx, lock)
	if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return source, nil, ErrMatchingManualRecordingLayout
	}
	if err != nil {
		return source, nil, err
	}
	var header IncomingMatchEvaluationHeader
	if lock {
		header, err = lockCurrentArtistEvaluationHeader(ctx, tx, groupID, revision)
	} else {
		header, err = readIncomingMatchEvaluationHeader(ctx, tx, groupID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && header.EvaluationRevision != revision {
			err = ErrIncomingMatchConflict
		}
	}
	if err != nil {
		return source, nil, err
	}
	if header.ResultKind != MatchingFallbackCurrentResultKind || header.ProviderID != source.ProviderID || header.TargetRunID == uuid.Nil {
		return source, nil, ErrIncomingMatchConflict
	}
	activity, err := ReadIncomingMembershipActivity(ctx, tx, groupID)
	if err != nil {
		return source, nil, err
	}
	current, err := incomingEvaluationMatchesActiveMembers(ctx, tx, header, incomingActiveGroupFence{ActiveMembers: activity.ActiveReady})
	if err != nil {
		return source, nil, err
	}
	if !current {
		return source, nil, ErrIncomingMatchConflict
	}
	var key string
	if err := tx.NewRaw(`SELECT provider_key FROM provider_release WHERE provider_id=? AND id=?`, source.ProviderID, releaseID).Scan(ctx, &key); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return source, nil, ErrIncomingMatchConflict
		}
		return source, nil, fmt.Errorf("resolve selected recording recovery edition: %w", err)
	}
	allowed, err := currentManualReleaseAllowed(header, key)
	if err != nil {
		return source, nil, err
	}
	if !allowed {
		return source, nil, ErrIncomingMatchConflict
	}
	if err := checkCurrentMatchingRelease(ctx, tx, source.ProviderID, releaseID); err != nil {
		return source, nil, err
	}
	var releases []catalogdb.MatchingRelease
	if err := readMatchingReleases(ctx, tx, source.ID, source.ProviderID, []string{key}, &releases); err != nil {
		return source, nil, fmt.Errorf("read selected recording recovery layout: %w", err)
	}
	if len(releases) != 1 || releases[0].ID != releaseID || !releases[0].Complete || !canonicalMatchingReleaseComplete(releases[0]) {
		return source, nil, ErrMatchingManualRecordingLayout
	}
	required, err := MatchingRequiredRecordingIDs(releases)
	if err != nil {
		return source, nil, ErrMatchingManualRecordingLayout
	}
	_, missing, err := readCurrentMatchingRecordingCards(ctx, tx, source, required)
	return source, missing, err
}

func readManualEditionActiveLookups(ctx context.Context, tx bun.Tx, source ProviderSource, missing []string) (map[string]bool, error) {
	keys := make([]string, len(missing))
	for i, id := range missing {
		keys[i] = "recording-lookup:" + id
	}
	var deliveries []struct {
		CacheKey string
		Recent   bool
	}
	err := tx.NewRaw(`SELECT op.provider_cache_key AS cache_key,
			bool_or(job.created_at > statement_timestamp() - (? * interval '1 second')) AS recent
		FROM operation op JOIN river_job job ON job.id=op.river_job_id AND job.args->>'operation_id'=op.id::text
		WHERE op.kind=? AND op.provider_source_id=? AND op.provider_configuration_identity=?
			AND op.state IN ('queued','running') AND op.provider_cache_key IN (?)
			AND op.input_snapshot->>'schema_version'='1'
			AND ('recording-lookup:' || (op.input_snapshot->>'mbid'))=op.provider_cache_key
			AND job.kind IN ('provider_fetch_v1','operation_v1',?) AND job.queue=?
			AND job.state IN ('available','pending','scheduled','running','retryable')
		GROUP BY op.provider_cache_key`,
		int(matchingRecordingHydrationTimeout.Seconds()), manualRecordingLookupKind, source.ID, source.ConfigurationIdentity,
		bun.List(keys), MusicBrainzTTLBackgroundJobKind, MusicBrainzFetchQueue).Scan(ctx, &deliveries)
	if err != nil {
		return nil, fmt.Errorf("read active selected edition recording requests: %w", err)
	}
	active := make(map[string]bool, len(deliveries))
	for _, delivery := range deliveries {
		active[delivery.CacheKey] = delivery.Recent
	}
	return active, nil
}
