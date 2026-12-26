package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// IdentificationGroup is scoped to one admission transaction. No provider
// transport runs here. River delivers newly admitted operations after commit.
type IdentificationGroup struct {
	repository *SetupManagerRepository
	tx         bun.Tx
	revision   string
	loaded     bool
	configured bool
}

func (repository *SetupManagerRepository) WithIdentificationGroup(ctx context.Context, files []domain.IdentificationFile,
	identify func(*IdentificationGroup, []IncomingGroupingCapture) error) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		workIDs := make([]uuid.UUID, len(files))
		for i, file := range files {
			workIDs[i] = file.WorkID
		}
		var locations []uuid.UUID
		if err := tx.NewRaw(`SELECT current_location_id FROM source_analysis_work WHERE id IN (?) AND current_location_id IS NOT NULL`, bun.List(workIDs)).Scan(ctx, &locations); err != nil {
			return err
		}
		if len(locations) == 0 {
			return ErrSourceAnalysisStale
		}
		captures, err := loadIncomingGroupingCapturesForLocations(ctx, tx, locations)
		if err != nil {
			return err
		}
		byWork := make(map[uuid.UUID]IncomingGroupingCapture, len(captures))
		for _, capture := range captures {
			byWork[capture.WorkID] = capture
		}
		ordered := make([]IncomingGroupingCapture, len(files))
		for i, file := range files {
			c, ok := byWork[file.WorkID]
			if !ok || c.VariantID == nil || *c.VariantID != file.VariantID || c.RootStale || c.InventoryPath == "" {
				return ErrSourceAnalysisStale
			}
			ordered[i] = c
		}
		return identify(&IdentificationGroup{repository: repository, tx: tx}, ordered)
	})
}

// Lock the entire set in cache order before consulting operations or payloads.
// READ COMMITTED gives a waiter a fresh view after the admitting copy commits.
func (g *IdentificationGroup) LockAcoustID(ctx context.Context, keys []string) (uuid.UUID, error) {
	sourceID := officialAcoustIDSourceID()
	if err := AcquireOutputAdmissionGate(ctx, g.tx); err != nil {
		return uuid.Nil, err
	}
	if _, err := g.tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "acoustid-config"); err != nil {
		return uuid.Nil, err
	}
	if err := lockAcoustIDCacheKeys(ctx, g.tx, sourceID, keys, false); err != nil {
		return uuid.Nil, err
	}
	return sourceID, nil
}

type AcoustIDIdentification struct {
	OperationID uuid.UUID
	State       domain.IdentificationState
	Payload     json.RawMessage
}

type AcoustIDOperationBuilder func(AcoustIDLookupCapture) (*Operation, river.JobArgs, error)

var ErrAcoustIDLookupConflict = errors.New("AcoustID lookup is already active")

type AcoustIDLookupIntent struct {
	SchemaVersion int       `json:"schema_version"`
	WorkID        uuid.UUID `json:"work_id"`
}

func DecodeAcoustIDLookupIntent(raw []byte) (AcoustIDLookupIntent, error) {
	var intent AcoustIDLookupIntent
	if err := decodeStrictJSON(raw, &intent); err != nil || intent.SchemaVersion != 1 || intent.WorkID == uuid.Nil {
		return AcoustIDLookupIntent{}, errors.New("invalid AcoustID lookup command")
	}
	return intent, nil
}

// Direct requests and retries derive the lock from current evidence, then
// recheck it under the same gate used by group admission.
func (g *IdentificationGroup) lockAcoustIDWork(ctx context.Context, workID uuid.UUID) (string, AcoustIDLookupCapture, *Operation, error) {
	identity, err := readAcoustIDLookupIdentity(ctx, g.tx, workID)
	if err != nil {
		return "", AcoustIDLookupCapture{}, nil, err
	}
	key, err := AcoustIDRequestCacheKey(identity)
	if err != nil {
		return "", AcoustIDLookupCapture{}, nil, err
	}
	if _, err := g.LockAcoustID(ctx, []string{key}); err != nil {
		return "", AcoustIDLookupCapture{}, nil, err
	}
	capture, active, err := g.currentAcoustID(ctx, workID, key)
	return key, capture, active, err
}

