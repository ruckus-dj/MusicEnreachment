package api

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type Dependencies struct {
	Setup             *service.SetupService
	BackgroundLoad    *settings.Registry
	CatalogSettings   CatalogSettingsRepository
	GenreCatalog      *service.GenreCatalogService
	ProviderFactory   *service.ProviderFactory
	Catalog           *service.CatalogService
	InstallOperations *service.InstallOperations
	Installations     *service.Installations
	MoveTools         *service.MoveTools
	Operations        *service.Operations
	// OperationsPipeline serves the read-only Operations dashboard. It is
	// optional so existing route tests and diagnostic startup stay usable.
	OperationsPipeline *service.OperationsPipeline
	DataChanges        *service.DataChanges
	SourceRoots        *service.SourceRoots
	SourceLocations    *service.SourceLocations
	SourceScan         *service.SourceScanOperations
	// SourceAnalysis starts one technical analysis of a source location. A
	// mutation: it is refused on a diagnostic platform.
	SourceAnalysis *service.SourceAnalysisOperations
	// SourceLocationDetails serves the read-only inspector of one location. It
	// never probes the source, so it stays available while the platform is
	// diagnostic or Setup is unfinished.
	SourceLocationDetails  *service.SourceLocationDetails
	SourceArtifactCleanup  *service.SourceAnalysisArtifactCleanup
	SourceCleanupRetries   *service.SourceCleanupRetries
	IncomingGroups         *service.IncomingGroups
	IncomingTagEncoding    IncomingTagEncodingRepository
	MatchingReview         *service.MatchingReviewService
	MatchingManual         *service.MatchingManualService
	MatchingLocal          *service.MatchingLocalService
	MatchingLocalCreate    service.MatchingLocalCreateService
	MatchingAuthority      *service.MatchingAuthorityService
	ManualReleaseSelection *service.ManualReleaseSelectionService
	ManualPickerSearch     *service.ManualPickerSearchService
	LibraryReleaseDetails  *service.LibraryReleaseDetails
	LibraryTagComparisons  *service.LibraryTagComparisons
	LibraryCatalog         *service.LibraryCatalog
	LibraryRecordingSearch *service.LibraryRecordingSearch
	LibraryProviderRefresh *service.LibraryProviderRefresh
	LibraryReleaseRematch  *service.LibraryReleaseRematch
	LibraryPrimaryArtists  *service.LibraryPrimaryArtists
	LibraryMetadata        *service.LibraryMetadataService
	LibraryReleaseCovers   *service.ReleaseCovers
	// LibraryReleaseCoverCandidates lists and selects Cover Art Archive
	// alternatives before they enter the existing pending cover workflow.
	LibraryReleaseCoverCandidates *service.ReleaseCoverCandidates
	LibraryReleaseCoverGallery    *service.ReleaseCoverGallery
	ProviderArtwork               *service.ProviderArtwork
	LibraryArtistPhotos           *service.LibraryArtistPhotos
	LibraryPublications           LibraryPublicationService
	LibraryDeletion               LibraryDeletionAPI
	LocalProviderCatalog          *service.LocalProviderCatalog
}

// LibraryDeletionAPI keeps explicit deletion confirmation and retry behind a
// narrow service boundary without exposing persistence or filesystem authority.
type LibraryDeletionAPI interface {
	Preview(context.Context, string, uuid.UUID, uuid.UUID) (*service.LibraryDeletionPreview, error)
	Confirm(context.Context, string) (uuid.UUID, error)
	Retry(context.Context, uuid.UUID) (uuid.UUID, error)
}

// LibraryPublicationService is the API's narrow boundary to publication state.
// Keeping it interface-typed lets route tests verify HTTP behavior without
// constructing the service's concrete persistence dependencies.
type LibraryPublicationService interface {
	Read(context.Context, uuid.UUID, uuid.UUID) (service.LibraryPublicationView, error)
	ApplyManualLyrics(context.Context, uuid.UUID, uuid.UUID, service.LibraryPublicationLyricsRequest) (uuid.UUID, error)
	RetryLyrics(context.Context, uuid.UUID, uuid.UUID, service.LibraryPublicationLyricsRequest) (uuid.UUID, error)
	PreviewFirst(context.Context, uuid.UUID, uuid.UUID) (service.FirstPublicationPreview, error)
	AdmitFirst(context.Context, uuid.UUID, uuid.UUID, service.FirstPublicationConfirmation) (uuid.UUID, error)
}

type libraryPublicationSourceSelectionService interface {
	PreviewFirstSelected(context.Context, uuid.UUID, uuid.UUID, *service.FirstPublicationSourceChoice) (service.FirstPublicationPreview, error)
}

type preflightEntry struct {
	createdAt time.Time
	install   *service.InstallPreflight
	move      *service.MovePreflight
}

type preflightTokens struct {
	mu      sync.Mutex
	entries map[string]preflightEntry
	now     func() time.Time
}

func newPreflightTokens() *preflightTokens {
	return &preflightTokens{entries: make(map[string]preflightEntry), now: time.Now}
}

func (tokens *preflightTokens) issueInstall(plan service.InstallPreflight) string {
	return tokens.issue(preflightEntry{createdAt: tokens.now(), install: &plan})
}

func (tokens *preflightTokens) issueMove(plan service.MovePreflight) string {
	return tokens.issue(preflightEntry{createdAt: tokens.now(), move: &plan})
}

func (tokens *preflightTokens) issue(entry preflightEntry) string {
	token := uuid.NewString()
	tokens.mu.Lock()
	defer tokens.mu.Unlock()
	tokens.expireLocked()
	tokens.entries[token] = entry
	return token
}

func (tokens *preflightTokens) consume(token string) (preflightEntry, bool) {
	tokens.mu.Lock()
	defer tokens.mu.Unlock()
	tokens.expireLocked()
	entry, exists := tokens.entries[token]
	delete(tokens.entries, token)
	return entry, exists
}

func (tokens *preflightTokens) expireLocked() {
	cutoff := tokens.now().Add(-5 * time.Minute)
	for token, entry := range tokens.entries {
		if entry.createdAt.Before(cutoff) {
			delete(tokens.entries, token)
		}
	}
}
