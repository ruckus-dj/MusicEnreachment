package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type libraryMusicBrainzRematchStartInput struct {
	Kind    string    `path:"kind" enum:"artist,recording"`
	LocalID uuid.UUID `path:"local_id" format:"uuid"`
	Body    libraryReleaseRematchSelection
}

type libraryMusicBrainzRematchCandidateInput struct {
	Kind       string    `path:"kind" enum:"artist,recording"`
	LocalID    uuid.UUID `path:"local_id" format:"uuid"`
	OldMBID    uuid.UUID `query:"old_mbid" required:"true" format:"uuid"`
	TargetMBID uuid.UUID `query:"target_mbid" required:"true" format:"uuid"`
}

type libraryMusicBrainzRematchCandidateOutput struct {
	Body persistence.LibraryMusicBrainzRematchCandidate
}

type libraryMusicBrainzRematchConfirmInput struct {
	Kind    string    `path:"kind" enum:"artist,recording"`
	LocalID uuid.UUID `path:"local_id" format:"uuid"`
	Body    struct {
		OldMBID       uuid.UUID `json:"old_mbid"`
		TargetMBID    uuid.UUID `json:"target_mbid"`
		PreviewDigest string    `json:"preview_digest" minLength:"64" maxLength:"64"`
	}
}

func registerLibraryMusicBrainzRematch(api huma.API, rematch *service.LibraryReleaseRematch, operations *service.Operations) {
	const root = "/library/musicbrainz/rematch/{kind}/{local_id}"
	errorStatuses := []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable}
	huma.Register(api, huma.Operation{
		OperationID: "start-library-music-brainz-rematch-lookup", Method: http.MethodPost, Path: root + "/lookup",
		Summary: "Look up a proposed MusicBrainz entity for manual rematching", Tags: []string{"Library"},
		DefaultStatus: http.StatusAccepted, Errors: errorStatuses,
	}, func(ctx context.Context, input *libraryMusicBrainzRematchStartInput) (*libraryMusicBrainzRefreshOutput, error) {
		if rematch == nil || operations == nil {
			return nil, libraryReleaseRematchError(service.ErrLibraryReleaseRematchUnavailable)
		}
		id, err := rematch.StartEntity(ctx, input.Kind, input.LocalID, input.Body.OldMBID, input.Body.TargetMBID)
		if err != nil {
			return nil, libraryReleaseRematchError(err)
		}
		snapshot, err := operations.Snapshot(ctx, id)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read the admitted MusicBrainz operation")
		}
		operations.Notify(id)
		return &libraryMusicBrainzRefreshOutput{Status: http.StatusAccepted, Body: operationOutput(snapshot).Body}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "get-library-music-brainz-rematch-candidate", Method: http.MethodGet, Path: root + "/candidate",
		Summary: "Read a verified MusicBrainz entity rematch candidate", Tags: []string{"Library"}, Errors: errorStatuses,
	}, func(ctx context.Context, input *libraryMusicBrainzRematchCandidateInput) (*libraryMusicBrainzRematchCandidateOutput, error) {
		result, err := rematch.EntityCandidate(ctx, persistence.LibraryMusicBrainzRematchIntent{
			Kind: input.Kind, LocalID: input.LocalID, OldMBID: input.OldMBID, TargetMBID: input.TargetMBID,
		})
		if err != nil {
			return nil, libraryReleaseRematchError(err)
		}
		return &libraryMusicBrainzRematchCandidateOutput{Body: result}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "confirm-library-music-brainz-rematch", Method: http.MethodPost, Path: root + "/confirm",
		Summary: "Confirm a MusicBrainz entity rematch candidate", Tags: []string{"Library"},
		DefaultStatus: http.StatusNoContent, Errors: errorStatuses,
	}, func(ctx context.Context, input *libraryMusicBrainzRematchConfirmInput) (*libraryReleaseRematchConfirmOutput, error) {
		err := rematch.ConfirmEntity(ctx, persistence.LibraryMusicBrainzRematchIntent{
			Kind: input.Kind, LocalID: input.LocalID, OldMBID: input.Body.OldMBID, TargetMBID: input.Body.TargetMBID,
		}, input.Body.PreviewDigest)
		if err != nil {
			return nil, libraryReleaseRematchError(err)
		}
		return &libraryReleaseRematchConfirmOutput{}, nil
	})
}