func (g *IdentificationGroup) lockAcoustIDRetry(ctx context.Context, op *Operation) (string, error) {
	intent, err := DecodeAcoustIDLookupIntent(op.InputSnapshot)
	if err != nil ||
		op.ProviderSourceID == nil || *op.ProviderSourceID != officialAcoustIDSourceID() {
		return "", fmt.Errorf("retry AcoustID: invalid request")
	}
	key, _, active, err := g.lockAcoustIDWork(ctx, intent.WorkID)
	if err != nil {
		return "", err
	}
	if active != nil {
		return "", ErrAcoustIDLookupConflict
	}
	return key, nil
}

// StartOrReuseAcoustIDLookup always returns a durable operation, including
// when the worker can satisfy the request from an accepted cache entry.
func (repository *SetupManagerRepository) StartOrReuseAcoustIDLookup(ctx context.Context, workID uuid.UUID, explicitRefresh bool, client RiverInserter,
	options *river.InsertOpts, build AcoustIDOperationBuilder) (*Operation, error) {
	var operation *Operation
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		g := IdentificationGroup{repository: repository, tx: tx}
		key, capture, active, err := g.lockAcoustIDWork(ctx, workID)
		if err != nil {
			return err
		}
		if active != nil {
			if explicitRefresh && !active.ProviderExplicitRefresh {
				cached, err := hasAcoustIDResponse(ctx, tx, capture.ProviderSourceID, key)
				if err != nil {
					return err
				}
				if cached {
					return ErrAcoustIDLookupConflict
				}
			}
			operation = active
			return nil
		}
		operation, err = g.enqueueAcoustID(ctx, capture, key, explicitRefresh, false, client, options, build)
		return err
	})
	if err != nil {
		return nil, err
	}
	return operation, nil
}

// Recheck the input after acquiring the cache lock. A live refresh takes
// precedence over the old payload, including while its response settles.
func (g *IdentificationGroup) currentAcoustID(ctx context.Context, workID uuid.UUID, key string) (AcoustIDLookupCapture, *Operation, error) {
	capture := AcoustIDLookupCapture{WorkID: workID, ProviderSourceID: officialAcoustIDSourceID()}
	identity, err := readAcoustIDLookupIdentity(ctx, g.tx, workID)
	if err != nil {
		return capture, nil, err
	}
	current, err := AcoustIDRequestCacheKey(identity)
	if err != nil || current != key {
		return capture, nil, ErrSourceAnalysisStale
	}
	capture.AcoustIDLookupRequestIdentity = identity
	active := new(Operation)
	err = g.tx.NewSelect().Model(active).ColumnExpr("operation.*").
		Join("JOIN river_job j ON j.id=operation.river_job_id").
		Where("operation.kind='provider_acoustid_lookup' AND operation.provider_source_id=? AND operation.provider_cache_key=?", capture.ProviderSourceID, key).
		Where("operation.state IN ('queued','running') AND j.state NOT IN ('completed','cancelled','discarded')").
		OrderExpr("operation.id").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return capture, nil, nil
	}
	return capture, active, err
}

