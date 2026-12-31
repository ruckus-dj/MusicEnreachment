package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

type ManualPickerSearchAdmission struct {
	RequestID     uuid.UUID
	GroupID       uuid.UUID
	GroupRevision string
	Kind          string
	Digest        [sha256.Size]byte
	Query         string
	Offset        int
	Limit         int
	Operation     *Operation
	Args          river.JobArgs
}

type ManualPickerSearchResult struct {
	GroupID       uuid.UUID       `json:"group_id"`
	OperationID   uuid.UUID       `json:"operation_id"`
	Kind          string          `json:"kind"`
	Payload       json.RawMessage `json:"payload"`
	PayloadSHA256 string          `json:"payload_sha256"`
	CacheRevision *string         `json:"cache_revision,omitempty"`
}

// AdmitManualPickerSearch creates the provider operation, delivery and scoped
// idempotency record together. It deliberately creates no matching evaluation.
func (repository *SetupManagerRepository) AdmitManualPickerSearch(ctx context.Context, client RiverInserter, input ManualPickerSearchAdmission) (*Operation, error) {
	if client == nil || input.RequestID == uuid.Nil || input.GroupID == uuid.Nil || input.GroupRevision == "" ||
		(input.Kind != "artist_search" && input.Kind != "release_search" && input.Kind != "artist_release_browse") ||
		input.Offset < 0 || input.Limit < 1 || input.Operation == nil || input.Args == nil {
		return nil, errors.New("manual picker search admission is incomplete")
	}
	returned := input.Operation
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))", "manual-picker-search", input.RequestID.String()); err != nil {
			return err
		}
		var priorDigest []byte
		var priorOperation uuid.UUID
		err := tx.NewRaw(`SELECT canonical_digest, operation_id FROM manual_picker_search WHERE request_id=?`, input.RequestID).Scan(ctx, &priorDigest, &priorOperation)
		registered := err == nil
		if registered {
			if !equalDigest(priorDigest, input.Digest[:]) {
				return ErrIncomingMatchConflict
			}
			returned, err = repository.GetOperationForUpdate(ctx, tx, priorOperation)
			if err == nil && returned.State != "succeeded" {
				return nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			// A repeated successful request must resolve to the same readable
			// page, whether or not cleanup has already removed the operation.
			var payload string
			err = tx.NewRaw(`SELECT result.payload::text `+manualPickerPageSQL+`
				AND search.request_id=? AND search.provider_source_id=?
				AND search.configuration_identity=? AND search.cache_key=?`,
				input.GroupID, priorOperation, input.RequestID, input.Operation.ProviderSourceID,
				input.Operation.ProviderConfigurationIdentity, input.Operation.ProviderCacheKey).Scan(ctx, &payload)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				if _, err := musicbrainz.DecodeManualPage(input.Kind, []byte(payload), true); err != nil {
					return ErrIncomingMatchConflict
				}
				if returned == nil {
					returned = &Operation{ID: priorOperation, Kind: "provider_" + input.Kind, State: "succeeded"}
				}
				return nil
			}
			if returned != nil || priorOperation == input.Operation.ID {
				return ErrIncomingMatchConflict
			}
			returned = input.Operation
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		activeFence, err := readIncomingActiveGroupFence(ctx, tx, input.GroupID, false)
		if err != nil {
			return err
		}
		if activeFence.ActiveRevision != input.GroupRevision || len(activeIncomingGroupMemberIDs(activeFence)) == 0 {
			return ErrIncomingMatchConflict
		}
		if input.Operation.ProviderSourceID == nil || input.Operation.ProviderConfigurationIdentity == nil || input.Operation.ProviderCacheKey == nil {
			return errors.New("manual picker provider operation is incomplete")
		}
		if registered {
			// A failed delivery may have captured the page before recording
			// success. The new worker reuses that capture under its own fence.
			// A completion receipt always protects the original operation.
			err = tx.NewRaw(`UPDATE manual_picker_search AS search SET operation_id=?
				WHERE request_id=? AND operation_id=? AND group_id=? AND search_kind=?
				AND provider_source_id=? AND configuration_identity=? AND cache_key=?
				AND NOT EXISTS (SELECT FROM operation WHERE id=search.operation_id)
				AND NOT EXISTS (SELECT FROM operation_completion_receipt WHERE operation_id=search.operation_id)
				AND NOT EXISTS (SELECT FROM manual_picker_search_result result
					WHERE result.request_id=search.request_id AND
					(result.group_id,result.search_kind,result.provider_source_id,result.configuration_identity,result.cache_key)
					IS DISTINCT FROM (search.group_id,search.search_kind,search.provider_source_id,search.configuration_identity,search.cache_key))
				RETURNING operation_id`, input.Operation.ID, input.RequestID, priorOperation, input.GroupID, input.Kind,
				*input.Operation.ProviderSourceID, *input.Operation.ProviderConfigurationIdentity, *input.Operation.ProviderCacheKey).Scan(ctx, &priorOperation)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIncomingMatchConflict
			}
			if err != nil {
				return err
			}
			return repository.createOperationAndEnqueueTx(ctx, tx, input.Operation, client, input.Args, nil)
		}
		if err := repository.createOperationAndEnqueueTx(ctx, tx, input.Operation, client, input.Args, nil); err != nil {
			return err
		}
		_, err = tx.NewRaw(`INSERT INTO manual_picker_search
			(request_id,group_id,operation_id,search_kind,canonical_digest,query_text,page_offset,page_limit,provider_source_id,configuration_identity,cache_key)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, input.RequestID, input.GroupID, input.Operation.ID, input.Kind,
			input.Digest[:], input.Query, input.Offset, input.Limit, *input.Operation.ProviderSourceID,
			*input.Operation.ProviderConfigurationIdentity, *input.Operation.ProviderCacheKey).Exec(ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("admit manual picker search: %w", err)
	}
	return returned, nil
}

// A frozen page can outlive its operation and the provider journal. Apply
// the same request boundary at capture, redelivery and receipt lookup.
const manualPickerPageMatchesSQL = `NOT jsonb_exists(result.payload,'error')
	AND result.payload->(CASE WHEN search.search_kind='artist_release_browse' THEN 'release-offset' ELSE 'offset' END)
		=to_jsonb(search.page_offset)
	AND EXISTS (
		SELECT 1 FROM (VALUES (
			result.payload->(CASE WHEN search.search_kind='artist_release_browse' THEN 'release-count' ELSE 'count' END),
			result.payload->(CASE WHEN search.search_kind='artist_search' THEN 'artists' ELSE 'releases' END)
		)) AS page(total,items)
		WHERE jsonb_typeof(page.total)='number' AND page.total::text ~ '^[0-9]+$'
		AND CASE WHEN jsonb_typeof(page.items)='array' THEN
			NOT EXISTS (SELECT FROM jsonb_array_elements(page.items) AS hit(item)
				WHERE (hit.item->>'id') IS NULL OR hit.item->>'id'='00000000-0000-0000-0000-000000000000'
					OR hit.item->>'id' !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')
			AND CASE WHEN page.items='[]'::jsonb THEN page.total<=to_jsonb(search.page_offset)
			ELSE jsonb_array_length(page.items)<=search.page_limit
				AND page.total>=to_jsonb(search.page_offset::bigint+jsonb_array_length(page.items))
				AND (search.search_kind='artist_release_browse' OR jsonb_array_length(page.items)=search.page_limit
					OR page.total=to_jsonb(search.page_offset::bigint+jsonb_array_length(page.items))) END
		END)`

// The live operation takes precedence over any receipt. Match the exact
// registered kind, group and provider authority in the same snapshot.
const manualPickerPageSQL = `
	FROM manual_picker_search search
	JOIN manual_picker_search_result result USING(request_id)
	JOIN provider_source source ON source.id=search.provider_source_id
	JOIN app_setting config ON config.setting_name='musicbrainz_config_identity'
	LEFT JOIN operation live ON live.id=search.operation_id
	LEFT JOIN operation_completion_receipt receipt ON receipt.operation_id=search.operation_id
	WHERE search.group_id=? AND search.operation_id=?
	AND (` + manualPickerPageMatchesSQL + `)
	AND result.group_id=search.group_id AND result.search_kind=search.search_kind
	AND result.provider_source_id=search.provider_source_id
	AND result.configuration_identity=search.configuration_identity AND result.cache_key=search.cache_key
	AND config.setting_value=search.configuration_identity AND source.configuration_identity=search.configuration_identity
	AND ((live.id IS NULL AND receipt.kind='provider_' || search.search_kind)
		OR (live.state='succeeded' AND live.kind='provider_' || search.search_kind
			AND live.provider_source_id=search.provider_source_id
			AND live.provider_configuration_identity=search.configuration_identity
			AND live.provider_cache_key=search.cache_key))`

func (repository *SetupManagerRepository) GetManualPickerSearchResult(ctx context.Context, groupID, operationID uuid.UUID) (*ManualPickerSearchResult, error) {
	result := new(ManualPickerSearchResult)
	err := repository.db.NewRaw(`SELECT result.group_id,search.operation_id,result.search_kind AS kind,result.payload,
		encode(result.payload_sha256,'hex') AS payload_sha256,result.cache_revision
		`+manualPickerPageSQL, groupID, operationID).Scan(ctx, result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read manual picker search result: %w", err)
	}
	if _, err := musicbrainz.DecodeManualPage(result.Kind, result.Payload, true); err != nil {
		return nil, nil
	}
	return result, nil
}

func (repository *ProviderCacheRepository) captureManualPickerSearchResult(ctx context.Context, tx bun.Tx, fence ProviderDeliveryFence, ticket ProviderRefreshTicket, payload []byte, revision string) error {
	var requestID, groupID uuid.UUID
	var kind, configurationIdentity, cacheKey string
	err := tx.NewRaw(`SELECT request_id,group_id,search_kind,configuration_identity,cache_key FROM manual_picker_search
		WHERE operation_id=? AND provider_source_id=? FOR SHARE`, fence.OperationID, ticket.ProviderSourceID).Scan(ctx, &requestID, &groupID, &kind, &configurationIdentity, &cacheKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if configurationIdentity != ticket.ConfigurationIdentity || cacheKey != ticket.CacheKey || len(payload) == 0 {
		return errors.New("manual picker accepted response does not match its registered search")
	}
	// JSONB normalizes whitespace and object-key order. Hash its canonical text
	// after compacting it, matching the JSON bytes returned by the API.
	var canonicalPayload string
	err = tx.NewRaw(`SELECT result.payload::text FROM manual_picker_search search
		CROSS JOIN (SELECT ?::jsonb AS payload) result
		WHERE search.request_id=? AND `+manualPickerPageMatchesSQL, string(payload), requestID).Scan(ctx, &canonicalPayload)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("manual picker page does not match the requested window or contains an error")
	}
	if err != nil {
		return err
	}
	if _, err := musicbrainz.DecodeManualPage(kind, []byte(canonicalPayload), groupID != uuid.Nil); err != nil {
		return err
	}
	apiPayload, err := json.Marshal(json.RawMessage(canonicalPayload))
	if err != nil {
		return err
	}
	digest := sha256.Sum256(apiPayload)
	// A delivery may replay, but it never replaces the operation's saved result.
	_, err = tx.NewRaw(`INSERT INTO manual_picker_search_result
		(request_id,group_id,search_kind,provider_source_id,configuration_identity,cache_key,payload,payload_sha256,cache_revision)
		VALUES (?,?,?,?,?,?,?::jsonb,?,NULLIF(?,'')) ON CONFLICT (request_id) DO NOTHING`,
		requestID, groupID, kind, ticket.ProviderSourceID, configurationIdentity, cacheKey, canonicalPayload, digest[:], revision).Exec(ctx)
	if err != nil {
		return err
	}
	return nil
}
