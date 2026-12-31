package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var ErrManualPickerSearchInvalid = errors.New("manual picker search is invalid")

type manualPickerSearchRepository interface {
	AdmitManualPickerSearch(context.Context, persistence.RiverInserter, persistence.ManualPickerSearchAdmission) (*persistence.Operation, error)
	GetManualPickerSearchResult(context.Context, uuid.UUID, uuid.UUID) (*persistence.ManualPickerSearchResult, error)
}

type ManualPickerSearchService struct {
	repository manualPickerSearchRepository
	providers  matchingAcquisitionProvider
	river      persistence.RiverInserter
}

func NewManualPickerSearchService(repository manualPickerSearchRepository, providers matchingAcquisitionProvider, river persistence.RiverInserter) *ManualPickerSearchService {
	return &ManualPickerSearchService{repository: repository, providers: providers, river: river}
}

func (service *ManualPickerSearchService) Start(ctx context.Context, groupID, requestID uuid.UUID, expectedGroupRevision, kind, query string, offset, limit int) (*persistence.Operation, error) {
	if service == nil || service.repository == nil || service.providers == nil || service.river == nil || groupID == uuid.Nil || requestID == uuid.Nil || expectedGroupRevision == "" ||
		(kind != "artist_search" && kind != "release_search" && kind != "artist_release_browse") || offset < 0 || limit < 1 || limit > 100 {
		return nil, fmt.Errorf("%w: group, request, revision, entity, and page are required", ErrManualPickerSearchInvalid)
	}
	manual, err := mbcatalog.ParseManualQuery(kind, query)
	if err != nil || (manual.ProviderKind == "release_summary" && offset != 0) {
		return nil, fmt.Errorf("%w: invalid query or page", ErrManualPickerSearchInvalid)
	}
	child, err := service.providers.PrepareOperation(ctx, manual.ProviderKind, manual.ProviderQuery, offset, limit, false)
	if err != nil {
		return nil, fmt.Errorf("prepare manual picker provider search: %w", err)
	}
	args := ProviderFetchOperationArgs{OperationID: child.ID}
	canonical, err := json.Marshal(struct {
		GroupID       uuid.UUID `json:"group_id"`
		GroupRevision string    `json:"group_revision"`
		Kind          string    `json:"kind"`
		Query         string    `json:"query"`
		Offset        int       `json:"offset"`
		Limit         int       `json:"limit"`
	}{groupID, expectedGroupRevision, kind, manual.AdmissionQuery, offset, limit})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(canonical)
	return service.repository.AdmitManualPickerSearch(ctx, service.river, persistence.ManualPickerSearchAdmission{
		RequestID: requestID, GroupID: groupID, GroupRevision: expectedGroupRevision, Kind: kind, Digest: digest,
		Query: manual.AdmissionQuery, Offset: offset, Limit: limit, Operation: child, Args: args,
	})
}

type ManualPickerPageResult struct {
	GroupID       uuid.UUID                  `json:"group_id"`
	OperationID   uuid.UUID                  `json:"operation_id"`
	Kind          string                     `json:"kind"`
	Payload       mbcatalog.ManualPickerPage `json:"payload"`
	PayloadSHA256 string                     `json:"payload_sha256"`
	CacheRevision *string                    `json:"cache_revision,omitempty"`
}

func (service *ManualPickerSearchService) Result(ctx context.Context, groupID, operationID uuid.UUID) (*ManualPickerPageResult, error) {
	if service == nil || service.repository == nil || groupID == uuid.Nil || operationID == uuid.Nil {
		return nil, fmt.Errorf("manual picker search result is unavailable")
	}
	result, err := service.repository.GetManualPickerSearchResult(ctx, groupID, operationID)
	if err != nil || result == nil {
		return nil, err
	}
	page, err := mbcatalog.ManualPage(result.Kind, result.Payload, true)
	if err != nil {
		return nil, fmt.Errorf("project manual search page: %w", err)
	}
	// The API digest describes the projection. Keep the frozen evidence intact.
	payload, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	return &ManualPickerPageResult{
		GroupID: result.GroupID, OperationID: result.OperationID, Kind: result.Kind,
		Payload: page, PayloadSHA256: fmt.Sprintf("%x", sha256.Sum256(payload)), CacheRevision: result.CacheRevision,
	}, nil
}

var _ river.JobArgs = ProviderFetchOperationArgs{}
