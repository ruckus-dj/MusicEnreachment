package api

import (
	"context"
	"net/http"
	"reflect"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type catalogMatchSearchInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
	Body      service.CatalogMatchSearch
}

type catalogMatchLookupInput struct {
	ReleaseID uuid.UUID `path:"release_id"`
	Body      service.CatalogMatchLookup
}

type catalogMatchResultInput struct {
	ReleaseID   uuid.UUID `path:"release_id"`
	OperationID uuid.UUID `path:"operation_id"`
}

type catalogMatchStartOutput struct {
	Status int
	Body   service.CatalogMatchStart
}

func catalogMatchStarted(result service.CatalogMatchStart, err error) (*catalogMatchStartOutput, error) {
	if err != nil {
		return nil, catalogMatchError(err)
	}
	output := &catalogMatchStartOutput{Status: http.StatusOK, Body: result}
	if result.OperationID != nil {
		output.Status = http.StatusAccepted
	}
	return output, nil
}

// POST /search {provider,query,offset,limit} and /lookup {provider,selected,
// search_operation_id?} return 200 {page} / {edition} for Local. MusicBrainz
// returns 202 {operation_id}. After /operations/{operation_id} succeeds,
// GET /search/{operation_id} or /lookup/{operation_id} returns the page or
// edition directly. Pass items[].id as selected, with search_operation_id
// for MB page selections. Direct MBIDs and release URLs need no page.
// Only lookup supplies edition_id for /candidate. Neither action applies a match.
func registerCatalogMatchSearch(api huma.API, rematch *service.LibraryReleaseRematch, operation func(string, string, string) huma.Operation) {
	start := func(id, path, summary string) huma.Operation {
		op := operation(id, path, summary)
		op.Responses = map[string]*huma.Response{
			"202": {
				Description: "MusicBrainz operation accepted",
				Content: map[string]*huma.MediaType{
					"application/json": {Schema: api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[service.CatalogMatchStart](), true, "")},
				},
			},
		}
		return op
	}
	search := start("search-catalog-match", "/search", "Search Local or MusicBrainz editions for a published album")
	huma.Register(api, search, func(ctx context.Context, input *catalogMatchSearchInput) (*catalogMatchStartOutput, error) {
		return catalogMatchStarted(rematch.SearchCatalogMatch(ctx, input.ReleaseID, input.Body))
	})
	lookup := start("lookup-catalog-match", "/lookup", "Resolve a Local edition or acquire an exact MusicBrainz release")
	huma.Register(api, lookup, func(ctx context.Context, input *catalogMatchLookupInput) (*catalogMatchStartOutput, error) {
		return catalogMatchStarted(rematch.LookupCatalogMatch(ctx, input.ReleaseID, input.Body))
	})
	type pageOutput struct {
		Body service.CatalogMatchResults
	}
	type editionOutput struct {
		Body persistence.CatalogMatchEdition
	}
	page := operation("get-catalog-match-search", "/search/{operation_id}", "Read an accepted MusicBrainz release page")
	page.Method = http.MethodGet
	huma.Register(api, page, func(ctx context.Context, input *catalogMatchResultInput) (*pageOutput, error) {
		result, err := rematch.CatalogMatchSearchResult(ctx, input.ReleaseID, input.OperationID)
		if err != nil {
			return nil, catalogMatchError(err)
		}
		return &pageOutput{Body: result}, nil
	})
	edition := operation("get-catalog-match-lookup", "/lookup/{operation_id}", "Resolve a fresh MusicBrainz lookup to a candidate edition")
	edition.Method = http.MethodGet
	huma.Register(api, edition, func(ctx context.Context, input *catalogMatchResultInput) (*editionOutput, error) {
		result, err := rematch.CatalogMatchLookupResult(ctx, input.ReleaseID, input.OperationID)
		if err != nil {
			return nil, catalogMatchError(err)
		}
		return &editionOutput{Body: result}, nil
	})
}

func registerCatalogMatchRefresh(api huma.API, rematch *service.LibraryReleaseRematch, operation func(string, string, string) huma.Operation) {
	type actionOutput struct {
		Body persistence.CatalogMatchRefreshAction
	}
	action := operation("get-catalog-match-refresh-action", "/lookup/{operation_id}/refresh", "Check refresh authority after a lookup requires refresh")
	action.Method = http.MethodGet
	huma.Register(api, action, func(ctx context.Context, input *catalogMatchResultInput) (*actionOutput, error) {
		result, err := rematch.CatalogMatchRefreshAction(ctx, input.ReleaseID, input.OperationID)
		if err != nil {
			return nil, catalogMatchError(err)
		}
		return &actionOutput{Body: result}, nil
	})
	type refreshInput struct {
		ReleaseID uuid.UUID `path:"release_id"`
		Body      persistence.CatalogMatchRefreshRequest
	}
	refresh := operation("refresh-catalog-match", "/refresh", "Refresh a linked or accepted detached MusicBrainz edition. This may republish files.")
	refresh.DefaultStatus = http.StatusAccepted
	huma.Register(api, refresh, func(ctx context.Context, input *refreshInput) (*catalogMatchStartOutput, error) {
		return catalogMatchStarted(rematch.RefreshCatalogMatch(ctx, input.ReleaseID, input.Body))
	})
	type statusOutput struct {
		Body persistence.CatalogMatchRefreshStatus
	}
	status := operation("get-catalog-match-refresh", "/refresh/{request_id}", "Recover a refresh and recheck the edition before a new preview")
	status.Method = http.MethodGet
	huma.Register(api, status, func(ctx context.Context, input *catalogMatchReceiptInput) (*statusOutput, error) {
		result, err := rematch.CatalogMatchRefreshStatus(ctx, input.ReleaseID, input.RequestID)
		if err != nil {
			return nil, catalogMatchError(err)
		}
		return &statusOutput{Body: result}, nil
	})
}
