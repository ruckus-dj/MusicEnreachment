package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/riverqueue/river"

	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/internal/static"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

type operationRepository interface {
	service.OperationRepository
	CreateOperationAndEnqueue(context.Context, *persistence.Operation, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) error
	RetryOperationAndEnqueue(context.Context, uuid.UUID, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) (*persistence.Operation, error)
}

type riverAdmissionClient interface {
	persistence.RiverInserter
	persistence.RiverBatchInserter
}

type riverClientSlot struct{ riverAdmissionClient }

type incomingMatchingReconcileDispatcher struct {
	repository      *persistence.SourceInventoryRepository
	matchingRuntime *persistence.SetupManagerRepository
	river           persistence.RiverInserter
	logger          *slog.Logger
}

type publicationReconciliationDispatcher struct {
	repository *persistence.SetupManagerRepository
	river      persistence.RiverInserter
}

type publicationSourceCleanupRequestDispatcher struct {
	repository *persistence.SetupManagerRepository
	river      persistence.RiverInserter
}

func (dispatcher publicationSourceCleanupRequestDispatcher) DispatchPendingPublicationSourceCleanupRequests(ctx context.Context) error {
	_, err := dispatcher.repository.DispatchPendingPublicationSourceCleanupRequests(ctx, dispatcher.river)
	return err
}

func (dispatcher publicationReconciliationDispatcher) DispatchPendingPublicationReconciliations(ctx context.Context) error {
	_, err := dispatcher.repository.DispatchPendingPublicationReconciliations(ctx, dispatcher.river)
	return errors.Join(err,
		dispatcher.repository.RecoverAutomaticAlbumDiscography(ctx, dispatcher.river),
		dispatcher.repository.RecoverAutomaticAlbumArtwork(ctx, dispatcher.river),
	)
}

func (dispatcher incomingMatchingReconcileDispatcher) DispatchPendingMatchingReconciliations(ctx context.Context) error {
	if dispatcher.matchingRuntime != nil {
		if err := dispatcher.matchingRuntime.RecoverMatchingRuntime(ctx, dispatcher.river); err != nil {
			return err
		}
		if err := dispatcher.matchingRuntime.RecoverUndeliveredMatchingApplies(ctx, dispatcher.river); err != nil {
			return err
		}
	}
	return dispatcher.repository.DispatchPendingMatchingReconciliations(ctx, dispatcher.river, dispatcher.logger)
}

// Startup does not wait for a queued installation: River hasn't started
// yet. The periodic dispatchers retry the unchanged, durable work. Do not mask
// a database error if a joined result also contains an admission conflict.
func onlyDeferredByToolInstallation(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if !onlyDeferredByToolInstallation(cause) {
				return false
			}
		}
		return true
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyDeferredByToolInstallation(cause)
	}
	return err == persistence.ErrToolInstallationActive
}

func (dispatcher incomingMatchingReconcileDispatcher) dispatchNew(ctx context.Context) error {
	return dispatcher.repository.DispatchNewMatchingReconciliations(ctx, dispatcher.river)
}

// scanWorkerRepository joins the two repositories a scan worker reads: the
// operation and managed installation records, and the source inventory the
// traversal and the atomic apply write to.
type scanWorkerRepository struct {
	*persistence.SetupManagerRepository
	*persistence.SourceInventoryRepository
}

func (repository scanWorkerRepository) GetInstallation(ctx context.Context, id uuid.UUID) (*persistence.ToolInstallation, error) {
	return repository.SourceInventoryRepository.GetInstallation(ctx, id)
}

// analysisWorkerRepository joins the two repositories an analysis worker reads:
// the operation and managed installation records, and the source inventory whose
// apply commits the result and both read holds.
type analysisWorkerRepository struct {
	*persistence.SetupManagerRepository
	*persistence.SourceInventoryRepository
}

func (repository analysisWorkerRepository) GetInstallation(ctx context.Context, id uuid.UUID) (*persistence.ToolInstallation, error) {
	return repository.SourceInventoryRepository.GetInstallation(ctx, id)
}

func (repository analysisWorkerRepository) LookupSourceProbe(ctx context.Context, digest [sha256.Size]byte, version string, policy int) (*persistence.SourceMediaVariant, bool, error) {
	return repository.SourceInventoryRepository.LookupSourceProbe(ctx, digest, version, policy)
}

func (repository analysisWorkerRepository) LookupSourceFingerprint(ctx context.Context, digest [sha256.Size]byte) (*persistence.SourceFingerprintResult, bool, error) {
	return repository.SourceInventoryRepository.LookupSourceFingerprint(ctx, digest)
}

