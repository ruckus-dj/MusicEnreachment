package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type catalogRefreshAdmission interface {
	AdmitCatalogMatchRefresh(context.Context, persistence.RiverInserter, river.JobArgs, uuid.UUID, uuid.UUID, persistence.CatalogMatchRefreshRequest) error
}

// A lost POST can be recovered by request ID using the operation primary
// key. Scope the ID to this purpose and still verify the album and intent.
func catalogRefreshOperationID(request uuid.UUID) uuid.UUID {
	return uuid.NewHash(sha256.New(), uuid.NameSpaceURL, []byte("melotrove/catalog-match/refresh/"+request.String()), 8)
}

func catalogMatchDelivery(op *persistence.Operation) bool {
	if op.Kind != "provider_release_lookup" {
		return false
	}
	var intent providerFetchIntent
	if json.Unmarshal(op.InputSnapshot, &intent) != nil {
		return false
	}
	if op.ProviderExplicitRefresh {
		return intent.CatalogMatchRefresh != nil && op.ID == catalogRefreshOperationID(intent.CatalogMatchRefresh.RequestID)
	}
	return intent.CatalogMatchReleaseID != nil
}

// A committed response belongs to the operation even if the cache has
// since advanced. Result readers independently validate current evidence.
func savedCatalogMatchResponse(op *persistence.Operation) bool {
	return op.ProviderResultKind != nil && *op.ProviderResultKind == "response" &&
		op.ProviderResultEpoch != nil && *op.ProviderResultEpoch == op.ProviderExecutionEpoch && catalogMatchDelivery(op)
}

func (service *LibraryReleaseRematch) CatalogMatchRefreshAction(ctx context.Context, release, lookup uuid.UUID) (persistence.CatalogMatchRefreshAction, error) {
	if service == nil || service.library == nil {
		return persistence.CatalogMatchRefreshAction{}, ErrLibraryReleaseRematchUnavailable
	}
	if release == uuid.Nil || lookup == uuid.Nil {
		return persistence.CatalogMatchRefreshAction{}, persistence.ErrCatalogMatchInvalid
	}
	return service.library.CatalogMatchRefreshAction(ctx, release, lookup)
}

func (service *LibraryReleaseRematch) RefreshCatalogMatch(ctx context.Context, release uuid.UUID, request persistence.CatalogMatchRefreshRequest) (CatalogMatchStart, error) {
	if service == nil || service.provider == nil || service.provider.river == nil {
		return CatalogMatchStart{}, ErrLibraryReleaseRematchUnavailable
	}
	starter, ok := service.provider.operations.(catalogRefreshAdmission)
	if !ok {
		return CatalogMatchStart{}, ErrLibraryReleaseRematchUnavailable
	}
	id := catalogRefreshOperationID(request.RequestID)
	if err := starter.AdmitCatalogMatchRefresh(ctx, service.provider.river, ProviderFetchOperationArgs{OperationID: id}, id, release, request); err != nil {
		return CatalogMatchStart{}, err
	}
	return CatalogMatchStart{OperationID: &id}, nil
}

func (service *LibraryReleaseRematch) CatalogMatchRefreshStatus(ctx context.Context, release, request uuid.UUID) (persistence.CatalogMatchRefreshStatus, error) {
	if service == nil || service.library == nil {
		return persistence.CatalogMatchRefreshStatus{}, ErrLibraryReleaseRematchUnavailable
	}
	if release == uuid.Nil || request == uuid.Nil {
		return persistence.CatalogMatchRefreshStatus{}, persistence.ErrCatalogMatchInvalid
	}
	return service.library.CatalogMatchRefreshStatus(ctx, release, request, catalogRefreshOperationID(request))
}
