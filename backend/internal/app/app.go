package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	localcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/local"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artistphoto"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/mediacache"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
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

func (slot *riverClientSlot) JobRetryTx(ctx context.Context, tx *sql.Tx, id int64) (*rivertype.JobRow, error) {
	client, ok := slot.riverAdmissionClient.(persistence.RiverRetrier)
	if !ok {
		return nil, fmt.Errorf("transactional River retry is unavailable")
	}
	return client.JobRetryTx(ctx, tx, id)
}

type incomingMatchingReconcileDispatcher struct {
	repository      *persistence.SourceInventoryRepository
	matchingRuntime *persistence.SetupManagerRepository
	river           persistence.RiverInserter
	logger          *slog.Logger
}

func (dispatcher incomingMatchingReconcileDispatcher) DispatchPendingMatchingReconciliations(ctx context.Context) error {
	if dispatcher.matchingRuntime == nil {
		return dispatcher.repository.DispatchPendingMatchingReconciliations(ctx, dispatcher.river, dispatcher.logger)
	}
	return errors.Join(
		dispatcher.matchingRuntime.RecoverMatchingRuntime(ctx, dispatcher.river),
		dispatcher.matchingRuntime.RecoverUndeliveredMatchingApplies(ctx, dispatcher.river),
		dispatcher.repository.DispatchPendingMatchingReconciliations(ctx, dispatcher.river, dispatcher.logger),
	)
}

// Startup does not wait for a queued installation: River hasn't started yet.
// Its terminal notification wakes the durable handoffs. Do not mask a database
// error if a joined result also contains an admission conflict.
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

