package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type libraryMetadataBody struct {
	ExpectedRevision int64                      `json:"expected_revision"`
	Changes          map[string]json.RawMessage `json:"changes"`
}
type libraryArtistMetadataBody struct {
	ExpectedRevision int64                      `json:"expected_revision"`
	Changes          map[string]json.RawMessage `json:"changes,omitempty"`
	Name             *string                    `json:"name,omitempty"`
	Disambiguation   *string                    `json:"disambiguation,omitempty"`
}
type libraryMetadataResponse struct {
	Envelope           librarymetadata.Envelope `json:"envelope"`
	Revision           int64                    `json:"revision"`
	PublicationApplied bool                     `json:"publication_applied"`
}
type libraryMetadataOutput struct {
	Body libraryMetadataResponse `json:"body"`
}

// LibraryMetadataGetResponse is the common read-only metadata display.
type LibraryMetadataGetResponse struct {
	Envelope                          librarymetadata.Envelope                   `json:"envelope"`
	Revision                          int64                                      `json:"revision"`
	PublicationApplied                bool                                       `json:"publication_applied"`
	ProviderGenreBaseline             *service.ProviderGenreBaseline             `json:"provider_genre_baseline,omitempty"`
	ProviderReleaseIdentifierBaseline *service.ProviderReleaseIdentifierBaseline `json:"provider_release_identifier_baseline,omitempty"`
	ArtistCreditBaseline              []service.LibraryMetadataArtistCredit      `json:"artist_credit_baseline"`
	EffectiveArtistCredit             *service.EffectiveArtistCredit             `json:"effective_artist_credit,omitempty"`
	EffectiveKey                      *librarymetadata.ResolvedField             `json:"effective_key,omitempty"`
}
type libraryMetadataGetOutput struct {
	Body LibraryMetadataGetResponse `json:"body"`
}
type libraryReleaseMetadataGetResponse struct {
	LibraryMetadataGetResponse
	ProviderLinks []LibraryProviderLinkResponse `json:"provider_links" nullable:"false"`
}
type libraryReleaseMetadataGetOutput struct {
	Body libraryReleaseMetadataGetResponse `json:"body"`
}
type libraryRecordingMetadataGetResponse struct {
	LibraryMetadataGetResponse
	ProviderLinks    []LibraryProviderLinkResponse   `json:"provider_links" nullable:"false"`
	MusicBrainzIssue *MusicBrainzLookupIssueResponse `json:"musicbrainz_issue,omitempty"`
}
type libraryRecordingMetadataGetOutput struct {
	Body libraryRecordingMetadataGetResponse `json:"body"`
}
type libraryPositionMetadataGetResponse struct {
	LibraryMetadataGetResponse
	ProviderLinks []LibraryProviderLinkResponse `json:"provider_links" nullable:"false"`
}
type libraryPositionMetadataGetOutput struct {
	Body libraryPositionMetadataGetResponse `json:"body"`
}

func libraryMetadataGetBody(result service.LibraryMetadataDisplayResult) LibraryMetadataGetResponse {
	return LibraryMetadataGetResponse{
		Envelope:                          result.Metadata.Envelope,
		Revision:                          result.Metadata.Revision,
		ProviderGenreBaseline:             result.ProviderGenreBaseline,
		ProviderReleaseIdentifierBaseline: result.ProviderReleaseIdentifierBaseline,
		ArtistCreditBaseline:              result.ArtistCreditBaseline,
		EffectiveArtistCredit:             result.EffectiveArtistCredit,
		EffectiveKey:                      result.EffectiveKey,
	}
}