func (g *IdentificationGroup) IdentifyAcoustID(ctx context.Context, workID, previous uuid.UUID, key string, client RiverInserter,
	options *river.InsertOpts, build AcoustIDOperationBuilder, useAccepted bool) (AcoustIDIdentification, error) {
	var result AcoustIDIdentification
	capture, active, err := g.currentAcoustID(ctx, workID, key)
	if err != nil {
		return result, err
	}
	if active != nil && (previous == uuid.Nil || previous == active.ID) {
		return AcoustIDIdentification{OperationID: active.ID, State: domain.IdentificationPending}, nil
	}
	sourceID := capture.ProviderSourceID
	if previous != uuid.Nil {
		var state, stage, owner, job, boundKey string
		err = g.tx.NewRaw(`SELECT o.state,o.stage,o.input_snapshot->>'work_id',COALESCE(j.state::text,''),o.provider_cache_key
			FROM operation o LEFT JOIN river_job j ON j.id=o.river_job_id
			WHERE o.kind='provider_acoustid_lookup' AND o.provider_source_id=? AND o.id=?`,
			sourceID, previous).Scan(ctx, &state, &stage, &owner, &job, &boundKey)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return result, err
		}
		result.OperationID = previous
		switch {
		case errors.Is(err, sql.ErrNoRows) || boundKey != key:
			// History was pruned or a retry moved to another fingerprint. This request
			// still needs its own delivery or cache hit.
			previous = uuid.Nil
			result.OperationID = uuid.Nil
		case job == "cancelled":
			result.State = domain.IdentificationCancelled
		case state == "failed" && stage == "source_changed" && owner != workID.String():
			// A different, still-current copy can carry this same request.
			previous = uuid.Nil
			result.OperationID = uuid.Nil
		case state == "failed" || state == "queued" || state == "running":
			result.State = domain.IdentificationFailed
		}
	}
	// An explicit refresh keeps its own failed or cancelled outcome. A
	// reconciliation waiting on it can still use an earlier accepted answer
	// for the exact fingerprint, just like its write-side reread.
	if result.State != "" && !useAccepted {
		return result, nil
	}
	var payload string
	err = g.tx.NewRaw(`SELECT c.payload::text FROM provider_response_cache c
		JOIN provider_source s ON s.id=c.provider_source_id AND s.provider_id=c.provider_id
		JOIN provider p ON p.id=s.provider_id
		WHERE s.id=? AND s.configuration_identity=? AND p.code=? AND c.cache_key=? AND c.payload IS NOT NULL`,
		sourceID, acoustIDSourceIdentity, acoustIDProviderCode, key).Scan(ctx, &payload)
	if err == nil {
		result.Payload = json.RawMessage(payload)
		result.State = domain.IdentificationReady
		return result, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	if result.State != "" {
		return result, nil
	}
	// Successful history can disappear after a retry changed the key.
	// Only an accepted payload for our own key proves this request finished.
	if previous != uuid.Nil {
		result.State = domain.IdentificationFailed
		return result, nil
	}
	if active != nil {
		return AcoustIDIdentification{OperationID: active.ID, State: domain.IdentificationPending}, nil
	}
	op, err := g.enqueueAcoustID(ctx, capture, key, false, true, client, options, build)
	if err != nil {
		return result, err
	}
	if op == nil {
		return AcoustIDIdentification{State: domain.IdentificationSkipped}, nil
	}
	return AcoustIDIdentification{OperationID: op.ID, State: domain.IdentificationPending}, nil
}

func (g *IdentificationGroup) enqueueAcoustID(ctx context.Context, capture AcoustIDLookupCapture, key string, explicitRefresh, skipUnconfigured bool, client RiverInserter, options *river.InsertOpts, build AcoustIDOperationBuilder) (*Operation, error) {
	sourceID := capture.ProviderSourceID
	if !g.loaded {
		var exists bool
		err := g.tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM app_setting WHERE setting_name='acoustid_application_key' AND setting_value<>''),
			COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='internal_acoustid_config_identity'),''),
			EXISTS(SELECT 1 FROM provider_source WHERE id=?)`, sourceID).Scan(ctx, &g.configured, &g.revision, &exists)
		if err != nil {
			return nil, err
		}
		if (g.configured || !skipUnconfigured) && !exists {
			source, err := ensureAcoustIDProviderSource(ctx, g.tx)
			if err != nil {
				return nil, err
			}
			if source.ID != sourceID {
				return nil, fmt.Errorf("unexpected AcoustID source")
			}
		}
		g.loaded = true
	}
	if !g.configured && skipUnconfigured {
		return nil, nil
	}
	if g.revision == "" || explicitRefresh && !g.configured || client == nil || build == nil {
		return nil, fmt.Errorf("AcoustID delivery unavailable")
	}
	capture.ConfigurationIdentity = g.revision
	op, args, err := build(capture)
	if err != nil {
		return nil, err
	}
	if op == nil || op.ID == uuid.Nil || op.Kind != "provider_acoustid_lookup" || op.ProviderExplicitRefresh != explicitRefresh ||
		op.ProviderSourceID == nil || *op.ProviderSourceID != sourceID || op.ProviderConfigurationIdentity == nil || *op.ProviderConfigurationIdentity != g.revision ||
		op.ProviderCacheKey == nil || *op.ProviderCacheKey != key {
		return nil, fmt.Errorf("admit AcoustID lookup: operation differs from captured request")
	}
	intent, err := DecodeAcoustIDLookupIntent(op.InputSnapshot)
	if err != nil || intent.WorkID != capture.WorkID {
		return nil, fmt.Errorf("admit AcoustID lookup: encoded intent differs from selected work")
	}
	if err := g.repository.createOperationAndEnqueueTx(ctx, g.tx, op, client, args, options); err != nil {
		return nil, err
	}
	return op, nil
}
