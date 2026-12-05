package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

var ErrLibraryRecordingSearchCacheUnavailable = errors.New("current MusicBrainz recording search cache is unavailable")
var ErrLibraryRecordingSearchConfigurationChanged = errors.New("MusicBrainz recording search configuration changed")

type LibraryRecordingSearchArtist struct {
	Name             string  `json:"name"`
	JoinPhrase       string  `json:"join_phrase"`
	ProviderArtistID *string `json:"provider_artist_id"`
}

type LibraryRecordingSearchItem struct {
	ProviderRecordingID uuid.UUID                      `json:"provider_recording_id"`
	ProviderKey         string                         `json:"provider_key"`
	Title               string                         `json:"title"`
	Artists             []LibraryRecordingSearchArtist `json:"artists"`
	DurationMS          *int64                         `json:"duration_ms"`
	LocalRecordingID    *uuid.UUID                     `json:"local_recording_id"`
}

type LibraryRecordingSearchCacheResult struct {
	ProviderID uuid.UUID                    `json:"provider_id"`
	Total      int                          `json:"total"`
	Offset     int                          `json:"offset"`
	Items      []LibraryRecordingSearchItem `json:"items"`
}

type libraryRecordingSearchPayload struct {
	Count      int                         `json:"count"`
	Offset     int                         `json:"offset"`
	Recordings []libraryRecordingSearchHit `json:"recordings"`
}

// captureLibraryRecordingSearchResult is called inside the discovery delivery
// transaction, after that transaction has verified the current configuration.
func captureLibraryRecordingSearchResult(ctx context.Context, tx bun.Tx, fence ProviderDeliveryFence, ticket ProviderRefreshTicket, payload json.RawMessage) error {
	var kind, state, identity, key string
	var sourceID uuid.UUID
	var attempt int
	var jobID sql.NullInt64
	var epoch int64
	var input []byte
	err := tx.NewRaw(`SELECT kind,state,attempt,river_job_id,provider_execution_epoch,provider_source_id,
		provider_configuration_identity,provider_cache_key,input_snapshot FROM operation WHERE id=? FOR SHARE`,
		fence.OperationID).Scan(ctx, &kind, &state, &attempt, &jobID, &epoch, &sourceID, &identity, &key, &input)
	if err != nil {
		return fmt.Errorf("capture library recording search: read operation: %w", err)
	}
	if kind != "provider_recording_search" {
		return nil
	}
	var dependency bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_provider_dependency WHERE request_id=?)`, fence.OperationID).Scan(ctx, &dependency); err != nil {
		return err
	}
	if dependency {
		return nil
	}
	if state != "running" || attempt != fence.Attempt || !jobID.Valid || jobID.Int64 != fence.RiverJobID ||
		epoch != fence.ExecutionEpoch || sourceID != ticket.ProviderSourceID || identity != ticket.ConfigurationIdentity || key != ticket.CacheKey {
		return errors.New("capture library recording search: delivery does not own response")
	}
	var intent struct {
		SchemaVersion int    `json:"schema_version"`
		Query         string `json:"query"`
		Offset        int    `json:"offset"`
		Limit         int    `json:"limit"`
	}
	if json.Unmarshal(input, &intent) != nil || intent.SchemaVersion != 1 || strings.TrimSpace(intent.Query) == "" ||
		intent.Offset < 0 || intent.Limit < 1 || intent.Limit > 100 ||
		key != fmt.Sprintf("recording-search:%d:%d:%s", intent.Offset, intent.Limit, intent.Query) {
		return errors.New("capture library recording search: invalid operation intent")
	}
	var result libraryRecordingSearchPayload
	if json.Unmarshal(payload, &result) != nil || result.Count < 0 || result.Offset != intent.Offset ||
		result.Recordings == nil || len(result.Recordings) > intent.Limit {
		return errors.New("capture library recording search: invalid response")
	}
	for _, hit := range result.Recordings {
		id, err := uuid.Parse(hit.ID)
		if err != nil || !strings.EqualFold(hit.ID, id.String()) || hit.Title == "" {
			return errors.New("capture library recording search: invalid recording")
		}
	}
	minimal, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("capture library recording search: encode result: %w", err)
	}
	_, err = tx.NewRaw(`INSERT INTO library_recording_search_result
		(operation_id,provider_id,provider_source_id,configuration_identity,cache_key,payload)
		VALUES (?,?,?,?,?,?::jsonb) ON CONFLICT (operation_id) DO NOTHING`,
		fence.OperationID, ticket.ProviderID, sourceID, identity, key, string(minimal)).Exec(ctx)
	return err
}

// HasCapturedLibraryRecordingSearchResult reports whether this running delivery
// already owns a result, without consulting any shared discovery response.
func (repository *ProviderCacheRepository) HasCapturedLibraryRecordingSearchResult(ctx context.Context, fence ProviderDeliveryFence) (bool, error) {
	if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
		return false, errors.New("read captured library recording search: delivery fence is required")
	}
	var captured bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var kind, state string
		var attempt int
		var jobID sql.NullInt64
		var epoch int64
		if err := tx.NewRaw(`SELECT kind,state,attempt,river_job_id,provider_execution_epoch FROM operation WHERE id=? FOR SHARE`,
			fence.OperationID).Scan(ctx, &kind, &state, &attempt, &jobID, &epoch); err != nil {
			return err
		}
		if kind != "provider_recording_search" || state != "running" || attempt != fence.Attempt ||
			!jobID.Valid || jobID.Int64 != fence.RiverJobID || epoch != fence.ExecutionEpoch {
			return errors.New("delivery is stale or not a library recording search")
		}
		return tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM library_recording_search_result result
			JOIN operation ON operation.id=result.operation_id
			WHERE operation.id=? AND result.provider_source_id=operation.provider_source_id
			AND result.configuration_identity=operation.provider_configuration_identity
			AND result.cache_key=operation.provider_cache_key
			AND NOT EXISTS (SELECT 1 FROM matching_provider_dependency WHERE request_id=operation.id))`, fence.OperationID).Scan(ctx, &captured)
	})
	if err != nil {
		return false, fmt.Errorf("read captured library recording search: %w", err)
	}
	return captured, nil
}