type libraryMetadataReleaseInput struct {
	ReleaseID string              `path:"release_id"`
	Body      libraryMetadataBody `json:"body"`
}
type libraryMetadataPositionInput struct {
	ReleaseID  string              `path:"release_id"`
	PositionID string              `path:"position_id"`
	Body       libraryMetadataBody `json:"body"`
}
type libraryMetadataTrackInput struct {
	TrackID string              `path:"track_id"`
	Body    libraryMetadataBody `json:"body"`
}
type libraryMetadataRecordingInput struct {
	RecordingID string              `path:"recording_id"`
	Body        libraryMetadataBody `json:"body"`
}
type libraryMetadataReleaseGetInput struct {
	ReleaseID string `path:"release_id"`
}
type libraryMetadataPositionGetInput struct {
	ReleaseID  string `path:"release_id"`
	PositionID string `path:"position_id"`
}
type libraryMetadataTrackGetInput struct {
	TrackID string `path:"track_id"`
}
type libraryMetadataRecordingGetInput struct {
	RecordingID string `path:"recording_id"`
}
type libraryMetadataArtistInput struct {
	ArtistID string                    `path:"artist_id"`
	Body     libraryArtistMetadataBody `json:"body"`
}
type libraryMetadataArtistGetInput struct {
	ArtistID string `path:"artist_id"`
}