func newOperationServices(repository operationRepository, client *riverClientSlot, analysisRetry interface {
	RetryOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
}) (*service.Operations, *service.Operations, *riverClientSlot) {
	operations := service.NewOperationsWithRiver(repository, client, analysisRetry)
	return operations, operations, client
}

type Config struct {
	DatabaseURL string
	HTTPAddress string
	Logger      *slog.Logger
	LogLevel    *slog.LevelVar
}

func Run(ctx context.Context, config Config) error {
	if config.DatabaseURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	level := config.LogLevel
	if level == nil {
		level = new(slog.LevelVar)
		level.Set(slog.LevelInfo)
	}
	logger := config.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	}
	if config.HTTPAddress == "" {
		config.HTTPAddress = ":8080"
	}

	sqldb, err := sql.Open("pgx", config.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open PostgreSQL: %w", err)
	}
	if err := sqldb.PingContext(ctx); err != nil {
		_ = sqldb.Close()
		return fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	db := bun.NewDB(sqldb, pgdialect.New())
	defer func() { _ = db.Close() }()
	if err := migrations.Apply(ctx, db); err != nil {
		return err
	}
	logger.InfoContext(ctx, "application migrations complete")
	setupManagerRepository := persistence.NewSetupManagerRepository(db)
	settingsRepository := persistence.NewSettingsRepository(db)
	registry := settings.New(settingsRepository, level)
	platform, err := registry.InitializePlatform(ctx, settings.CurrentPlatform())
	if err != nil {
		return fmt.Errorf("initialize instance platform: %w", err)
	}
	if err := registry.LoadLogLevel(ctx); err != nil {
		return fmt.Errorf("load runtime log level: %w", err)
	}
	load, err := registry.ReadBackgroundLoadSettings(ctx)
	if err != nil {
		return fmt.Errorf("read background load limits: %w", err)
	}
	tools.SetHeavySubprocessLimit(load.SubprocessLimit)
	sourceFileConcurrency, concurrencyClamped, err := registry.LoadSourceFileConcurrency(ctx)
	if err != nil {
		return fmt.Errorf("read source file concurrency: %w", err)
	}
	if concurrencyClamped {
		logger.WarnContext(ctx, "reduced saved source file concurrency to the supported maximum", "limit", sourceFileConcurrency)
	}
	publicationCoordinator := publication.NewCoordinator()
	outputReset := service.NewOutputReset(setupManagerRepository, settings.NewResetFilesystem(), []string{"analysis", "publication", "checks", "media"}).WithPublicationCoordinator(publicationCoordinator)
	musicBrainzGate := musicbrainz.NewPublicRateGate()
	selfHostedPool := providerpool.New(load.MusicBrainzSelfHostedConcurrency, 0)
	governedHTTPClient := musicbrainz.NewGovernedHTTPClientWithSelfHostedPool(musicBrainzGate, selfHostedPool)
	connectivityChecker := musicbrainz.NewClientWithHTTPClient(governedHTTPClient)
	acoustIDHTTPClient := &http.Client{Transport: acoustid.NewPublicTransport(nil), Timeout: acoustid.RequestTimeout}
	acoustIDVerifier := acoustid.NewClient(acoustIDHTTPClient, nil)
	providerFactory := service.NewProviderFactory(registry, musicBrainzGate, new(musicbrainz.SelfHostedRateGate), governedHTTPClient, acoustid.NewPublicLookupClient())
	riverSlot := &riverClientSlot{}
	genreCatalogRepository := persistence.NewGenreCatalogRepository(db, setupManagerRepository)
	genreCatalog := service.NewGenreCatalogService(genreCatalogRepository, registry, providerFactory).WithRefreshQueue(genreCatalogRepository, jobs.NewGenreCatalogQueueEnqueuer(riverSlot)).WithSetupCompletion(registry)
	setup := service.NewSetup(settingsRepository, registry, platform, setupManagerRepository, connectivityChecker).
		WithOutputReset(outputReset).WithGenreCatalog(genreCatalog).WithAcoustIDVerifier(acoustIDVerifier)
	if err := outputReset.RecoverOutputReset(ctx); err != nil {
		return fmt.Errorf("recover output reset: %w", err)
	}
	sourceInventory := persistence.NewSourceInventoryRepository(db)
	groupingRepository := persistence.NewIncomingGroupingRepository(db)
	groupingReader := service.NewIncomingGroups(groupingRepository)
	incomingTagEncoding := persistence.NewIncomingTagEncodingRepository(db)
	refreshGrouping := func(ctx context.Context) error {
		state, err := groupingRepository.State(ctx)
		if err != nil || !state.NeedsRefresh {
			return err
		}
		return setupManagerRepository.RunInlineWork(ctx, groupingReader.RefreshIfNeeded)
	}
	groupingPool := jobs.NewIncomingGroupingPool(refreshGrouping)
	incomingGroups := groupingReader.WithScheduledRefresh(groupingPool.RefreshIfNeeded)
	sourceAnalysis := service.NewSourceAnalysisOperations(
		analysisWorkerRepository{SetupManagerRepository: setupManagerRepository, SourceInventoryRepository: sourceInventory},
		registry, registry, platform, riverSlot,
	)
	operationService, apiOperations, riverSlot := newOperationServices(setupManagerRepository, riverSlot, sourceAnalysis)
	operationService.SetPendingDispatcher(sourceAnalysis)
	genreCatalog.WithOperations(operationService)
	providerFetch := service.NewProviderFetchService(registry, providerFactory, persistence.NewProviderCacheRepository(db)).WithDurableOperations(setupManagerRepository, riverSlot)
	matchingReconcileDispatcher := incomingMatchingReconcileDispatcher{
		repository: sourceInventory, matchingRuntime: setupManagerRepository,
		river: riverSlot, logger: logger,
	}
	incomingMatchingReconciliation := service.NewIncomingMatchingReconciliation(
		incomingGroups,
		persistence.NewIncomingGroupingRepository(db),
		providerFetch,
		setupManagerRepository,
		riverSlot,
		sourceInventory,
	)
	incomingMatchingReconcileWorker := jobs.NewIncomingMatchingReconcileWorker(sourceInventory, incomingMatchingReconciliation)
	incomingMatchingReconcileDispatchWorker := jobs.NewIncomingMatchingReconcileDispatchWorker(matchingReconcileDispatcher)
	sourceAnalysisPendingDispatchWorker := jobs.NewSourceAnalysisPendingDispatchWorker(sourceAnalysis).
		WithTerminalScanRecovery(setupManagerRepository)
	providerFetchWorker := jobs.NewProviderFetchWorker(providerFetch, operationService)
	genreCatalogWorker := jobs.NewGenreCatalogWorker(genreCatalog)
	genreCatalogRefreshDispatchWorker := jobs.NewGenreCatalogRefreshDispatchWorker(genreCatalog)
	matchingEvaluation := service.NewMatchingEvaluationService(incomingGroups, persistence.NewIncomingGroupingRepository(db), persistence.NewProviderCacheRepository(db), persistence.NewIncomingMatchCandidateRepository(db), registry)
	artistMatchingReviewRefresh := service.NewArtistMatchingReviewRefreshDetector(setupManagerRepository, matchingEvaluation, setupManagerRepository).
		WithArtistRetrieval(providerFetch).WithWorkAdmission(setupManagerRepository.RunInlineWork)
	artistMatchingReviewRefreshWorker := jobs.NewArtistMatchingReviewRefreshWorker(artistMatchingReviewRefresh)
	matchingReview := service.NewMatchingReviewService(persistence.NewIncomingMatchCandidateRepository(db))
	matchingWrites := persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(riverSlot)
	matchingManual := service.NewMatchingManualService(matchingWrites)
	matchingLocal := service.NewMatchingLocalService(matchingWrites)
	libraryRepository := persistence.NewLibraryRepository(db).WithArtistPhotoJobs(riverSlot)
	coverDerivatives := service.NewPublicationCoverDerivatives(libraryRepository)
	libraryArtworkScheduler := service.NewLibraryArtworkScheduler(libraryRepository)
	localProviderCatalog := service.NewLocalProviderCatalog(persistence.NewLocalProviderRepository(db), persistence.NewGenreCatalogRepository(db)).WithRecordingHydrator(providerFetch)
	libraryCatalog := service.NewLibraryCatalog(libraryRepository)
	appleMusic := applemusic.NewClient(nil)
	libraryArtistPhotos := service.NewLibraryArtistPhotos(libraryRepository, registry, providerFactory, newLibraryArtistPhotoResolver(appleMusic))
	libraryRecordingSearch := service.NewLibraryRecordingSearch(providerFetch, setupManagerRepository, libraryRepository)
	libraryReleaseDetails := service.NewLibraryReleaseDetails(libraryRepository)
	libraryProviderRefresh := service.NewLibraryProviderRefresh(libraryRepository, providerFetch)
	libraryPrimaryArtists := service.NewLibraryPrimaryArtists(libraryRepository)
	libraryMetadata := service.NewLibraryMetadataService(libraryRepository).WithPublicationCoordinator(publicationCoordinator)
	libraryReleaseCovers := service.NewReleaseCovers(libraryRepository).
		WithPublicationCoordinator(publicationCoordinator).
		WithPublicationCoverDerivatives(coverDerivatives).
		WithPublicationAdmission(
			registry, setupManagerRepository, setupManagerRepository, riverSlot,
			tools.Platform{GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH},
		)
	coverArtClient := coverart.NewClient(nil)
	releaseArtworkScheduler := service.NewReleaseArtworkScheduler(libraryRepository, riverSlot)
	providerArtwork := service.NewProviderArtwork(libraryRepository, coverArtClient, releaseArtworkScheduler).
		WithAppleMusic(providerFactory, appleMusic).
		WithPublicationCoverDerivatives(coverDerivatives).
		WithPublicationCoordinator(publicationCoordinator)
	libraryReleaseCoverCandidates := service.NewReleaseCoverCandidates(libraryRepository, providerArtwork, libraryReleaseCovers)
	lyricsTransport := lrclib.NewPublicTransport(nil)
	lyricsClient, err := lrclib.NewClient(&http.Client{Transport: lyricsTransport, Timeout: 10 * time.Second})
	if err != nil {
		return fmt.Errorf("create LRCLIB client: %w", err)
	}
	publicationLyricsResolver := service.NewPublicationLyricsResolver(registry, lyricsClient)
	// Background preparation waits its turn through server-directed cooldowns
	// without turning the wait into a missing lyric. The shared transport
	// restarts the network deadline after admission.
	preparationLyrics, err := lrclib.NewClient(&http.Client{Transport: lyricsTransport})
	if err != nil {
		return fmt.Errorf("create LRCLIB preparation client: %w", err)
	}
	libraryPublications := service.NewLibraryPublications(setupManagerRepository, registry, riverSlot, tools.Platform{
		GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH,
	}).WithPublicationCoordinator(publicationCoordinator).
		WithLyricsResolver(publicationLyricsResolver).
		WithPublicationArtwork(providerArtwork).
		WithPublicationCoverDerivatives(coverDerivatives)
	matchingAuthority := service.NewMatchingAuthorityService(persistence.NewIncomingMatchCandidateRepository(db))
	manualReleaseSelection := service.NewManualReleaseSelectionService(setupManagerRepository, incomingGroups, providerFetch, riverSlot)
	manualPickerSearch := service.NewManualPickerSearchService(setupManagerRepository, providerFetch, riverSlot)
	matchingAcquisition := service.NewMatchingAcquisitionService(setupManagerRepository, providerFetch, riverSlot)
	matchingEvaluationWorker := jobs.NewMatchingEvaluationWorker(setupManagerRepository, matchingEvaluation, operationService).WithAcquisition(matchingAcquisition)
	matchingApplyWorker := jobs.NewMatchingApplyWorker(setupManagerRepository, operationService)
	publicationCommands, err := service.NewPublicationJobCommands(1<<20, 64<<10)
	if err != nil {
		return fmt.Errorf("create publication command runner: %w", err)
	}
	libraryPublications.WithPublicationCommands(publicationCommands)
	libraryPublications.WithArtistDiscography(providerFetch)
	setupManagerRepository.SetPublicationMatchingScorer(service.ScorePublicationMatchingCapture)
	localRecheckRepository := persistence.NewIncomingMatchCandidateRepository(db).
		WithRiverInserter(riverSlot).
		WithAutomaticAlbumPublicationScorer(service.ScorePublicationMatchingLayoutCapture)
	localFallbackCatalog := service.NewMatchingLocalCatalogSnapshotService(persistence.NewMatchingLocalCatalogRepository(db))
	incomingMatchingReconciliation.WithLocalFallback(localRecheckRepository, localFallbackCatalog)
	localRecheck := service.NewMatchingLocalRecheckService(localRecheckRepository, providerFetch).WithPublicationAdmission(libraryPublications, riverSlot)
	localRecheckWorker := jobs.NewMatchingLocalRecheckWorker(localRecheck)
	publicationBootUUID, err := uuid.NewRandom()
	if err != nil {
		return fmt.Errorf("create publication boot identity: %w", err)
	}
	libraryDeletionService := service.NewLibraryDeletionService(setupManagerRepository, publicationCoordinator, publicationBootUUID, nil)
	libraryDeletionWorker := jobs.NewLibraryDeletionWorker(libraryDeletionService, operationService)
	libraryDeletionAPI := libraryDeletionAPI{deletion: libraryDeletionService, river: riverSlot}
	publicationExecutor := service.NewPublicationExecutor(
		setupManagerRepository, registry,
		tools.Platform{GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH},
		publicationCoordinator, publicationBootUUID, publicationCommands,
	).WithPreparedCandidateInserter(riverSlot)
	publicationWorker := jobs.NewPublicationWorker(publicationExecutor, operationService)
	publicationAssets := service.NewPublicationAssetPreparer(
		setupManagerRepository, riverSlot, service.NewPublicationLyricsResolver(registry, preparationLyrics), registry,
		tools.Platform{GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH}, publicationCommands,
	)
	publicationAssetWorker := jobs.NewPublicationAssetWorker(publicationAssets, operationService)
	publicationLyricsPreparationWorker := jobs.NewPublicationLyricsPreparationWorker(libraryPublications, operationService)
	obsoleteOutputCleanupRunner := service.NewObsoletePublicationOutputCleanupRunner(setupManagerRepository, registry, publicationCoordinator, nil)
	obsoleteOutputCleanupWorker := jobs.NewObsoletePublicationOutputCleanupWorker(obsoleteOutputCleanupRunner)
	publicationReconciliationWorker := jobs.NewPublicationReconciliationWorker(setupManagerRepository, libraryPublications, operationService)
	publicationAutoAlbumWorker := jobs.NewPublicationAutoAlbumWorker(setupManagerRepository, libraryPublications)
	publicationAutoAlbumWorker.SetIncomingGroupsRefresher(incomingGroups)
	publicationAutoAlbumWorker.SetDiscographyDeferrer(providerFetch)
	publicationAutoAlbumWorker.SetArtworkDeferrer(setupManagerRepository, riverSlot)
	publicationReconciliationDispatcher := publicationReconciliationDispatcher{repository: setupManagerRepository, river: riverSlot}
	publicationReconciliationDispatchWorker := jobs.NewPublicationReconciliationDispatchWorker(publicationReconciliationDispatcher)
	publicationSourceCleanupRequestDispatcher := publicationSourceCleanupRequestDispatcher{repository: setupManagerRepository, river: riverSlot}
	publicationSourceCleanupDispatchWorker := jobs.NewPublicationSourceCleanupDispatchWorker(publicationSourceCleanupRequestDispatcher)
	artifactCleanup := service.NewSourceAnalysisArtifactCleanup(setupManagerRepository, riverSlot)
	artifactCleanupDrain := service.NewSourceAnalysisArtifactCleanupDrain(artifactCleanup, setupManagerRepository)
	sourceCleanupRetries := service.NewSourceCleanupRetries(setupManagerRepository, riverSlot)
	publicationSourceCleanupWorkers, err := newPublicationSourceCleanupWorkers(setupManagerRepository, publicationBootUUID)
	if err != nil {
		return err
	}
	catalog := tools.NewDefaultCatalog(tools.NewGitHubTokenHTTPClient(registry))
	installWorker := jobs.NewInstallationWorker(setupManagerRepository, operationService, catalog, registry, tools.Platform{
		GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH,
	}, tools.NewLifecycle(nil))
	moveWorker := jobs.NewMoveWorker(setupManagerRepository, operationService, registry, tools.Platform{
		GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH,
	}, tools.NewLifecycle(nil))
	moveWorker.SetPendingDispatcher(sourceAnalysis)
	installWorker.SetMoveWorker(moveWorker)
	sourceRoots := service.NewSourceRoots(sourceInventory, registry)
	scanWorker := jobs.NewSourceScanWorker(
		scanWorkerRepository{SetupManagerRepository: setupManagerRepository, SourceInventoryRepository: sourceInventory},
		operationService, sourceRoots, registry, platform,
	)
	analysisWorker := jobs.NewSourceAnalysisWorker(
		analysisWorkerRepository{SetupManagerRepository: setupManagerRepository, SourceInventoryRepository: sourceInventory},
		operationService, registry, registry, platform,
	)
	analysisWorker.WithInputPreparer(service.NewSourceAnalysisInputPreparer(
		sourceInventory, persistence.NewSourceAnalysisArtifactRepository(db), registry, nil, nil,
	))
	analysisWorker.SetPendingDispatcher(sourceAnalysis)
	artifactCleanupWorker := jobs.NewSourceAnalysisArtifactCleanupWorker(setupManagerRepository, operationService)
	libraryArtistArtworkWorker := jobs.NewLibraryArtistArtworkWorker(
		libraryRepository, providerFetch, releaseArtworkScheduler,
	)
	libraryArtistPhotoWorker := jobs.NewLibraryArtistPhotoWorker(libraryRepository, libraryArtistPhotos)
	libraryEditionArtworkWorker := jobs.NewLibraryEditionArtworkWorker(providerArtwork)
	libraryEditionArtworkWorker.SetPublicationArtworkCompleter(setupManagerRepository, riverSlot)
	libraryArtworkDispatchWorker := jobs.NewLibraryArtworkDispatchWorker(libraryArtworkScheduler)

	registerWorkers := func(workers *river.Workers) {
		if !platform.Diagnostic && platform.Platform.Supported() {
			river.AddWorker(workers, installWorker)
		}
		// A queued scan is always registered so a no-longer-readable root can
		// fail with a safe reason instead of staying queued forever.
		river.AddWorker(workers, scanWorker)
		// A queued analysis is registered for the same reason.
		river.AddWorker(workers, analysisWorker)
		river.AddWorker(workers, artifactCleanupWorker)
		registerPublicationSourceCleanupWorkers(workers, publicationSourceCleanupWorkers)
		river.AddWorker(workers, providerFetchWorker)
		river.AddWorker(workers, publicationAutoAlbumWorker)
		river.AddWorker(workers, jobs.NewPublicationAlbumDiscographyWorker(providerFetch))
		river.AddWorker(workers, genreCatalogWorker)
		river.AddWorker(workers, genreCatalogRefreshDispatchWorker)
		river.AddWorker(workers, matchingEvaluationWorker)
		river.AddWorker(workers, matchingApplyWorker)
		river.AddWorker(workers, artistMatchingReviewRefreshWorker)
		river.AddWorker(workers, localRecheckWorker)
		river.AddWorker(workers, jobs.NewMatchingLocalRecheckFetchWorker(localRecheck))
		river.AddWorker(workers, jobs.NewMatchingLocalRecheckSettlementWorker(localRecheck))
		river.AddWorker(workers, publicationWorker)
		river.AddWorker(workers, publicationAssetWorker)
		river.AddWorker(workers, publicationLyricsPreparationWorker)
		registerLibraryDeletionWorker(workers, libraryDeletionWorker)
		river.AddWorker(workers, obsoleteOutputCleanupWorker)
		river.AddWorker(workers, publicationReconciliationWorker)
		river.AddWorker(workers, publicationReconciliationDispatchWorker)
		river.AddWorker(workers, publicationSourceCleanupDispatchWorker)
		river.AddWorker(workers, incomingMatchingReconcileWorker)
		river.AddWorker(workers, incomingMatchingReconcileDispatchWorker)
		river.AddWorker(workers, sourceAnalysisPendingDispatchWorker)
		river.AddWorker(workers, libraryArtistArtworkWorker)
		river.AddWorker(workers, libraryArtistPhotoWorker)
		river.AddWorker(workers, libraryEditionArtworkWorker)
		river.AddWorker(workers, libraryArtworkDispatchWorker)
		river.AddWorker(workers, jobs.NewCleanupWorker(setupManagerRepository))
	}
	queueLimits := jobs.NewQueueWorkerLimits(jobs.WorkerCapacity{
		SourceAnalysis:        sourceFileConcurrency,
		MusicBrainzSelfHosted: load.MusicBrainzSelfHostedConcurrency,
		QueueWorkers:          load.QueueWorkers,
	})
	operationsPipeline := service.NewOperationsPipeline(
		setupManagerRepository, sourceInventory, queueLimits, tools.HeavySubprocessUsage,
	).WithCoordinatorPools(groupingPool.PipelinePools)
	groupingPool.SetPipelineNotifier(operationsPipeline.Notify)
	defer jobs.WireOperationsPipeline(operationsPipeline, queueLimits, incomingGroups)()
	registry.WithConcurrencyObserver(queueLimits.SetSourceAnalysis)
	registry.SetBackgroundLoadObserver(func(next settings.BackgroundLoadSettings) {
		tools.SetHeavySubprocessLimit(next.SubprocessLimit)
		selfHostedPool.SetLimit(next.MusicBrainzSelfHostedConcurrency)
		queueLimits.ApplyBackgroundLoad(next.QueueWorkers, next.MusicBrainzSelfHostedConcurrency)
	})
	riverClient, riverListenerPool, err := jobs.PrepareWithWorkerLimits(
		ctx, config.DatabaseURL, sqldb, registerWorkers, queueLimits,
		jobs.NewCleanupPeriodicJob(),
		jobs.NewIncomingMatchingReconcileDispatchPeriodicJob(),
		jobs.NewSourceAnalysisPendingDispatchPeriodicJob(),
		jobs.NewPublicationReconciliationDispatchPeriodicJob(),
		jobs.NewPublicationSourceCleanupDispatchPeriodicJob(),
		jobs.NewGenreCatalogRefreshPeriodicJob(),
		jobs.NewArtistMatchingReviewRefreshPeriodicJob(),
		jobs.NewMatchingLocalRecheckPeriodicJob(),
		jobs.NewLibraryArtworkDispatchPeriodicJob(),
	)
	if err != nil {
		return err
	}
	defer riverListenerPool.Close()
	// Grouping recovery checks work admission, which queries river_job even on
	// an empty installation. Prepare applies River's schema without starting workers.
	if err := refreshGrouping(ctx); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("recover incoming groups: %w", err)
	}
	if err := jobs.InstallPipelineChangeTrigger(ctx, sqldb); err != nil {
		return err
	}
	dataChanges := service.NewDataChanges()
	operationListenerContext, stopOperationListener := context.WithCancel(ctx)
	operationListenerDone := make(chan struct{})
	defer func() {
		stopOperationListener()
		<-operationListenerDone
	}()
	go func() {
		defer close(operationListenerDone)
		jobs.RunOperationChangeListener(
			operationListenerContext, riverListenerPool.Config().ConnConfig,
			operationService, operationsPipeline, dataChanges, logger,
		)
	}()
	workEnqueuer := persistence.NewWorkEnqueuer(sqldb, riverClient)
	riverSlot.riverAdmissionClient = workEnqueuer
	setupManagerRepository.SetRiverInserter(workEnqueuer)
	scanWorker.SetAnalysisBatchInserter(workEnqueuer)
	libraryArtworkScheduler.SetInserter(workEnqueuer)
	if err := setupManagerRepository.RecoverMatchingRuntime(ctx, riverSlot); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("recover matching runtime: %w", err)
	}
	if err := jobs.ReconcileInterruptedOperations(ctx, setupManagerRepository, operationService,
		setupManagerRepository.RiverJobLiveness, registry); err != nil {
		return fmt.Errorf("reconcile interrupted operations: %w", err)
	}
	if err := genreCatalog.DispatchDueRefresh(ctx); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("recover genre catalog refresh: %w", err)
	}
	if err := sourceAnalysis.DispatchPending(ctx); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("dispatch pending source analysis: %w", err)
	}
	if _, err := sourceInventory.EnsureStartupIncomingMatchingReconciliation(ctx); err != nil {
		return fmt.Errorf("ensure startup incoming matching reconciliation: %w", err)
	}
	if err := matchingReconcileDispatcher.DispatchPendingMatchingReconciliations(ctx); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("dispatch pending incoming matching reconciliations: %w", err)
	}
	if err := publicationReconciliationDispatcher.DispatchPendingPublicationReconciliations(ctx); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("dispatch pending publication reconciliations: %w", err)
	}

	handoffContext, stopHandoff := context.WithCancel(ctx)
	handoffDone := make(chan struct{})
	defer func() {
		stopHandoff()
		<-handoffDone
	}()
	go func() {
		defer close(handoffDone)
		jobs.RunIncomingMatchingHandoff(
			handoffContext,
			riverListenerPool.Config().ConnConfig,
			groupingPool,
			matchingReconcileDispatcher.dispatchNew,
			logger,
		)
	}()
	if err := riverClient.Start(ctx); err != nil {
		return fmt.Errorf("start River: %w", err)
	}
	logger.InfoContext(ctx, "River started")
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = riverClient.Stop(shutdown)
	}()
	defer jobs.StartQueueWorkerWakeups(ctx, riverClient, queueLimits, logger)()
	// Eligible staged artifacts are drained through the same fenced cleanup
	// deliveries as the explicit endpoint. One bounded batch is admitted at
	// startup and after each interval; failures are logged so maintenance can
	// never prevent the server from serving, and a backlog is retried on the
	// next tick.
	artifactCleanupMaintenanceContext, stopArtifactCleanupMaintenance := context.WithCancel(ctx)
	artifactCleanupMaintenanceDone := make(chan struct{})
	defer func() {
		stopArtifactCleanupMaintenance()
		<-artifactCleanupMaintenanceDone
	}()
	go func() {
		defer close(artifactCleanupMaintenanceDone)
		ticker := time.NewTicker(service.SourceAnalysisArtifactCleanupDrainInterval)
		defer ticker.Stop()
		for {
			if err := publicationExecutor.SweepPublicationStaging(artifactCleanupMaintenanceContext); err != nil {
				if artifactCleanupMaintenanceContext.Err() == nil {
					logger.Warn("sweep publication staging", "error", err)
				}
			}
			admitted, err := artifactCleanupDrain.Drain(artifactCleanupMaintenanceContext)
			if err != nil {
				if artifactCleanupMaintenanceContext.Err() == nil {
					logger.Warn("drain eligible staged analysis artifacts", "error", err)
				}
			} else if admitted > 0 {
				logger.Info("admitted staged analysis artifact cleanup", "artifacts", admitted)
			}
			select {
			case <-artifactCleanupMaintenanceContext.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	toolCatalog := service.NewCatalogService(catalog, tools.Platform{
		GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH,
	})
	installOperations := service.NewInstallOperations(setupManagerRepository, catalog, tools.Platform{
		GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH,
	}, workEnqueuer, registry)
	installations := service.NewInstallations(persistence.NewToolInstallationRepository(db), platform.Platform, registry, tools.NewLifecycle(nil), registry)
	moveTools := service.NewMoveTools(setupManagerRepository, registry, tools.Platform{
		GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH,
	}, workEnqueuer)
	sourceLocations := service.NewSourceLocations(sourceInventory)
	sourceScan := service.NewSourceScanOperations(sourceInventory, sourceRoots, registry, platform, workEnqueuer)
	sourceLocationDetails := service.NewSourceLocationDetails(sourceInventory)

	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(api.RequestIDHeader)
	router.Use(api.RequestLogger(logger))
	router.Use(api.RecoverPanics(logger))
	router.Get("/health/live", api.Liveness)
	router.Get("/health/ready", api.Readiness(sqldb, platform))
	router.Mount("/api", api.HandlerWithDependencies(api.Dependencies{
		Setup: setup, BackgroundLoad: registry, ProviderFactory: providerFactory, Catalog: toolCatalog, InstallOperations: installOperations,
		Installations: installations, MoveTools: moveTools, Operations: apiOperations, OperationsPipeline: operationsPipeline,
		DataChanges: dataChanges,
		SourceRoots: sourceRoots, SourceLocations: sourceLocations, SourceScan: sourceScan,
		SourceAnalysis: sourceAnalysis, SourceLocationDetails: sourceLocationDetails,
		SourceArtifactCleanup: artifactCleanup, SourceCleanupRetries: sourceCleanupRetries,
		IncomingGroups: incomingGroups, IncomingTagEncoding: incomingTagEncoding, MatchingReview: matchingReview, MatchingManual: matchingManual, MatchingAuthority: matchingAuthority,
		MatchingLocal:                 matchingLocal,
		ManualReleaseSelection:        manualReleaseSelection,
		ManualPickerSearch:            manualPickerSearch,
		LibraryReleaseDetails:         libraryReleaseDetails,
		LibraryTagComparisons:         service.NewLibraryTagComparisons(libraryRepository),
		LibraryCatalog:                libraryCatalog,
		LibraryRecordingSearch:        libraryRecordingSearch,
		LibraryProviderRefresh:        libraryProviderRefresh,
		GenreCatalog:                  genreCatalog,
		LibraryPrimaryArtists:         libraryPrimaryArtists,
		LibraryMetadata:               libraryMetadata,
		LibraryReleaseCovers:          libraryReleaseCovers,
		LibraryReleaseCoverCandidates: libraryReleaseCoverCandidates,
		ProviderArtwork:               providerArtwork,
		LibraryArtistPhotos:           libraryArtistPhotos,
		LibraryPublications:           libraryPublications,
		LibraryDeletion:               libraryDeletionAPI,
		LocalProviderCatalog:          localProviderCatalog,
	}))
	router.Handle("/*", static.Handler())
	server := &http.Server{
		Addr:              config.HTTPAddress,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	serverDone := make(chan struct{})
	shutdownResult := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			shutdownResult <- server.Shutdown(shutdown)
		case <-serverDone:
			shutdownResult <- nil
		}
	}()

	logger.InfoContext(ctx, "HTTP server starting", "address", server.Addr)
	serveErr := server.ListenAndServe()
	close(serverDone)
	if shutdownErr := <-shutdownResult; shutdownErr != nil {
		logger.Warn("HTTP server did not finish graceful shutdown", "error", shutdownErr)
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return fmt.Errorf("serve HTTP: %w", serveErr)
	}
	return nil
}