// validateLibraryRecordingSearchReplay runs with the configuration gate and
// operation row already locked, and holds the source stable through commit.
func validateLibraryRecordingSearchReplay(ctx context.Context, tx bun.Tx, operation *Operation) error {
	if operation.Kind != "provider_recording_search" || operation.State != "running" ||
		operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil || operation.ProviderCacheKey == nil {
		return ErrLibraryRecordingSearchCacheUnavailable
	}
	var currentIdentity string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &currentIdentity); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLibraryRecordingSearchConfigurationChanged
		}
		return err
	}
	var sourceProviderID uuid.UUID
	var sourceIdentity string
	if err := tx.NewRaw(`SELECT provider_id,configuration_identity FROM provider_source WHERE id=? FOR SHARE`, *operation.ProviderSourceID).Scan(ctx, &sourceProviderID, &sourceIdentity); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLibraryRecordingSearchConfigurationChanged
		}
		return err
	}
	if currentIdentity != *operation.ProviderConfigurationIdentity || sourceIdentity != currentIdentity {
		return ErrLibraryRecordingSearchConfigurationChanged
	}
	var owned bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM library_recording_search_result result
		WHERE result.operation_id=? AND result.provider_id=? AND result.provider_source_id=?
		AND result.configuration_identity=? AND result.cache_key=?
		AND NOT EXISTS (SELECT 1 FROM matching_provider_dependency WHERE request_id=result.operation_id))`,
		operation.ID, sourceProviderID, *operation.ProviderSourceID, currentIdentity, *operation.ProviderCacheKey).Scan(ctx, &owned); err != nil {
		return err
	}
	if !owned {
		return ErrLibraryRecordingSearchCacheUnavailable
	}
	return nil
}

// ReadLibraryRecordingSearchResult reads the operation's captured hits and their local
// identities in one configuration-fenced transaction. A search hit does not
// require, replace, or read the shared recording metadata.
func (repository *LibraryRepository) ReadLibraryRecordingSearchResult(ctx context.Context, operationID, sourceID uuid.UUID, configurationIdentity, cacheKey string, expectedOffset, expectedLimit int) (*LibraryRecordingSearchCacheResult, error) {
	if operationID == uuid.Nil || sourceID == uuid.Nil || configurationIdentity == "" || cacheKey == "" || expectedOffset < 0 || expectedLimit < 1 || expectedLimit > 100 {
		return nil, fmt.Errorf("read library recording search cache: captured provider authority is incomplete")
	}
	var result *LibraryRecordingSearchCacheResult
	// PostgreSQL does not permit row-level FOR SHARE locks in a read-only
	// transaction. This remains a read-only operation at the application level;
	// the writable transaction mode is required only for its consistency locks.
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// Acquire the shared configuration gate before any statement takes a
		// snapshot. At READ COMMITTED each later statement sees the committed
		// configuration after a wait on an exclusive config update.
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("read library recording search cache: lock configuration: %w", err)
		}
		var currentIdentity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &currentIdentity); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrLibraryRecordingSearchConfigurationChanged
			}
			return fmt.Errorf("read library recording search cache: read current configuration: %w", err)
		}
		if currentIdentity != configurationIdentity {
			return ErrLibraryRecordingSearchConfigurationChanged
		}
		var sourceIdentity string
		var sourceProviderID uuid.UUID
		// Refresh writers lock this source row before changing its accepted
		// cache and registry identities. Keep the receipt and its identities
		// consistent while reading them.
		if err := tx.NewRaw(`SELECT provider_id,configuration_identity FROM provider_source WHERE id=? FOR SHARE`, sourceID).Scan(ctx, &sourceProviderID, &sourceIdentity); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrLibraryRecordingSearchConfigurationChanged
			}
			return fmt.Errorf("read library recording search cache: read source: %w", err)
		}
		if sourceProviderID == uuid.Nil || sourceIdentity != configurationIdentity {
			return ErrLibraryRecordingSearchConfigurationChanged
		}
		var payload []byte
		var cacheProviderID uuid.UUID
		if err := tx.NewRaw(`SELECT result.provider_id,result.payload FROM library_recording_search_result result
			JOIN operation ON operation.id=result.operation_id
			WHERE result.operation_id=? AND result.provider_source_id=? AND result.configuration_identity=? AND result.cache_key=?
			AND operation.kind='provider_recording_search' AND operation.state='succeeded'
			AND operation.provider_source_id=result.provider_source_id
			AND operation.provider_configuration_identity=result.configuration_identity AND operation.provider_cache_key=result.cache_key
			AND NOT EXISTS (SELECT 1 FROM matching_provider_dependency WHERE request_id=operation.id)`,
			operationID, sourceID, configurationIdentity, cacheKey).Scan(ctx, &cacheProviderID, &payload); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrLibraryRecordingSearchCacheUnavailable
			}
			return fmt.Errorf("read library recording search cache: read response: %w", err)
		}
		if cacheProviderID != sourceProviderID {
			return ErrLibraryRecordingSearchCacheUnavailable
		}
		var cached libraryRecordingSearchPayload
		if err := json.Unmarshal(payload, &cached); err != nil || cached.Count < 0 || cached.Offset != expectedOffset || len(cached.Recordings) > expectedLimit || cached.Recordings == nil {
			return ErrLibraryRecordingSearchCacheUnavailable
		}
		read := &LibraryRecordingSearchCacheResult{ProviderID: sourceProviderID, Total: cached.Count, Offset: cached.Offset, Items: make([]LibraryRecordingSearchItem, 0, len(cached.Recordings))}
		for _, hit := range cached.Recordings {
			mbid, err := uuid.Parse(hit.ID)
			if err != nil || !strings.EqualFold(hit.ID, mbid.String()) {
				return ErrLibraryRecordingSearchCacheUnavailable
			}
			item, err := readLibraryRecordingSearchItem(ctx, tx, sourceProviderID, mbid.String(), hit)
			if err != nil {
				return err
			}
			read.Items = append(read.Items, item)
		}
		result = read
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

type libraryRecordingSearchHit struct {
	ID           string          `json:"id"`
	Title        string          `json:"title"`
	Length       json.RawMessage `json:"length"`
	ArtistCredit []struct {
		Name       string `json:"name"`
		JoinPhrase string `json:"joinphrase"`
		Artist     struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"artist"`
	} `json:"artist-credit"`
}