// A committed installation terminal event wakes deferred handoffs. A normal
// reservation is not a broken LISTEN connection.
func parkDuringToolInstallation(err error) error {
	if onlyDeferredByToolInstallation(err) {
		return nil
	}
	return err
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

func (repository analysisWorkerRepository) LookupSourceProbe(ctx context.Context, digest domain.MediaVariantID, version string, policy int) (*persistence.MediaProbeResult, bool, error) {
	return repository.SourceInventoryRepository.LookupSourceProbe(ctx, digest, version, policy)
}

func (repository analysisWorkerRepository) LookupSourceFingerprint(ctx context.Context, digest domain.MediaVariantID) (*persistence.SourceFingerprintResult, bool, error) {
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
	if err := persistence.RestoreMatchedReleaseTitles(ctx, db); err != nil {
		return fmt.Errorf("restore matched release titles: %w", err)
	}
	setupManagerRepository := persistence.NewSetupManagerRepository(db)
	setupManagerRepository.SetMetadataSourcePlanner(service.PlanMetadataSourcePath)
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
	musicBrainzTarget, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return fmt.Errorf("read MusicBrainz target: %w", err)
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
	selfHostedPool := providerpool.New(musicbrainz.SelfHostedHTTPLimit(load.MusicBrainzSelfHostedConcurrency), 0)
	checkMusicBrainz := func(ctx context.Context) error {
		return persistence.CheckCatalogEnabled(ctx, db, "musicbrainz")
	}
	providerCache := persistence.NewProviderCacheRepository(db)
	governedHTTPClient := musicbrainz.NewCatalogHTTPClientWithCooldown(musicBrainzGate, selfHostedPool, checkMusicBrainz, providerCache)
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
	genreCatalog.WithOperations(operationService)
	providerCache.WithLibraryArtworkJobs(riverSlot)
	providerCache.SetPublicationMatchingScorer(service.ScorePublicationMatchingCapture)
	providerFetch := service.NewProviderFetchService(registry, providerFactory, providerCache).WithDurableOperations(setupManagerRepository, riverSlot)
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
	providerFetchWorker := jobs.NewProviderFetchWorker(providerFetch, operationService)
	genreCatalogWorker := jobs.NewGenreCatalogWorker(genreCatalog)
	matchingEvaluation := service.NewMatchingEvaluationService(incomingGroups, persistence.NewIncomingGroupingRepository(db), persistence.NewProviderCacheRepository(db), persistence.NewIncomingMatchCandidateRepository(db), registry).
		WithReleaseReader(mbprovider.ReleaseRepository{})
	matchingReview := service.NewMatchingReviewService(persistence.NewIncomingMatchCandidateRepository(db))
	matchingWrites := persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(riverSlot)
	matchingManual := service.NewMatchingManualService(matchingWrites)
	matchingLocal := service.NewMatchingLocalService(matchingWrites)
	libraryRepository := persistence.NewLibraryRepository(db).WithArtistPhotoJobs(riverSlot).WithAutomaticFirstCoverWakes(riverSlot)
	coverDerivatives := service.NewPublicationCoverDerivatives(libraryRepository)
	catalogStore := persistence.NewLocalProviderRepository(db,
		local.NewRepository(db),
		mbprovider.NewRecordingRepository(db, persistence.CatalogMusicBrainzSource),
	)
	localProviderCatalog := service.NewLocalProviderCatalog(catalogStore, persistence.NewGenreCatalogRepository(db)).WithRecordingHydrator(providerFetch)
	matchingLocalCreate := service.MatchingLocalCreateService{
		Repository: persistence.MatchingLocalCreator{Matching: matchingWrites, Catalog: catalogStore},
	}
	libraryCatalog := service.NewLibraryCatalog(libraryRepository)
	mediaCache := mediacache.New(providerCache, registry.GetMediaPolicy)
	appleMusic := applemusic.NewClient(nil)
	libraryArtistPhotos := service.NewLibraryArtistPhotos(libraryRepository, registry, providerFetch, newLibraryArtistPhotoResolver(appleMusic, mediaCache))
	libraryRecordingSearch := service.NewLibraryRecordingSearch(providerFetch, setupManagerRepository, libraryRepository)
	libraryReleaseDetails := service.NewLibraryReleaseDetails(libraryRepository)
	libraryProviderRefresh := service.NewLibraryProviderRefresh(libraryRepository, providerFetch)
	libraryRepository.SetCatalogMatchPlanner(service.PlanMetadataSourcePath)
	libraryRepository.WithCatalogMatchLocal(func(tx bun.Tx) *persistence.LocalProviderRepository {
		return persistence.NewLocalProviderRepository(tx, local.NewRepository(tx))
	})
	libraryReleaseRematch := service.NewLibraryReleaseRematch(libraryRepository, providerFetch, registry)
	libraryPrimaryArtists := service.NewLibraryPrimaryArtists(libraryRepository)
	libraryMetadata := service.NewLibraryMetadataService(libraryRepository)
	libraryReleaseCovers := service.NewReleaseCovers(libraryRepository).
		WithPublicationCoverDerivatives(coverDerivatives).
		WithPublicationAdmission(
			registry, setupManagerRepository, setupManagerRepository, riverSlot,
			tools.Platform{GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH},
		)
	coverArtClient := coverart.NewClient(nil)
	releaseArtworkScheduler := service.NewReleaseArtworkScheduler(libraryRepository, riverSlot)
	providerArtwork := service.NewProviderArtwork(libraryRepository, coverArtClient, releaseArtworkScheduler).
		WithAppleMusic(providerFetch, appleMusic).
		WithCoverPolicy(registry, mediaCache).
		WithPublicationCoverDerivatives(coverDerivatives)
	libraryReleaseCoverCandidates := service.NewReleaseCoverCandidates(libraryRepository, providerArtwork, libraryReleaseCovers)
	libraryReleaseCoverGallery := service.NewReleaseCoverGallery(libraryRepository, riverSlot)
	lyricsTransport := lrclib.NewPublicTransport(nil)
	// Background preparation waits its turn through server-directed cooldowns
	// without turning the wait into a missing lyric. The shared transport
	// restarts the network deadline after admission.
	preparationLyrics, err := lrclib.NewClient(&http.Client{Transport: lyricsTransport})
	if err != nil {
		return fmt.Errorf("create LRCLIB preparation client: %w", err)
	}
	preparationResolver := service.NewCachedPublicationLyricsResolver(registry, preparationLyrics, mediaCache)
	lyricsClient, err := lrclib.NewClient(&http.Client{Transport: lyricsTransport, Timeout: 10 * time.Second})
	if err != nil {
		return fmt.Errorf("create LRCLIB client: %w", err)
	}
	publicationLyricsResolver := service.NewCachedPublicationLyricsResolver(registry, lyricsClient, mediaCache)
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
	setupManagerRepository.SetPublicationMatchingScorer(service.ScorePublicationMatchingCapture)
	setupManagerRepository.SetLocalAlbumScorer(service.ScorePublicationMatchingLayoutCapture)
	localRecheckRepository := persistence.NewIncomingMatchCandidateRepository(db).
		WithRiverInserter(riverSlot).
		WithAutomaticAlbumPublicationScorer(service.ScorePublicationMatchingLayoutCapture)
	setupManagerRepository.SetSecondaryScorer(service.ScoreSecondaryEdition)
	localRecheckRepository.SetSecondaryScorer(service.ScoreSecondaryEdition)
	localFallbackCatalog := service.NewMatchingLocalCatalogSnapshotService(localcatalog.Catalog{
		CheckEnabled: func(ctx context.Context) error {
			return persistence.CheckCatalogEnabled(ctx, db, "local")
		},
		Repository: persistence.NewMatchingLocalCatalogRepository(db),
	})
	incomingMatchingReconciliation.WithLocalFallback(localRecheckRepository, localFallbackCatalog)
	localRecheck := service.NewMatchingLocalRecheckService(localRecheckRepository, providerFetch).WithPublicationAdmission(libraryPublications, riverSlot)
	localRecheckWorker := jobs.NewMatchingLocalRecheckDueWorker(localRecheck)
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
		setupManagerRepository, riverSlot, preparationResolver, registry,
		tools.Platform{GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH}, publicationCommands,
	)
	publicationAssetWorker := jobs.NewPublicationAssetWorker(publicationAssets, operationService)
	publicationLyricsPreparationWorker := jobs.NewPublicationLyricsPreparationWorker(libraryPublications, operationService)
	obsoleteOutputCleanupRunner := service.NewObsoletePublicationOutputCleanupRunner(setupManagerRepository, registry, publicationCoordinator, nil)
	obsoleteOutputCleanupWorker := jobs.NewObsoletePublicationOutputCleanupWorker(obsoleteOutputCleanupRunner)
	publicationAutoAlbumWorker := jobs.NewPublicationAutoAlbumWorker(setupManagerRepository, libraryPublications)
	publicationAutoAlbumWorker.SetIncomingGroupsRefresher(incomingGroups)
	publicationSourceCleanupRequestWorker := jobs.NewPublicationSourceCleanupRequestWorker(
		func(ctx context.Context, originID uuid.UUID) (persistence.PublicationSourceCleanupAdmissionResult, error) {
			return setupManagerRepository.ConsumePublicationSourceCleanupRequest(ctx, originID, riverSlot)
		})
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
	installWorker.SetMoveWorker(moveWorker)
	installWorker.SetExecutionInputsReader(setupManagerRepository)
	moveWorker.SetExecutionInputsReader(setupManagerRepository)
	sourceRoots := service.NewSourceRoots(sourceInventory, registry)
	scanWorker := jobs.NewSourceScanWorker(
		scanWorkerRepository{SetupManagerRepository: setupManagerRepository, SourceInventoryRepository: sourceInventory},
	)
	analysisWorker := jobs.NewSourceAnalysisWorker(
		analysisWorkerRepository{SetupManagerRepository: setupManagerRepository, SourceInventoryRepository: sourceInventory},
		operationService, registry, registry, platform,
	)
	analysisWorker.WithInputPreparer(service.NewSourceAnalysisInputPreparer(
		sourceInventory, persistence.NewSourceAnalysisArtifactRepository(db), registry, nil, nil,
	))
	artifactCleanupWorker := jobs.NewSourceAnalysisArtifactCleanupWorker(setupManagerRepository, operationService)
	libraryArtistPhotoWorker := jobs.NewLibraryArtistPhotoWorker(libraryRepository, libraryArtistPhotos)
	libraryEditionArtworkWorker := jobs.NewLibraryEditionArtworkWorker(providerArtwork)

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
		ttlSweep := service.NewMusicBrainzTTLSweep(providerFetch, setupManagerRepository, riverSlot)
		ttlSweep.Rechecker = &service.PublishedEditionRechecker{Repository: setupManagerRepository}
		river.AddWorker(workers, jobs.NewMusicBrainzTTLSweepWorker(ttlSweep))
		river.AddWorker(workers, &jobs.MusicBrainzGroupWorker{Fetch: providerFetch})
		river.AddWorker(workers, &jobs.PublishedSearchWorker{Published: providerFetch.PublishedSearch(localFallbackCatalog)})
		river.AddWorker(workers, jobs.NewProviderCatalogEntityWorker(providerFetch))
		river.AddWorker(workers, jobs.NewProviderArtistCardWorker(providerFetch))
		river.AddWorker(workers, publicationAutoAlbumWorker)
		river.AddWorker(workers, jobs.NewAutomaticAlbumPositionWorker(libraryPublications, setupManagerRepository, incomingGroups))
		river.AddWorker(workers, genreCatalogWorker)
		river.AddWorker(workers, matchingEvaluationWorker)
		river.AddWorker(workers, jobs.NewCurrentArtistCalculationWorker(setupManagerRepository, riverSlot, operationService))
		river.AddWorker(workers, jobs.NewCurrentFallbackCalculationWorker(matchingAcquisition, setupManagerRepository, operationService))
		river.AddWorker(workers, &jobs.FallbackArtistCatalogWorker{Acquisition: matchingAcquisition})
		river.AddWorker(workers, matchingApplyWorker)
		river.AddWorker(workers, localRecheckWorker)
		river.AddWorker(workers, jobs.NewMatchingLocalRecheckFetchWorker(localRecheck))
		river.AddWorker(workers, jobs.NewMatchingLocalRecheckSettlementWorker(localRecheck))
		river.AddWorker(workers, jobs.NewMatchingRecheckMovedFinalizeWorker(libraryPublications))
		river.AddWorker(workers, publicationWorker)
		river.AddWorker(workers, publicationAssetWorker)
		river.AddWorker(workers, jobs.NewAutomaticAlbumFirstLyricsWorker(publicationAssets))
		river.AddWorker(workers, jobs.NewAutomaticAlbumFirstCoverWorker(libraryPublications, setupManagerRepository, riverSlot).WithIncomingGroupsRefresher(incomingGroups))
		river.AddWorker(workers, publicationLyricsPreparationWorker)
		registerLibraryDeletionWorker(workers, libraryDeletionWorker)
		river.AddWorker(workers, obsoleteOutputCleanupWorker)
		river.AddWorker(workers, publicationSourceCleanupRequestWorker)
		river.AddWorker(workers, incomingMatchingReconcileWorker)
		river.AddWorker(workers, jobs.NewSourceAnalysisRootWakeWorker(sourceAnalysis, setupManagerRepository))
		river.AddWorker(workers, libraryArtistPhotoWorker)
		river.AddWorker(workers, libraryEditionArtworkWorker)
	}
	queueLimits := jobs.NewQueueWorkerLimits(jobs.WorkerCapacity{
		SourceAnalysis:            sourceFileConcurrency,
		MusicBrainzSelfHosted:     load.MusicBrainzSelfHostedConcurrency,
		CheckMusicBrainz:          checkMusicBrainz,
		MusicBrainzUsesSelfHosted: usesSelfHostedMusicBrainz(musicBrainzTarget.Mode, musicBrainzTarget.BaseURL),
		QueueWorkers:              load.QueueWorkers,
	})
	operationsPipeline := service.NewOperationsPipeline(
		setupManagerRepository, sourceInventory, queueLimits, tools.HeavySubprocessUsage,
	).WithCoordinatorPools(func() []service.PipelinePool {
		pools := providerTransportPipelinePools()
		for _, pool := range groupingPool.PipelinePools() {
			if pool.Name == "incoming-grouping" {
				pools = append(pools, pool)
			}
		}
		return pools
	})
	for _, setObserver := range []func(func()){
		applemusic.SetRequestPoolObserver, coverart.SetRequestPoolObserver, artistphoto.SetRequestPoolObserver,
	} {
		setObserver(operationsPipeline.Notify)
		defer setObserver(nil)
	}
	groupingPool.SetPipelineNotifier(operationsPipeline.Notify)
	defer jobs.WireOperationsPipeline(operationsPipeline, queueLimits, incomingGroups)()
	registry.WithConcurrencyObserver(queueLimits.SetSourceAnalysis)
	registry.SetMusicBrainzTargetObserver(func(mode, baseURL string) {
		queueLimits.SetMusicBrainzSelfHosted(usesSelfHostedMusicBrainz(mode, baseURL))
	})
	registry.SetBackgroundLoadObserver(func(next settings.BackgroundLoadSettings) {
		tools.SetHeavySubprocessLimit(next.SubprocessLimit)
		selfHostedPool.SetLimit(musicbrainz.SelfHostedHTTPLimit(next.MusicBrainzSelfHostedConcurrency))
		queueLimits.ApplyBackgroundLoad(next.QueueWorkers, next.MusicBrainzSelfHostedConcurrency)
	})
	riverClient, riverListenerPool, err := jobs.PrepareWithWorkerLimits(
		ctx, config.DatabaseURL, sqldb, registerWorkers, queueLimits, jobs.NewMusicBrainzTTLSweepPeriodicJob(),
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
	sourceInventory.SetRiverInserter(workEnqueuer)
	scanWorker.SetAnalysisBatchInserter(workEnqueuer)
	if err := setupManagerRepository.RecoverMatchingRuntime(ctx, riverSlot); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("recover matching runtime: %w", err)
	}
	if err := setupManagerRepository.RecoverMandatoryMatchingProviderDeliveries(ctx, riverSlot); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("recover mandatory matching provider deliveries: %w", err)
	}
	if err := jobs.ReconcileInterruptedOperations(ctx, setupManagerRepository, operationService,
		setupManagerRepository.RiverJobLiveness, registry); err != nil {
		return fmt.Errorf("reconcile interrupted operations: %w", err)
	}
	started := time.Now()
	if err := setupManagerRepository.DeleteSucceededBefore(ctx, started.UTC().Add(-24*time.Hour)); err != nil {
		logger.WarnContext(ctx, "clean up old operations at startup", "stage", "cleaning_up",
			"reason", "operation_cleanup_failed", "duration_ms", time.Since(started).Milliseconds())
	}
	if err := setupManagerRepository.RunInlineWork(ctx, sourceAnalysis.DispatchPending); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("dispatch pending source analysis: %w", err)
	}
	if err := matchingReconcileDispatcher.DispatchPendingMatchingReconciliations(ctx); err != nil && !onlyDeferredByToolInstallation(err) {
		return fmt.Errorf("dispatch pending incoming matching reconciliations: %w", err)
	}
	workspaceSweeper := service.NewPublicationWorkspaceSweeper(setupManagerRepository, logger)
	retiredWorkspaceSweeper := service.NewRetiredPublicationStagingSweeper(setupManagerRepository)
	sweepPublicationWorkspaces := func(ctx context.Context) {
		runPublicationWorkspaceCleanupPass(ctx, logger, workspaceSweeper.Sweep, "workspace_cleanup_failed")
		runPublicationWorkspaceCleanupPass(ctx, logger, retiredWorkspaceSweeper.Sweep, "retired_workspace_cleanup_failed")
	}
	sweepPublicationWorkspaces(ctx)
	started = time.Now()
	if err := publicationExecutor.SweepPublicationStaging(ctx); err != nil {
		logger.WarnContext(ctx, "recover publication staging at startup", "stage", "cleaning_up",
			"reason", "staging_cleanup_failed", "duration_ms", time.Since(started).Milliseconds())
	}
	started = time.Now()
	if _, err := artifactCleanupDrain.RecoverAtStartup(ctx); err != nil {
		logger.WarnContext(ctx, "recover staged analysis artifacts at startup", "stage", "cleaning_up",
			"reason", "artifact_cleanup_failed", "duration_ms", time.Since(started).Milliseconds())
	}
	catchUpSourceCleanup := func(ctx context.Context) error {
		for {
			more, err := setupManagerRepository.CatchUpPublicationSourceCleanupAfterAnalysis(ctx, riverSlot)
			if err != nil || !more {
				return err
			}
		}
	}
	catchUpLocalRechecks := func(ctx context.Context) error {
		const pageSize = 128
		for {
			count, err := localRecheckRepository.CatchUpMatchingLocalRecheckDueJobs(ctx, pageSize)
			if err != nil || count < pageSize {
				return err
			}
		}
	}
	enrichmentHandoff := jobs.NewMusicBrainzEnrichmentHandoff()
	recoverGenreCatalog := func(ctx context.Context, jobID int64) error {
		id, err := genreCatalogRepository.RecoverTerminalRefresh(ctx, jobID)
		if id != uuid.Nil {
			operationService.Notify(id)
		}
		return err
	}
	recoverPublicationDeliveries := func(ctx context.Context, jobID int64) error {
		// Missing delivery repair and terminal settlement are ordered per
		// owner inside the repository, so one blocked repair cannot stop others.
		if jobID != 0 {
			return setupManagerRepository.RecoverTerminalPublicationJob(ctx, jobID)
		}
		return setupManagerRepository.RecoverTerminalPublications(ctx)
	}
	catchUpTerminalHandoffs := func(ctx context.Context) error {
		enrichmentHandoff.Wake()
		publicationUpdateErr := libraryPublications.DrainPendingPublicationChanges(ctx)
		ttlErr := jobs.RecoverTerminalMusicBrainzTTL(ctx, setupManagerRepository, operationService, nil)
		return parkDuringToolInstallation(errors.Join(ttlErr, setupManagerRepository.RecoverTerminalSourceScanHandoffs(ctx),
			sourceInventory.RecoverTerminalSourceAnalysisDeliveries(ctx),
			jobs.RecoverLostToolsDeliveries(ctx, setupManagerRepository, operationService, 0),
			setupManagerRepository.CatchUpMissingSourceAnalysisArtifactCleanupDeliveries(ctx, 0),
			setupManagerRepository.RecoverTerminalSourceAnalysisArtifactCleanupDeliveries(ctx, 0),
			setupManagerRepository.CatchUpMissingMaintenanceDeliveries(ctx, 0),
			catchUpSourceCleanup(ctx),
			setupManagerRepository.RecoverTerminalPublicationSourceCleanupRequests(ctx, riverSlot),
			setupManagerRepository.RecoverTerminalPublicationSourceCleanupExecutions(ctx, 0),
			setupManagerRepository.RecoverTerminalAutomaticAlbumPlanners(ctx),
			setupManagerRepository.RecoverTerminalAutomaticAlbumChildren(ctx),
			setupManagerRepository.RecoverAutomaticFirstCoverDeliveries(ctx, 0, riverSlot),
			setupManagerRepository.RecoverAutomaticFirstLyricsDeliveries(ctx, 0, riverSlot),
			setupManagerRepository.RecoverPublicationLyricsLookups(ctx, 0, riverSlot),
			recoverGenreCatalog(ctx, 0),
			providerCache.RecoverProviderArtistCardDeliveries(ctx, riverSlot, 0),
			libraryRepository.RecoverLibraryArtworkDeliveries(ctx, 0, riverSlot),
			recoverPublicationDeliveries(ctx, 0),
			matchingReconcileDispatcher.DispatchPendingMatchingReconciliations(ctx),
			setupManagerRepository.RecoverMatchingRuntime(ctx, riverSlot),
			setupManagerRepository.RecoverUndeliveredMatchingApplies(ctx, riverSlot),
			setupManagerRepository.RecoverMissingMatchingRecheckMovedFinalizeDeliveries(ctx),
			catchUpLocalRechecks(ctx),
			setupManagerRepository.RunInlineWork(ctx, sourceAnalysis.DispatchPending),
			publicationUpdateErr))
	}
	handoffContext, stopHandoff := context.WithCancel(ctx)
	workspaceCleanupDone := make(chan struct{})
	defer func() {
		stopHandoff()
		<-workspaceCleanupDone
	}()
	go func() {
		defer close(workspaceCleanupDone)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		runPublicationWorkspaceCleanup(handoffContext, ticker.C, func(ctx context.Context) {
			sweepPublicationWorkspaces(ctx)
			runPublicationWorkspaceCleanupPass(ctx, logger, func(ctx context.Context) error {
				_, err := artifactCleanupDrain.Drain(ctx)
				return err
			}, "artifact_cleanup_failed")
		})
	}()
	mediaDone := make(chan struct{})
	defer func() {
		stopHandoff()
		<-mediaDone
	}()
	go func() {
		defer close(mediaDone)
		mediaCache.Run(handoffContext, logger)
	}()
	enrichmentDispatcher := service.NewProviderEnrichmentDispatcher(registry, persistence.NewProviderCacheRepository(db), riverSlot)
	enrichmentDone := make(chan struct{})
	defer func() {
		stopHandoff()
		<-enrichmentDone
	}()
	go func() {
		defer close(enrichmentDone)
		enrichmentHandoff.Run(handoffContext, riverListenerPool.Config().ConnConfig, enrichmentDispatcher.Dispatch, logger)
	}()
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
			jobs.IncomingMatchingHandoffRecovery{
				GroupingDirty: func(ctx context.Context) (bool, error) {
					state, err := groupingRepository.State(ctx)
					return state.NeedsRefresh, err
				},
				RecoverOutbox: func(ctx context.Context) error {
					return parkDuringToolInstallation(errors.Join(
						sourceInventory.RecoverMatchingReconciliationBatch(ctx, riverSlot, logger),
						catchUpLocalRechecks(ctx),
					))
				},
			},
			logger,
		)
	}()
	terminalDone := make(chan struct{})
	defer func() {
		stopHandoff()
		<-terminalDone
	}()
	go func() {
		defer close(terminalDone)
		jobs.RunRiverTerminalListener(
			handoffContext, riverListenerPool.Config().ConnConfig,
			func(ctx context.Context, jobID int64) error {
				var kind string
				var toolInstall bool
				err := sqldb.QueryRowContext(ctx, `SELECT kind,'melotrove-tool-installation'=ANY(tags)
					FROM river_job WHERE id=$1 AND state IN ('completed','cancelled','discarded')`, jobID).Scan(&kind, &toolInstall)
				if errors.Is(err, sql.ErrNoRows) {
					// The terminal job may have been pruned before this
					// notification was consumed. Recover by exact owner
					// wherever the ledger still has its delivery ID.
					enrichmentHandoff.Wake()
					return parkDuringToolInstallation(errors.Join(
						setupManagerRepository.RecoverAutomaticFirstCoverDeliveries(ctx, jobID, riverSlot),
						setupManagerRepository.RecoverAutomaticFirstLyricsDeliveries(ctx, jobID, riverSlot),
						setupManagerRepository.RecoverTerminalAutomaticAlbumPlanners(ctx),
						setupManagerRepository.RecoverTerminalAutomaticAlbumChildren(ctx),
						setupManagerRepository.RecoverPublicationLyricsLookups(ctx, jobID, riverSlot),
						recoverPublicationDeliveries(ctx, jobID),
						setupManagerRepository.RecoverTerminalSourceScanJob(ctx, jobID),
						sourceInventory.RecoverTerminalSourceAnalysis(ctx, jobID),
						jobs.RecoverLostToolsDeliveries(ctx, setupManagerRepository, operationService, jobID),
						jobs.RecoverTerminalMusicBrainzTTL(ctx, setupManagerRepository, operationService, &jobID),
						recoverGenreCatalog(ctx, jobID),
						providerCache.RecoverProviderArtistCardDeliveries(ctx, riverSlot, jobID),
						libraryRepository.RecoverLibraryArtworkDeliveries(ctx, jobID, riverSlot),
						sourceInventory.RecoverMatchingReconciliationForTerminalJob(ctx, riverSlot, jobID),
						setupManagerRepository.RecoverMatchingRuntimeForTerminalJob(ctx, riverSlot, jobID),
						setupManagerRepository.RecoverMatchingApplyForTerminalJob(ctx, riverSlot, jobID),
						setupManagerRepository.CatchUpMissingMaintenanceDeliveries(ctx, jobID),
						setupManagerRepository.CatchUpMissingSourceAnalysisArtifactCleanupDeliveries(ctx, jobID),
						setupManagerRepository.RecoverTerminalPublicationSourceCleanupRequests(ctx, riverSlot),
						setupManagerRepository.RecoverTerminalPublicationSourceCleanupExecutions(ctx, jobID),
						catchUpSourceCleanup(ctx),
						setupManagerRepository.RecoverMissingMatchingRecheckMovedFinalizeDeliveries(ctx),
						catchUpLocalRechecks(ctx),
						setupManagerRepository.RunInlineWork(ctx, sourceAnalysis.DispatchPending),
					))
				}
				if err != nil {
					return fmt.Errorf("read committed terminal job: %w", err)
				}
				if toolInstall {
					return catchUpTerminalHandoffs(ctx)
				}
				switch kind {
				case (persistence.ToolsOperationArgs{}).Kind():
					return parkDuringToolInstallation(jobs.RecoverLostToolsDeliveries(ctx, setupManagerRepository, operationService, jobID))
				case persistence.MusicBrainzTTLBackgroundJobKind, (service.ProviderFetchOperationArgs{}).Kind():
					return parkDuringToolInstallation(jobs.RecoverTerminalMusicBrainzTTL(ctx, setupManagerRepository, operationService, &jobID))
				case (persistence.GenreCatalogRefreshArgs{}).Kind():
					return parkDuringToolInstallation(recoverGenreCatalog(ctx, jobID))
				case (persistence.MusicBrainzCatalogEntityArgs{}).Kind():
					enrichmentHandoff.Wake()
					return nil
				case (persistence.MusicBrainzArtistCardArgs{}).Kind():
					return parkDuringToolInstallation(providerCache.RecoverProviderArtistCardDeliveries(ctx, riverSlot, jobID))
				case service.SourceScanJobKind:
					return parkDuringToolInstallation(setupManagerRepository.RecoverTerminalSourceScanJob(ctx, jobID))
				case persistence.SourceAnalysisJobKind:
					if err := sourceInventory.RecoverTerminalSourceAnalysis(ctx, jobID); err != nil {
						return parkDuringToolInstallation(err)
					}
					return parkDuringToolInstallation(setupManagerRepository.ResumePublicationSourceCleanupAfterAnalysis(ctx, jobID, riverSlot))
				case persistence.SourceAnalysisRootWakeJobKind:
					return parkDuringToolInstallation(setupManagerRepository.RunInlineWork(ctx, sourceAnalysis.DispatchPending))
				case (persistence.PublicationAutoAlbumArgs{}).Kind():
					return setupManagerRepository.RecoverTerminalAutomaticAlbumPlanner(ctx, jobID)
				case (persistence.AutomaticAlbumPositionArgs{}).Kind():
					return setupManagerRepository.RecoverTerminalAutomaticAlbumChild(ctx, jobID)
				case (persistence.AutomaticAlbumFirstCoverArgs{}).Kind():
					return parkDuringToolInstallation(setupManagerRepository.RecoverAutomaticFirstCoverDeliveries(ctx, jobID, riverSlot))
				case (persistence.AutomaticAlbumFirstLyricsArgs{}).Kind():
					return parkDuringToolInstallation(setupManagerRepository.RecoverAutomaticFirstLyricsDeliveries(ctx, jobID, riverSlot))
				case publication.LyricsPreparationOperationKind:
					return setupManagerRepository.RecoverPublicationLyricsLookups(ctx, jobID, riverSlot)
				case (persistence.LibraryArtistPhotoArgs{}).Kind(), (persistence.LibraryEditionArtworkArgs{}).Kind():
					return libraryRepository.RecoverLibraryArtworkDeliveries(ctx, jobID, riverSlot)
				case (persistence.PublicationSourceCleanupRequestArgs{}).Kind():
					return parkDuringToolInstallation(setupManagerRepository.RecoverTerminalPublicationSourceCleanupRequest(ctx, jobID, riverSlot))
				case jobs.PublicationSourceCleanupJobKind, jobs.PublicationSourceCleanupRetryJobKind:
					return parkDuringToolInstallation(setupManagerRepository.RecoverTerminalPublicationSourceCleanupExecutions(ctx, jobID))
				case persistence.SourceAnalysisArtifactCleanupJobKind:
					return parkDuringToolInstallation(setupManagerRepository.RecoverTerminalSourceAnalysisArtifactCleanupDeliveries(ctx, jobID))
				case persistence.IncomingMatchingReconcileJobKind:
					return parkDuringToolInstallation(sourceInventory.RecoverMatchingReconciliationForTerminalJob(ctx, riverSlot, jobID))
				case (persistence.MatchingEvaluationWakeArgs{}).Kind(),
					(persistence.CurrentArtistCalculationJobArgs{}).Kind(), (persistence.CurrentFallbackCalculationJobArgs{}).Kind():
					return parkDuringToolInstallation(setupManagerRepository.RecoverMatchingRuntimeForTerminalJob(ctx, riverSlot, jobID))
				case persistence.MatchingApplyOperationKind:
					return parkDuringToolInstallation(setupManagerRepository.RecoverMatchingApplyForTerminalJob(ctx, riverSlot, jobID))
				case persistence.MatchingLocalRecheckDueJobKind, persistence.MatchingLocalRecheckFetchJobKind, persistence.MatchingLocalRecheckSettlementJobKind:
					_, err := localRecheckRepository.RecoverMatchingLocalRecheckForTerminalJob(ctx, jobID)
					return parkDuringToolInstallation(err)
				default:
					return setupManagerRepository.RecoverTerminalPublicationJob(ctx, jobID)
				}
			},
			catchUpTerminalHandoffs,
			logger,
		)
	}()
	publicationCleanupHoldDone := make(chan struct{})
	defer func() {
		stopHandoff()
		<-publicationCleanupHoldDone
	}()
	go func() {
		defer close(publicationCleanupHoldDone)
		jobs.RunPublicationCleanupHoldListener(handoffContext, riverListenerPool.Config().ConnConfig,
			func(ctx context.Context, origin, location, work uuid.UUID) error {
				return setupManagerRepository.WakePublicationCleanupHold(ctx, origin, location, work, riverSlot)
			},
			func(ctx context.Context) error {
				return setupManagerRepository.CatchUpPublicationCleanupHoldWaits(ctx, riverSlot)
			}, logger)
	}()
	publicationUpdatesDone := make(chan struct{})
	defer func() {
		stopHandoff()
		<-publicationUpdatesDone
	}()
	go func() {
		defer close(publicationUpdatesDone)
		jobs.RunPublicationReconciliationListener(
			handoffContext, riverListenerPool.Config().ConnConfig,
			func(ctx context.Context, epoch, position uuid.UUID) error {
				return errors.Join(setupManagerRepository.WakePublicationPositionWaits(ctx, epoch, position),
					parkDuringToolInstallation(libraryPublications.ApplyPendingPublicationChanges(ctx, epoch, position)))
			},
			func(ctx context.Context) error {
				return errors.Join(setupManagerRepository.CatchUpPublicationPositionWaits(ctx),
					parkDuringToolInstallation(libraryPublications.DrainPendingPublicationChanges(ctx)))
			},
			logger,
		)
	}()
	defer jobs.StartQueueWorkerWakeups(ctx, riverClient, queueLimits, logger, setupManagerRepository)()
	if err := riverClient.Start(ctx); err != nil {
		return fmt.Errorf("start River: %w", err)
	}
	logger.InfoContext(ctx, "River started")
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = riverClient.Stop(shutdown)
	}()
	toolCatalog := service.NewCatalogService(catalog, tools.Platform{
		GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH,
	})
	installOperations := service.NewInstallOperations(setupManagerRepository, catalog, tools.Platform{
		GOOS: platform.Platform.GOOS, GOARCH: platform.Platform.GOARCH,
	}, workEnqueuer, registry)
	installationRepository := persistence.NewToolInstallationRepository(db)
	installationRepository.SetRiverInserter(workEnqueuer)
	installations := service.NewInstallations(installationRepository, platform.Platform, registry, tools.NewLifecycle(nil), registry)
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
		Setup: setup, BackgroundLoad: registry, CatalogSettings: setupManagerRepository, ProviderFactory: providerFactory, Catalog: toolCatalog, InstallOperations: installOperations,
		Installations: installations, MoveTools: moveTools, Operations: apiOperations, OperationsPipeline: operationsPipeline,
		DataChanges: dataChanges,
		SourceRoots: sourceRoots, SourceLocations: sourceLocations, SourceScan: sourceScan,
		SourceAnalysis: sourceAnalysis, SourceLocationDetails: sourceLocationDetails,
		SourceArtifactCleanup: artifactCleanup, SourceCleanupRetries: sourceCleanupRetries,
		IncomingGroups: incomingGroups, IncomingTagEncoding: incomingTagEncoding, MatchingReview: matchingReview, MatchingManual: matchingManual, MatchingAuthority: matchingAuthority,
		MatchingLocal:                 matchingLocal,
		MatchingLocalCreate:           matchingLocalCreate,
		ManualReleaseSelection:        manualReleaseSelection,
		ManualPickerSearch:            manualPickerSearch,
		LibraryReleaseDetails:         libraryReleaseDetails,
		LibraryTagComparisons:         service.NewLibraryTagComparisons(libraryRepository),
		LibraryCatalog:                libraryCatalog,
		LibraryRecordingSearch:        libraryRecordingSearch,
		LibraryProviderRefresh:        libraryProviderRefresh,
		LibraryReleaseRematch:         libraryReleaseRematch,
		GenreCatalog:                  genreCatalog,
		LibraryPrimaryArtists:         libraryPrimaryArtists,
		LibraryMetadata:               libraryMetadata,
		LibraryReleaseCovers:          libraryReleaseCovers,
		LibraryReleaseCoverCandidates: libraryReleaseCoverCandidates,
		LibraryReleaseCoverGallery:    libraryReleaseCoverGallery,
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

func usesSelfHostedMusicBrainz(mode, baseURL string) bool {
	if mode != "self-hosted" {
		return false
	}
	endpoint, err := url.Parse(baseURL)
	return err == nil && endpoint.Hostname() != "" && !musicbrainz.IsPublicHost(endpoint.Hostname())
}

func providerTransportPipelinePools() []service.PipelinePool {
	sources := []struct {
		name  string
		usage func() (busy, limit, waiting int)
	}{
		{"provider-apple-music", applemusic.RequestPoolUsage},
		{"provider-cover-art-archive", coverart.RequestPoolUsage},
		{"provider-wikimedia", artistphoto.RequestPoolUsage},
	}
	pools := make([]service.PipelinePool, 0, len(sources))
	for _, source := range sources {
		busy, limit, waiting := source.usage()
		pools = append(pools, service.PipelinePool{
			Name: source.name, Busy: busy, Limit: limit, Ready: waiting,
		})
	}
	return pools
}