func registerLibraryMetadata(api huma.API, metadata *service.LibraryMetadataService) {
	register := func(ctx context.Context, scope librarymetadata.Scope, releaseID, ownerID uuid.UUID, body *libraryMetadataBody) (*libraryMetadataOutput, error) {
		if metadata == nil {
			return nil, huma.Error503ServiceUnavailable("library metadata is unavailable")
		}
		var result service.LibraryMetadataResult
		var err error
		result, err = metadata.Update(ctx, scope, releaseID, ownerID, body.ExpectedRevision, body.Changes)
		switch {
		case errors.Is(err, service.ErrLibraryMetadataInvalidRequest):
			return nil, huma.Error400BadRequest("library metadata request is invalid")
		case errors.Is(err, service.ErrLibraryMetadataNotFound):
			return nil, huma.Error404NotFound("library metadata owner not found")
		case errors.Is(err, service.ErrLibraryMetadataConflict):
			return nil, huma.Error409Conflict("library metadata revision is stale")
		case err != nil:
			return nil, huma.Error503ServiceUnavailable("library metadata is unavailable")
		default:
			return &libraryMetadataOutput{Body: libraryMetadataResponse{Envelope: result.Envelope, Revision: result.Revision, PublicationApplied: false}}, nil
		}
	}
	readDisplay := func(ctx context.Context, scope librarymetadata.Scope, releaseID, ownerID uuid.UUID) (service.LibraryMetadataDisplayResult, error) {
		if metadata == nil {
			return service.LibraryMetadataDisplayResult{}, huma.Error503ServiceUnavailable("library metadata is unavailable")
		}
		result, err := metadata.ReadDisplay(ctx, scope, releaseID, ownerID)
		switch {
		case errors.Is(err, service.ErrLibraryMetadataNotFound):
			return service.LibraryMetadataDisplayResult{}, huma.Error404NotFound("library metadata owner not found")
		case err != nil:
			return service.LibraryMetadataDisplayResult{}, huma.Error503ServiceUnavailable("library metadata is unavailable")
		default:
			return result, nil
		}
	}
	read := func(ctx context.Context, scope librarymetadata.Scope, releaseID, ownerID uuid.UUID) (*libraryMetadataGetOutput, error) {
		result, err := readDisplay(ctx, scope, releaseID, ownerID)
		if err != nil {
			return nil, err
		}
		return &libraryMetadataGetOutput{Body: libraryMetadataGetBody(result)}, nil
	}
	readDesired := func(ctx context.Context, scope librarymetadata.Scope, releaseID, ownerID uuid.UUID) (*libraryMetadataOutput, error) {
		if metadata == nil {
			return nil, huma.Error503ServiceUnavailable("library metadata is unavailable")
		}
		result, err := metadata.Read(ctx, scope, releaseID, ownerID)
		switch {
		case errors.Is(err, service.ErrLibraryMetadataNotFound):
			return nil, huma.Error404NotFound("library metadata owner not found")
		case err != nil:
			return nil, huma.Error503ServiceUnavailable("library metadata is unavailable")
		default:
			return &libraryMetadataOutput{Body: libraryMetadataResponse{Envelope: result.Envelope, Revision: result.Revision, PublicationApplied: false}}, nil
		}
	}
	parse := func(value string) (uuid.UUID, error) {
		id, err := uuid.Parse(value)
		if err != nil {
			return uuid.Nil, err
		}
		if id == uuid.Nil {
			return uuid.Nil, fmt.Errorf("empty UUID")
		}
		return id, nil
	}
	for _, spec := range []struct {
		scope     librarymetadata.Scope
		path      string
		operation string
	}{{librarymetadata.ScopeArtist, "/library/artists/{artist_id}/metadata", "library-artist-metadata"}, {librarymetadata.ScopeRelease, "/library/releases/{release_id}/metadata", "library-release-metadata"}, {librarymetadata.ScopeRecording, "/library/recordings/{recording_id}/metadata", "library-recording-metadata"}, {librarymetadata.ScopeTrack, "/library/tracks/{track_id}/metadata", "library-track-metadata"}, {librarymetadata.ScopePosition, "/library/releases/{release_id}/positions/{position_id}/metadata", "library-position-metadata"}} {
		s := spec
		switch s.scope {
		case librarymetadata.ScopeArtist:
			huma.Register(api, huma.Operation{OperationID: "get-" + s.operation, Method: http.MethodGet, Path: s.path, Summary: "Read desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataArtistGetInput) (*libraryMetadataGetOutput, error) {
				id, e := parse(in.ArtistID)
				if e != nil {
					return nil, huma.Error400BadRequest("library artist ID is invalid")
				}
				return read(ctx, s.scope, uuid.Nil, id)
			})
			huma.Register(api, huma.Operation{OperationID: "patch-" + s.operation, Method: http.MethodPatch, Path: s.path, Summary: "Update desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataArtistInput) (*libraryMetadataOutput, error) {
				id, e := parse(in.ArtistID)
				if e != nil {
					return nil, huma.Error400BadRequest("library artist ID is invalid")
				}
				if metadata == nil {
					return nil, huma.Error503ServiceUnavailable("library metadata is unavailable")
				}
				result, err := metadata.UpdateArtist(ctx, id, in.Body.ExpectedRevision, in.Body.Changes, in.Body.Name, in.Body.Disambiguation)
				switch {
				case errors.Is(err, service.ErrLibraryMetadataInvalidRequest):
					return nil, huma.Error400BadRequest("library metadata request is invalid")
				case errors.Is(err, service.ErrLibraryMetadataNotFound):
					return nil, huma.Error404NotFound("library metadata owner not found")
				case errors.Is(err, service.ErrLibraryMetadataConflict):
					return nil, huma.Error409Conflict("library metadata revision is stale")
				case err != nil:
					return nil, huma.Error503ServiceUnavailable("library metadata is unavailable")
				default:
					return &libraryMetadataOutput{Body: libraryMetadataResponse{Envelope: result.Envelope, Revision: result.Revision, PublicationApplied: false}}, nil
				}
			})
		case librarymetadata.ScopeRelease:
			huma.Register(api, huma.Operation{OperationID: "get-" + s.operation, Method: http.MethodGet, Path: s.path, Summary: "Read desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataReleaseGetInput) (*libraryReleaseMetadataGetOutput, error) {
				id, e := parse(in.ReleaseID)
				if e != nil {
					return nil, huma.Error400BadRequest("library release ID is invalid")
				}
				result, err := readDisplay(ctx, s.scope, id, id)
				if err != nil {
					return nil, err
				}
				return &libraryReleaseMetadataGetOutput{Body: libraryReleaseMetadataGetResponse{
					LibraryMetadataGetResponse: libraryMetadataGetBody(result),
					ProviderLinks:              libraryProviderLinks(result.ProviderReleaseLinks),
				}}, nil
			})
			huma.Register(api, huma.Operation{OperationID: "patch-" + s.operation, Method: http.MethodPatch, Path: s.path, Summary: "Update desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataReleaseInput) (*libraryMetadataOutput, error) {
				id, e := parse(in.ReleaseID)
				if e != nil {
					return nil, huma.Error400BadRequest("library release ID is invalid")
				}
				return register(ctx, s.scope, id, id, &in.Body)
			})
		case librarymetadata.ScopeRecording:
			huma.Register(api, huma.Operation{OperationID: "get-" + s.operation, Method: http.MethodGet, Path: s.path, Summary: "Read desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataRecordingGetInput) (*libraryRecordingMetadataGetOutput, error) {
				id, e := parse(in.RecordingID)
				if e != nil {
					return nil, huma.Error400BadRequest("library recording ID is invalid")
				}
				result, err := readDisplay(ctx, s.scope, uuid.Nil, id)
				if err != nil {
					return nil, err
				}
				return &libraryRecordingMetadataGetOutput{Body: libraryRecordingMetadataGetResponse{
					LibraryMetadataGetResponse: libraryMetadataGetBody(result),
					ProviderLinks:              libraryProviderLinks(result.ProviderRecordingLinks),
					MusicBrainzIssue:           libraryMusicBrainzIssue(result.MusicBrainzIssue),
				}}, nil
			})
			huma.Register(api, huma.Operation{OperationID: "patch-" + s.operation, Method: http.MethodPatch, Path: s.path, Summary: "Update desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataRecordingInput) (*libraryMetadataOutput, error) {
				id, e := parse(in.RecordingID)
				if e != nil {
					return nil, huma.Error400BadRequest("library recording ID is invalid")
				}
				return register(ctx, s.scope, uuid.Nil, id, &in.Body)
			})
		case librarymetadata.ScopeTrack:
			huma.Register(api, huma.Operation{OperationID: "get-" + s.operation, Method: http.MethodGet, Path: s.path, Summary: "Read desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataTrackGetInput) (*libraryMetadataOutput, error) {
				id, e := parse(in.TrackID)
				if e != nil {
					return nil, huma.Error400BadRequest("library track ID is invalid")
				}
				return readDesired(ctx, s.scope, uuid.Nil, id)
			})
			huma.Register(api, huma.Operation{OperationID: "patch-" + s.operation, Method: http.MethodPatch, Path: s.path, Summary: "Update desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataTrackInput) (*libraryMetadataOutput, error) {
				id, e := parse(in.TrackID)
				if e != nil {
					return nil, huma.Error400BadRequest("library track ID is invalid")
				}
				return register(ctx, s.scope, uuid.Nil, id, &in.Body)
			})
		case librarymetadata.ScopePosition:
			huma.Register(api, huma.Operation{OperationID: "get-" + s.operation, Method: http.MethodGet, Path: s.path, Summary: "Read desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataPositionGetInput) (*libraryPositionMetadataGetOutput, error) {
				r, e := parse(in.ReleaseID)
				if e != nil {
					return nil, huma.Error400BadRequest("library release ID is invalid")
				}
				p, e := parse(in.PositionID)
				if e != nil {
					return nil, huma.Error400BadRequest("library position ID is invalid")
				}
				result, err := readDisplay(ctx, s.scope, r, p)
				if err != nil {
					return nil, err
				}
				return &libraryPositionMetadataGetOutput{Body: libraryPositionMetadataGetResponse{
					LibraryMetadataGetResponse: libraryMetadataGetBody(result),
					ProviderLinks:              libraryProviderLinks(result.ProviderPositionLinks),
				}}, nil
			})
			huma.Register(api, huma.Operation{OperationID: "patch-" + s.operation, Method: http.MethodPatch, Path: s.path, Summary: "Update desired local metadata", Tags: []string{"Library"}}, func(ctx context.Context, in *libraryMetadataPositionInput) (*libraryMetadataOutput, error) {
				r, e := parse(in.ReleaseID)
				if e != nil {
					return nil, huma.Error400BadRequest("library release ID is invalid")
				}
				p, e := parse(in.PositionID)
				if e != nil {
					return nil, huma.Error400BadRequest("library position ID is invalid")
				}
				return register(ctx, s.scope, r, p, &in.Body)
			})
		}
	}
}
