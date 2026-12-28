package api

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func RegisterAll(api huma.API, dependencies Dependencies) {
	tokens := newPreflightTokens()
	RegisterSetup(api, dependencies.Setup)
	registerSettings(api, dependencies.Setup)
	registerCatalogSettings(api, dependencies)
	registerBackgroundLoadSettings(api, dependencies.Setup, dependencies.BackgroundLoad)
	registerGenreCatalog(api, dependencies.GenreCatalog)
	registerLocalProviderCatalog(api, dependencies.LocalProviderCatalog)
	registerTools(api, dependencies, tokens)
	registerOperations(api, dependencies.Operations, dependencies.OperationsPipeline, dependencies.Setup, dependencies.SourceArtifactCleanup, dependencies.LibraryDeletion)
	registerMatchingRecheckAbandonment(api, dependencies)
	registerSourceCleanupRetry(api, dependencies.SourceCleanupRetries, dependencies.Operations)
	registerSources(api, dependencies)
	registerSourceLocationDetail(api, dependencies)
	registerSourceAnalysis(api, dependencies)
	registerSourceArtifactCleanup(api, dependencies.SourceArtifactCleanup, dependencies.Operations, dependencies.Setup)
	registerIncomingGroups(api, dependencies.IncomingGroups)
	registerIncomingTagEncoding(api, dependencies.IncomingTagEncoding)
	registerMatchingReview(api, dependencies.MatchingReview)
	registerMatchingManual(api, dependencies.MatchingManual)
	registerMatchingLocal(api, dependencies.MatchingLocal)
	huma.Register(api, matchingLocalCreateOperation(), matchingLocalCreateHandler(dependencies.MatchingLocalCreate))
	registerMatchingAuthority(api, dependencies.MatchingAuthority)
	registerManualReleaseSelection(api, dependencies.ManualReleaseSelection)
	registerManualPickerSearch(api, dependencies.ManualPickerSearch)
	registerLibraryReleaseDetail(api, dependencies)
	registerLibraryTagComparison(api, dependencies.LibraryTagComparisons)
	registerLibraryCatalog(api, dependencies.LibraryCatalog)
	registerLibraryRecordingSearch(api, dependencies.LibraryRecordingSearch, dependencies.Operations)
	registerLibraryMusicBrainzRefresh(api, dependencies.LibraryProviderRefresh, dependencies.Operations)
	registerLibraryReleaseRematch(api, dependencies.LibraryReleaseRematch, dependencies.Operations)
	registerCatalogMatch(api, dependencies.LibraryReleaseRematch)
	registerRecordingIdentity(api, dependencies.LibraryReleaseRematch)
	registerLibraryMusicBrainzRematch(api, dependencies.LibraryReleaseRematch, dependencies.Operations)
	registerLibraryReleaseCover(api, dependencies.LibraryReleaseCovers)
	registerLibraryReleaseCoverCandidates(api, dependencies.LibraryReleaseCoverCandidates)
	registerLibraryReleaseCoverGallery(api, dependencies.LibraryReleaseCoverGallery)
	registerProviderArtwork(api, dependencies.ProviderArtwork)
	registerLibraryReleaseCoverApply(api, dependencies.LibraryReleaseCovers, dependencies.Operations)
	registerLibraryMetadata(api, dependencies.LibraryMetadata)
	registerLibraryArtistDetails(api, dependencies.LibraryMetadata)
	registerLibraryArtistPhoto(api, dependencies.LibraryArtistPhotos)
	registerLibraryPublication(api, dependencies)
	registerLibraryFirstPublicationPreview(api, dependencies)
	registerLibraryPublicationSelectionPreview(api, dependencies)
	registerLibraryFirstPublicationAdmission(api, dependencies)
	registerLibraryDeletion(api, dependencies)
}

func registerOperationEvents(router chi.Router, dependencies Dependencies) {
	router.Get("/operations/events", operationEventsHandler(dependencies, false))
	router.Get("/operations/{operation_id}/events", operationEventsHandler(dependencies, true))
}

func operationEventsHandler(dependencies Dependencies, perOperation bool) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		operations := dependencies.Operations
		if operations == nil {
			http.Error(writer, "operation service is unavailable", http.StatusServiceUnavailable)
			return
		}
		var id uuid.UUID
		var events <-chan struct{}
		var cancel func()
		var pipelineEvents <-chan struct{}
		var cancelPipeline func()
		var dataSubscription *service.DataChangeSubscription
		var dataEvents <-chan struct{}
		if perOperation {
			var err error
			id, err = uuid.Parse(chi.URLParam(request, "operation_id"))
			if err != nil {
				http.Error(writer, "invalid operation ID", http.StatusBadRequest)
				return
			}
			events, cancel = operations.Subscribe(id)
			if _, err := operations.Snapshot(request.Context(), id); err != nil {
				cancel()
				http.Error(writer, "operation not found", http.StatusNotFound)
				return
			}
		} else {
			events, cancel = operations.SubscribeAll()
			if dependencies.OperationsPipeline != nil {
				pipelineEvents, cancelPipeline = dependencies.OperationsPipeline.Subscribe()
			}
			if dependencies.DataChanges != nil {
				dataSubscription = dependencies.DataChanges.Subscribe()
				defer dataSubscription.Close()
				dataEvents = dataSubscription.Wake()
			}
		}
		defer cancel()
		if cancelPipeline != nil {
			defer cancelPipeline()
		}
		flusher, ok := writer.(http.Flusher)
		if !ok {
			http.Error(writer, "streaming is unavailable", http.StatusInternalServerError)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.Header().Set("Cache-Control", "no-cache, no-store")
		writer.Header().Set("X-Accel-Buffering", "no")
		writer.WriteHeader(http.StatusOK)
		flusher.Flush()
		for {
			select {
			case <-request.Context().Done():
				return
			case _, open := <-events:
				if !open {
					return
				}
				if perOperation {
					if _, err := fmt.Fprintf(writer, "event: operation-changed\ndata: %s\n\n", id); err != nil {
						return
					}
				} else if _, err := fmt.Fprint(writer, "event: operation-changed\ndata: {}\n\n"); err != nil {
					return
				}
				flusher.Flush()
			case _, open := <-pipelineEvents:
				if !open {
					return
				}
				if _, err := fmt.Fprint(writer, "event: pipeline-changed\ndata: {}\n\n"); err != nil {
					return
				}
				flusher.Flush()
			case _, open := <-dataEvents:
				if !open {
					return
				}
				for _, change := range dataSubscription.Drain() {
					payload, err := json.Marshal(change)
					if err != nil {
						return
					}
					if _, err := fmt.Fprintf(writer, "event: data-changed\ndata: %s\n\n", payload); err != nil {
						return
					}
				}
				flusher.Flush()
			}
		}
	}
}
