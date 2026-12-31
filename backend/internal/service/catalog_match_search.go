package service

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type CatalogMatchSearch struct {
	Provider string `json:"provider" enum:"local,musicbrainz"`
	Query    string `json:"query" minLength:"1" maxLength:"1024"`
	Offset   int    `json:"offset" minimum:"0" maximum:"2147483647"`
	Limit    int    `json:"limit" minimum:"1" maximum:"100"`
}

type CatalogMatchLookup struct {
	Provider          string     `json:"provider" enum:"local,musicbrainz"`
	Selected          string     `json:"selected" minLength:"1" maxLength:"2048"`
	SearchOperationID *uuid.UUID `json:"search_operation_id,omitempty" nullable:"false" doc:"For a MusicBrainz page selection, pass the search operation ID. Omit for direct MBID or URL entry and Local."`
}

type CatalogMatchHit struct {
	ID           uuid.UUID `json:"id"`
	Title        string    `json:"title"`
	ArtistCredit string    `json:"artist_credit,omitempty"`
	Date         string    `json:"date,omitempty"`
	Country      string    `json:"country,omitempty"`
	TrackCount   *int      `json:"track_count,omitempty"`
	URL          string    `json:"url,omitempty"`
}

type CatalogMatchResults struct {
	Provider string            `json:"provider"`
	Offset   int               `json:"offset"`
	Limit    int               `json:"limit"`
	Total    int               `json:"total"`
	Items    []CatalogMatchHit `json:"items" nullable:"false"`
}

// Only the Local branch returns synchronously. A discovery ID is a selection
// key, never authority to bind or an implicit choice of metadata source.
type CatalogMatchStart struct {
	OperationID *uuid.UUID                       `json:"operation_id,omitempty"`
	Page        *CatalogMatchResults             `json:"page,omitempty"`
	Edition     *persistence.CatalogMatchEdition `json:"edition,omitempty"`
}

type catalogMatchAdmission interface {
	AdmitCatalogMatchFetch(context.Context, persistence.RiverInserter, river.JobArgs, persistence.CatalogMatchFetch) error
}

func (service *LibraryReleaseRematch) SearchCatalogMatch(ctx context.Context, release uuid.UUID, input CatalogMatchSearch) (CatalogMatchStart, error) {
	if service == nil || service.library == nil {
		return CatalogMatchStart{}, ErrLibraryReleaseRematchUnavailable
	}
	query := strings.TrimSpace(input.Query)
	if release == uuid.Nil || query == "" || input.Offset < 0 || input.Offset > 2147483647 || input.Limit < 1 || input.Limit > 100 {
		return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
	}
	switch input.Provider {
	case "local":
		page, err := service.library.SearchCatalogMatchLocal(ctx, release, query, input.Offset, input.Limit)
		if err != nil {
			return CatalogMatchStart{}, err
		}
		result := CatalogMatchResults{Provider: "local", Total: page.Total, Offset: page.Offset, Limit: page.Limit, Items: []CatalogMatchHit{}}
		for _, item := range page.Items {
			edition := item.Edition
			if edition == nil || item.ProviderCode != "local" || item.ID == uuid.Nil {
				return CatalogMatchStart{}, persistence.ErrCatalogMatchBlocked
			}
			result.Items = append(result.Items, CatalogMatchHit{
				ID: item.ID, Title: domain.ReleaseTitle(item.Title, edition.Disambiguation), ArtistCredit: edition.ArtistCredit,
				Date: edition.ReleaseDate, Country: edition.Country, TrackCount: &edition.TrackCount,
			})
		}
		return CatalogMatchStart{Page: &result}, nil
	case "musicbrainz":
		return service.startCatalogMatchFetch(ctx, persistence.CatalogMatchFetch{
			ReleaseID: release, Query: query, Offset: input.Offset, Limit: input.Limit,
		})
	default:
		return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
	}
}

func (service *LibraryReleaseRematch) LookupCatalogMatch(ctx context.Context, release uuid.UUID, input CatalogMatchLookup) (CatalogMatchStart, error) {
	if service == nil || service.library == nil {
		return CatalogMatchStart{}, ErrLibraryReleaseRematchUnavailable
	}
	value := strings.TrimSpace(input.Selected)
	if release == uuid.Nil || value == "" {
		return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
	}
	switch input.Provider {
	case "local":
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || !strings.EqualFold(value, id.String()) || input.SearchOperationID != nil {
			return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
		}
		edition, err := service.library.ResolveCatalogMatchEdition(ctx, release, "local", id)
		if err != nil {
			return CatalogMatchStart{}, err
		}
		return CatalogMatchStart{Edition: &edition}, nil
	case "musicbrainz":
		request := persistence.CatalogMatchFetch{ReleaseID: release, Query: value}
		if input.SearchOperationID != nil {
			if *input.SearchOperationID == uuid.Nil {
				return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
			}
			request.SearchID = *input.SearchOperationID
		}
		return service.startCatalogMatchFetch(ctx, request)
	default:
		return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
	}
}