func readLibraryRecordingSearchItem(ctx context.Context, tx bun.Tx, providerID uuid.UUID, providerKey string, hit libraryRecordingSearchHit) (LibraryRecordingSearchItem, error) {
	recordingID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+providerKey))
	if hit.Title == "" {
		return LibraryRecordingSearchItem{}, ErrLibraryRecordingSearchCacheUnavailable
	}
	item := LibraryRecordingSearchItem{ProviderRecordingID: recordingID, ProviderKey: providerKey, Title: hit.Title, Artists: make([]LibraryRecordingSearchArtist, 0, len(hit.ArtistCredit))}
	var duration *int64
	if json.Unmarshal(hit.Length, &duration) == nil && duration != nil && *duration >= 0 {
		item.DurationMS = duration
	}
	for _, credit := range hit.ArtistCredit {
		artistID, err := uuid.Parse(credit.Artist.ID)
		if err != nil || !strings.EqualFold(credit.Artist.ID, artistID.String()) {
			continue
		}
		name := credit.Name
		if name == "" {
			name = credit.Artist.Name
		}
		id := artistID.String()
		item.Artists = append(item.Artists, LibraryRecordingSearchArtist{Name: name, JoinPhrase: credit.JoinPhrase, ProviderArtistID: &id})
	}
	var localID uuid.UUID
	err := tx.NewRaw(`SELECT local_recording_id FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=?`, providerID, recordingID).Scan(ctx, &localID)
	if err == nil {
		item.LocalRecordingID = &localID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return LibraryRecordingSearchItem{}, fmt.Errorf("read library recording search cache: read local recording mapping: %w", err)
	}
	return item, nil
}
