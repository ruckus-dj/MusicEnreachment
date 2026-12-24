package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var (
	ErrLibraryRecordingSearchInvalid              = errors.New("library recording search is invalid")
	ErrLibraryRecordingSearchUnavailable          = errors.New("library recording search is unavailable")
	ErrLibraryRecordingSearchNotFound             = errors.New("library recording search was not found")
	ErrLibraryRecordingSearchConflict             = errors.New("library recording search result is not current")
	ErrLibraryRecordingSearchConfigurationChanged = errors.New("MusicBrainz recording search configuration changed")
)

type libraryRecordingSearchStarter interface {
	StartProviderOperation(context.Context, string, string, int, int, bool) (*persistence.Operation, error)
}

type libraryRecordingSearchRequestReader interface {
	ReadLibraryRecordingSearchRequest(context.Context, uuid.UUID) (*persistence.LibraryRecordingSearchRequest, error)
}

type libraryRecordingSearchRepository interface {
	ReadLibraryRecordingSearchResult(context.Context, persistence.LibraryRecordingSearchRequest) (*persistence.LibraryRecordingSearchCacheResult, error)
}

type LibraryRecordingSearch struct {
	provider   libraryRecordingSearchStarter
	requests   libraryRecordingSearchRequestReader
	repository libraryRecordingSearchRepository
}

type LibraryRecordingSearchArtist struct {
	Name             string  `json:"name"`
	JoinPhrase       string  `json:"join_phrase"`
	ProviderArtistID *string `json:"provider_artist_id" nullable:"true"`
}

type LibraryRecordingSearchItem struct {
	ProviderID          uuid.UUID                      `json:"provider_id"`
	ProviderSourceID    uuid.UUID                      `json:"provider_source_id"`
	ProviderRecordingID uuid.UUID                      `json:"provider_recording_id"`
	ProviderKey         string                         `json:"provider_key"`
	Title               string                         `json:"title"`
	Artists             []LibraryRecordingSearchArtist `json:"artists" nullable:"false"`
	DurationMS          *int64                         `json:"duration_ms" nullable:"true"`
	LocalRecordingID    *uuid.UUID                     `json:"local_recording_id" nullable:"true"`
}

type LibraryRecordingSearchResult struct {
	OperationID           uuid.UUID                    `json:"operation_id"`
	ProviderSourceID      uuid.UUID                    `json:"provider_source_id"`
	ConfigurationIdentity string                       `json:"configuration_identity"`
	Total                 int                          `json:"total"`
	Offset                int                          `json:"offset"`
	Limit                 int                          `json:"limit"`
	Items                 []LibraryRecordingSearchItem `json:"items" nullable:"false"`
}

func NewLibraryRecordingSearch(provider libraryRecordingSearchStarter, requests libraryRecordingSearchRequestReader, repository libraryRecordingSearchRepository) *LibraryRecordingSearch {
	return &LibraryRecordingSearch{provider: provider, requests: requests, repository: repository}
}

func (search *LibraryRecordingSearch) Start(ctx context.Context, query string, offset, limit int) (*persistence.Operation, error) {
	if strings.TrimSpace(query) == "" || offset < 0 || limit < 1 || limit > 100 {
		return nil, ErrLibraryRecordingSearchInvalid
	}
	if search == nil || search.provider == nil {
		return nil, ErrLibraryRecordingSearchUnavailable
	}
	operation, err := search.provider.StartProviderOperation(ctx, "recording_search", query, offset, limit, false)
	if err != nil {
		return nil, err
	}
	if operation == nil || operation.ID == uuid.Nil {
		return nil, ErrLibraryRecordingSearchUnavailable
	}
	return operation, nil
}

func (search *LibraryRecordingSearch) Result(ctx context.Context, operationID uuid.UUID) (*LibraryRecordingSearchResult, error) {
	if operationID == uuid.Nil {
		return nil, ErrLibraryRecordingSearchNotFound
	}
	if search == nil || search.requests == nil || search.repository == nil {
		return nil, ErrLibraryRecordingSearchUnavailable
	}
	request, err := search.requests.ReadLibraryRecordingSearchRequest(ctx, operationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLibraryRecordingSearchNotFound
	}
	if errors.Is(err, persistence.ErrLibraryRecordingSearchCacheUnavailable) {
		return nil, ErrLibraryRecordingSearchConflict
	}
	if err != nil {
		return nil, fmt.Errorf("read library recording search request: %w", err)
	}
	cacheResult, err := search.repository.ReadLibraryRecordingSearchResult(ctx, *request)
	if errors.Is(err, persistence.ErrLibraryRecordingSearchConfigurationChanged) {
		return nil, ErrLibraryRecordingSearchConfigurationChanged
	}
	if errors.Is(err, persistence.ErrLibraryRecordingSearchCacheUnavailable) {
		return nil, ErrLibraryRecordingSearchConflict
	}
	if err != nil {
		return nil, fmt.Errorf("read library recording search cache: %w", err)
	}
	result := &LibraryRecordingSearchResult{
		OperationID: operationID, ProviderSourceID: request.ProviderSourceID,
		ConfigurationIdentity: request.ConfigurationIdentity,
		Total:                 cacheResult.Total, Offset: cacheResult.Offset, Limit: request.Limit,
		Items: make([]LibraryRecordingSearchItem, 0, len(cacheResult.Items)),
	}
	for _, item := range cacheResult.Items {
		artists := make([]LibraryRecordingSearchArtist, 0, len(item.Artists))
		for _, artist := range item.Artists {
			artists = append(artists, LibraryRecordingSearchArtist{Name: artist.Name, JoinPhrase: artist.JoinPhrase, ProviderArtistID: artist.ProviderArtistID})
		}
		result.Items = append(result.Items, LibraryRecordingSearchItem{
			ProviderID: cacheResult.ProviderID, ProviderSourceID: request.ProviderSourceID,
			ProviderRecordingID: item.ProviderRecordingID, ProviderKey: item.ProviderKey,
			Title: item.Title, Artists: artists, DurationMS: item.DurationMS, LocalRecordingID: item.LocalRecordingID,
		})
	}
	return result, nil
}