func (service *LibraryReleaseRematch) startCatalogMatchFetch(ctx context.Context, request persistence.CatalogMatchFetch) (CatalogMatchStart, error) {
	fetch := service.provider
	if fetch == nil || fetch.river == nil || service.settings == nil {
		return CatalogMatchStart{}, ErrLibraryReleaseRematchUnavailable
	}
	starter, ok := fetch.operations.(catalogMatchAdmission)
	if !ok {
		return CatalogMatchStart{}, ErrLibraryReleaseRematchUnavailable
	}
	config, err := service.settings.GetMusicBrainzConfig(ctx)
	if err != nil {
		return CatalogMatchStart{}, err
	}
	website := ""
	if config.Mode == "self-hosted" {
		website = config.BaseURL
	}
	target, parseErr := mbcatalog.ParseRematchTarget(request.Query, website)
	kind, query := "release_lookup", target.String()
	if request.Limit > 0 {
		if parseErr == nil {
			if request.Offset != 0 {
				return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
			}
			kind = "release_summary"
		} else {
			manual, err := mbcatalog.ParseManualQuery("release_search", request.Query)
			if err != nil || manual.ProviderKind != "release_search" {
				return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
			}
			kind, query = manual.ProviderKind, manual.ProviderQuery
		}
	} else if parseErr != nil {
		return CatalogMatchStart{}, persistence.ErrCatalogMatchInvalid
	}
	source, err := fetch.resolveMusicBrainzSource(ctx, config)
	if err != nil {
		return CatalogMatchStart{}, err
	}
	op, err := prepareMusicBrainzOperation(source, kind, query, request.Offset, request.Limit, false)
	if err != nil {
		return CatalogMatchStart{}, err
	}
	if kind == "release_lookup" {
		op.InputSnapshot, err = json.Marshal(providerFetchIntent{
			SchemaVersion: 1, MBID: query, CatalogMatchReleaseID: &request.ReleaseID,
		})
		if err != nil {
			return CatalogMatchStart{}, err
		}
	}
	request.Operation = op
	if err := starter.AdmitCatalogMatchFetch(ctx, fetch.river, ProviderFetchOperationArgs{OperationID: op.ID}, request); err != nil {
		return CatalogMatchStart{}, err
	}
	return CatalogMatchStart{OperationID: &op.ID}, nil
}

func (service *LibraryReleaseRematch) CatalogMatchSearchResult(ctx context.Context, release, operation uuid.UUID) (CatalogMatchResults, error) {
	if service == nil || service.library == nil {
		return CatalogMatchResults{}, ErrLibraryReleaseRematchUnavailable
	}
	if release == uuid.Nil || operation == uuid.Nil {
		return CatalogMatchResults{}, persistence.ErrCatalogMatchInvalid
	}
	saved, err := service.library.ReadCatalogMatchPage(ctx, release, operation)
	if err != nil {
		return CatalogMatchResults{}, err
	}
	page, err := mbcatalog.ManualPage("release_search", saved.Payload, false)
	if err != nil || page.Offset != saved.Offset || page.Count < 0 || len(*page.Releases) > saved.Limit {
		return CatalogMatchResults{}, persistence.ErrCatalogMatchBlocked
	}
	result := CatalogMatchResults{Provider: page.Provider, Total: page.Count, Offset: page.Offset, Limit: saved.Limit, Items: []CatalogMatchHit{}}
	for _, card := range *page.Releases {
		var credit strings.Builder
		for _, artist := range card.ArtistCredit {
			name := artist.Name
			if name == "" && artist.Artist != nil {
				name = artist.Artist.Name
			}
			credit.WriteString(name)
			credit.WriteString(artist.JoinPhrase)
		}
		result.Items = append(result.Items, CatalogMatchHit{
			ID: uuid.MustParse(card.ID), Title: card.Title, ArtistCredit: credit.String(), Date: card.Date,
			Country: card.Country, TrackCount: card.TrackCount, URL: card.URL,
		})
	}
	return result, nil
}

func (service *LibraryReleaseRematch) CatalogMatchLookupResult(ctx context.Context, release, operation uuid.UUID) (persistence.CatalogMatchEdition, error) {
	if service == nil || service.library == nil {
		return persistence.CatalogMatchEdition{}, ErrLibraryReleaseRematchUnavailable
	}
	if release == uuid.Nil || operation == uuid.Nil {
		return persistence.CatalogMatchEdition{}, persistence.ErrCatalogMatchInvalid
	}
	return service.library.ResolveCatalogMatchEdition(ctx, release, "musicbrainz", operation)
}
