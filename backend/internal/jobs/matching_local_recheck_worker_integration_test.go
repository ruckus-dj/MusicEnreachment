//go:build integration

package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	localcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/local"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Stop the Local-only delivery after its real save, before selection and ACK.
type interruptedLocalSelection struct {
	*persistence.IncomingMatchCandidateRepository
	stop   error
	scores int
}

func (s *interruptedLocalSelection) ResolveCatalogSelection(ctx context.Context, groupID uuid.UUID, generation int64) error {
	if s.stop != nil {
		return s.stop
	}
	return s.IncomingMatchCandidateRepository.ResolveCatalogSelection(ctx, groupID, generation)
}

func (s *interruptedLocalSelection) CompareIncomingLocal(ctx context.Context, groupID uuid.UUID, generation int64, key string, compare func() error) (bool, error) {
	return s.IncomingMatchCandidateRepository.CompareIncomingLocal(ctx, groupID, generation, key, func() error {
		s.scores++
		return compare()
	})
}

type localRecheckProviderMode int

const (
	localRecheckProviderHealthy localRecheckProviderMode = iota
	localRecheckProviderBlocked
	localRecheckProviderRetarget
	localRecheckProviderRetargetCapture
	localRecheckProviderOutage
	localRecheckProviderIncomplete
	localRecheckProviderRedelivery
	localRecheckProviderGenerationRace
	localRecheckProviderDestinationRace
	localRecheckProviderBindingChange
	localRecheckProviderMissingReceipt
	localRecheckProviderManualChange
	localRecheckPinnedLocal
	localRecheckPinAfterAdmission
	localRecheckProviderMoveRestart
	localRecheckProviderSamePathRestart
	localOnlyFirstPublication
	localPreferredFirstPublication
)

func TestMatchingLocalRecheckPublicationRejectsLostAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		mode localRecheckProviderMode
	}{
		{"missing receipt", localRecheckProviderMissingReceipt},
		{"manual metadata changed", localRecheckProviderManualChange},
		{"Local pinned after admission", localRecheckPinAfterAdmission},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runLocalFallbackAndMusicBrainzRecovery(t, "same position", test.mode)
		})
	}
}

func TestMatchingLocalRecheckFrozenPublicationSurvivesBindingChangePostgreSQL(t *testing.T) {
	t.Parallel()
	runLocalFallbackAndMusicBrainzRecovery(t, "same position", localRecheckProviderBindingChange)
}

func TestMatchingLocalRecheckDestinationMappingRacePostgreSQL(t *testing.T) {
	t.Parallel()
	runLocalFallbackAndMusicBrainzRecovery(t, "different position", localRecheckProviderDestinationRace)
}

func TestMatchingLocalRecheckReconciliationGenerationRacePostgreSQL(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"same position", "different position"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			runLocalFallbackAndMusicBrainzRecovery(t, scenario, localRecheckProviderGenerationRace)
		})
	}
}

func TestLocalFallbackAndMusicBrainzRecoveryPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, scenario string
		mode           localRecheckProviderMode
	}{
		{"without CURRENT", "without CURRENT", localRecheckProviderHealthy},
		{"enable automatic publication after Local history cleanup", "cleanup while waiting", localRecheckProviderHealthy},
		{"manual selection cancels waiting Local recheck", "cancel while waiting", localRecheckProviderHealthy},
		{"preferred Local before MusicBrainz responds", "without CURRENT", localPreferredFirstPublication},
		{"first Local publication with MusicBrainz disabled", "without CURRENT", localOnlyFirstPublication},
		{"same position", "same position", localRecheckProviderHealthy},
		{"same position pinned Local", "same position", localRecheckPinnedLocal},
		{"different position", "different position", localRecheckProviderHealthy},
		{"three Local assignments and two CURRENT", "partial recovery", localRecheckProviderHealthy},
		{"manual decision before apply", "manual decision before apply", localRecheckProviderHealthy},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runLocalFallbackAndMusicBrainzRecovery(t, test.scenario, test.mode)
		})
	}
}

// TestMatchingLocalRecheckBlockedProviderDoesNotOccupyDispatchPostgreSQL
// proves the provider retrieval leaves the matching-local-recheck queue free:
// a blocked provider delays only the provider job, and a second dispatch tick
// completes without creating a duplicate retrieval or continuation.
func TestMatchingLocalRecheckBlockedProviderDoesNotOccupyDispatchPostgreSQL(t *testing.T) {
	t.Parallel()
	runLocalFallbackAndMusicBrainzRecovery(t, "same position", localRecheckProviderBlocked)
}

// TestMatchingLocalRecheckProviderFailurePostponesPostgreSQL proves the
// preserved terminal classifications: an outage postpones 15 minutes, while an
// incomplete accepted answer postpones one hour without releasing the veto.
// TestMatchingLocalRecheckTargetWitnessFencePostgreSQL changes the comparison
// threshold while provider HTTP is in flight. The fetch must not persist a
// stale handoff or decide the new target.
func TestMatchingLocalRecheckTargetWitnessFencePostgreSQL(t *testing.T) {
	t.Parallel()
	runLocalFallbackAndMusicBrainzRecoveryMode(t, "same position", localRecheckProviderRetarget, 0)
}

func TestMatchingLocalRecheckCaptureWitnessFencePostgreSQL(t *testing.T) {
	t.Parallel()
	runLocalFallbackAndMusicBrainzRecoveryMode(t, "same position", localRecheckProviderRetargetCapture, 0)
}

func TestMatchingLocalRecheckHandoffRedeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	runLocalFallbackAndMusicBrainzRecoveryMode(t, "without CURRENT", localRecheckProviderRedelivery, 0)
}

func TestMatchingLocalRecheckProviderFailurePostponesPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		mode  localRecheckProviderMode
		delay time.Duration
	}{
		{"outage", localRecheckProviderOutage, 15 * time.Minute},
		{"incomplete", localRecheckProviderIncomplete, time.Hour},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runLocalFallbackAndMusicBrainzRecoveryFailure(t, test.mode, test.delay)
		})
	}
}

func runLocalFallbackAndMusicBrainzRecovery(t *testing.T, scenario string, mode localRecheckProviderMode) {
	t.Helper()
	if mode == localRecheckProviderOutage || mode == localRecheckProviderIncomplete {
		t.Fatalf("provider failure mode must use the failure setup")
	}
	runLocalFallbackAndMusicBrainzRecoveryMode(t, scenario, mode, 0)
}

func runLocalFallbackAndMusicBrainzRecoveryFailure(t *testing.T, mode localRecheckProviderMode, failureDelay time.Duration) {
	t.Helper()
	runLocalFallbackAndMusicBrainzRecoveryMode(t, "same position", mode, failureDelay)
}

func runLocalFallbackAndMusicBrainzRecoveryMode(t *testing.T, scenario string, mode localRecheckProviderMode, failureDelay time.Duration) {
	runLocalFallbackAndMusicBrainzRecoveryWithHook(t, scenario, mode, failureDelay, nil)
}

func createMatchingLocalEdition(t *testing.T, ctx context.Context, db *bun.DB, album string, edition *service.LocalProviderEdition, titles ...string) service.LocalProviderItem {
	t.Helper()
	catalog := service.NewLocalProviderCatalog(persistence.NewLocalProviderRepository(db,
		local.NewRepository(db), mbprovider.NewRecordingRepository(db, persistence.CatalogMusicBrainzSource)), nil)
	artist, err := catalog.Create(ctx, "artist", service.LocalProviderItem{Name: "Fixture Artist"})
	if err != nil {
		t.Fatal(err)
	}
	credits := []service.LocalProviderCredit{{ArtistID: artist.ID, Name: "Fixture Artist"}}
	tracks := make([]service.LocalProviderTrack, 0, len(titles))
	for _, title := range titles {
		recording, err := catalog.Create(ctx, "recording", service.LocalProviderItem{Title: title, Credits: credits})
		if err != nil {
			t.Fatal(err)
		}
		tracks = append(tracks, service.LocalProviderTrack{RecordingID: recording.ID})
	}
	release, err := catalog.Create(ctx, "release", service.LocalProviderItem{
		Title: album, ReleaseGroupTitle: album, Credits: credits, Tracks: tracks, Edition: edition,
	})
	if err != nil {
		t.Fatal(err)
	}
	if edition != nil && (release.Edition == nil || release.Edition.CatalogNumber != edition.CatalogNumber) {
		t.Fatalf("Local edition lost its catalog number: %+v", release.Edition)
	}
	return release
}

// Keep the same artist and folder but give the extra file a distinct title.
func addLocalFallbackRemainder(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, number string) uuid.UUID {
	t.Helper()
	path, title, audio := "album/bonus.flac", "ZZZZ", "bonus audio"
	if number == "3" {
		path, title, audio = "album/third.flac", "Unmatched finale", "bonus audio 3"
	}
	writeScanDispatchFile(t, filepath.Join(fixture.source, path), audio)
	fixture.track = registerAnalysisDispatchLocation(t, ctx, fixture.database, fixture.root, path, 1)
	fixture.work = persistence.SourceAnalysisWork{
		ID: uuid.New(), LocationID: fixture.track.ID, SourceRootID: fixture.root.ID,
		ConfiguredPath: fixture.root.ConfiguredPath, InventoryPath: fixture.root.ConfiguredPath, RelativePath: fixture.track.RelativePath,
		SizeBytes: fixture.track.SizeBytes, Mtime: fixture.track.Mtime, OriginScanOperationID: uuid.New(),
	}
	if err := fixture.inventory.StoreSourceAnalysisWork(ctx, &fixture.work, []persistence.SourceAnalysisStepInput{
		{Step: persistence.SourceStepSHA256, State: "pending"}, {Step: persistence.SourceStepProbe, State: "pending"},
		{Step: persistence.SourceStepFingerprint, State: "pending"},
	}); err != nil {
		t.Fatal(err)
	}
	fixture.useArtistRouteMetadata()
	analysis := fixture.startWithMetadata(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *analysis.RiverJobID)
	if _, err := fixture.database.ExecContext(ctx, `UPDATE media_metadata_result
		SET observed_tags=jsonb_set(observed_tags,'{TITLE}',jsonb_build_array(?::text)) || jsonb_build_object('TRACKNUMBER',jsonb_build_array(?::text))
		WHERE id=(SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id=? AND step='metadata')`, title, number, fixture.work.ID); err != nil {
		t.Fatal(err)
	}
	return fixture.work.ID
}

func runLocalFallbackAndMusicBrainzRecoveryWithHook(t *testing.T, scenario string, mode localRecheckProviderMode, failureDelay time.Duration, afterFallback func(context.Context, analysisDispatchFixture, *persistence.ProviderCacheRepository, uuid.UUID)) {
	if mode != localRecheckPinnedLocal {
		t.Helper()
	}
	var fixture analysisDispatchFixture
	samePath := mode == localRecheckProviderSamePathRestart
	restartMove := mode == localRecheckProviderMoveRestart || samePath
	if restartMove {
		fixture = newMatchingMoveRealMediaFixture(t)
	} else {
		fixture = newAnalysisDispatchFixtureWithMetadata(t)
	}
	// This workflow specifically exercises mandatory artist-search retries.
	fixture.useArtistRouteMetadata()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	analysis := fixture.startWithMetadata(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *analysis.RiverJobID)
	partial := scenario == "partial recovery"
	cancelWaiting := scenario == "cancel while waiting"
	cleanupWaiting := scenario == "cleanup while waiting" || cancelWaiting
	var freeWork, secondWork, thirdWork uuid.UUID
	if partial {
		secondWork = addLocalFallbackRemainder(t, ctx, fixture, "2")
		thirdWork = addLocalFallbackRemainder(t, ctx, fixture, "3")
	}
	if scenario == "without CURRENT" && mode == localRecheckProviderHealthy {
		secondWork = addLocalFallbackRemainder(t, ctx, fixture, "2")
		freeWork = addLocalFallbackRemainder(t, ctx, fixture, "3")
	}
	stopRiverClient(t, fixture.client)
	if mode == localRecheckProviderRedelivery {
		// Preselection requires a completed cover inspection even when no art was found.
		result, err := fixture.database.ExecContext(ctx, `UPDATE media_metadata_result SET cover_observed=true
			WHERE id=(SELECT success_metadata_result_id FROM source_analysis_step
				WHERE work_id=? AND step='metadata' AND state='succeeded')
			AND cover_data IS NULL AND cover_error IS NULL`, fixture.work.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rows, err := result.RowsAffected(); err != nil || rows != 1 {
			t.Fatalf("record cover inspection for the redelivered source: rows=%d err=%v", rows, err)
		}
	}
	if scenario != "same position" && scenario != "manual decision before apply" {
		prepareMatchingPublicationAdmissionFixture(t, ctx, fixture)
		if freeWork != uuid.Nil {
			second := fixture
			second.work.ID = secondWork
			prepareMatchingPublicationAdmissionFixture(t, ctx, second)
			if err := fixture.settings.Set(ctx, settings.PublicationPathTemplateKey, "{TRACK_NAME}.{EXT}"); err != nil {
				t.Fatal(err)
			}
		}
		if samePath {
			if err := fixture.settings.Set(ctx, settings.PublicationPathTemplateKey, "local.{EXT}"); err != nil {
				t.Fatal(err)
			}
		}
	}
	path := filepath.Join(fixture.source, "album", "track.flac")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const artistMBID = "33333333-3333-4333-8333-333333333333"
	const releaseMBID = "44444444-4444-4444-8444-444444444444"
	const recordingQuery = "inc=artists+artist-credits+releases+genres+isrcs+work-level-rels+work-rels+artist-rels"
	var healthy atomic.Bool
	var initialOutageRequests atomic.Int64
	var recordingLookups, recordingBrowses, secondRecordingLookups atomic.Int64
	var recheckPhase atomic.Bool
	recheckEntered := make(chan struct{})
	var recheckEnteredOnce sync.Once
	recheckRelease := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if recheckPhase.Load() {
			switch mode {
			case localRecheckProviderOutage:
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			case localRecheckProviderIncomplete:
				w.Header().Set("Content-Type", "application/json")
				switch strings.TrimSuffix(r.URL.Path, "/") {
				case "/ws/2/artist":
					_, _ = fmt.Fprintf(w, `{"count":1,"offset":0,"created":"2026-01-01T00:00:00Z","artists":[{"id":%q,"name":"Fixture Artist"}]}`, artistMBID)
				case "/ws/2/artist/" + artistMBID:
					_, _ = fmt.Fprintf(w, `{"id":%q,"name":"Fixture Artist","sort-name":"Fixture Artist","genres":[],"relations":[]}`, artistMBID)
				case "/ws/2/release":
					// Duplicate released identities are accepted by the transport
					// projection but cannot support a layout recheck.
					_, _ = fmt.Fprintf(w, `{"release-count":2,"release-offset":0,"releases":[{"id":%q,"title":"Fixture Album"},{"id":%q,"title":"Fixture Album"}]}`, releaseMBID, releaseMBID)
				default:
					t.Errorf("unexpected MusicBrainz request: %s", r.URL)
					http.NotFound(w, r)
				}
				return
			case localRecheckProviderBlocked, localRecheckProviderRetarget, localRecheckProviderRetargetCapture:
				recheckEnteredOnce.Do(func() { close(recheckEntered) })
				<-recheckRelease
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/ws/2/artist":
			_, _ = fmt.Fprintf(w, `{"count":1,"offset":0,"created":"2026-01-01T00:00:00Z","artists":[{"id":%q,"name":"Fixture Artist"}]}`, artistMBID)
		case "/ws/2/artist/" + artistMBID:
			_, _ = fmt.Fprintf(w, `{"id":%q,"name":"Fixture Artist","sort-name":"Fixture Artist","genres":[],"relations":[]}`, artistMBID)
		case "/ws/2/release":
			_, _ = fmt.Fprintf(w, `{"release-count":1,"release-offset":0,"releases":[{"id":%q,"title":"Fixture Album"}]}`, releaseMBID)
		case "/ws/2/recording":
			// Only the two-track recovery layout merits a browse. Keep the
			// 404 fallback so both exact Recording lookups remain mandatory.
			const browse = "/ws/2/recording?inc=artist-credits+isrcs+genres+work-level-rels+work-rels+artist-rels&limit=100&offset=0&release=" + releaseMBID
			if !partial || !recheckPhase.Load() || r.Method != http.MethodGet || r.URL.RequestURI() != browse || recordingBrowses.Add(1) != 1 {
				t.Errorf("unexpected MusicBrainz browse: %s %s", r.Method, r.URL)
			}
			http.NotFound(w, r)
		case "/ws/2/recording/88888888-8888-4888-8888-888888888888":
			if !partial || !recheckPhase.Load() || recordingBrowses.Load() != 1 || r.Method != http.MethodGet ||
				r.URL.RawQuery != recordingQuery || secondRecordingLookups.Add(1) != 1 {
				t.Errorf("unexpected second Recording lookup: %s %s", r.Method, r.URL)
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"88888888-8888-4888-8888-888888888888","title":"ZZZZ","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}],"releases":[]}`, artistMBID)
		case "/ws/2/recording/66666666-6666-4666-8666-666666666666":
			if partial && (recordingBrowses.Load() != 1 || r.Method != http.MethodGet || r.URL.RawQuery != recordingQuery) {
				t.Errorf("unexpected first Recording lookup: %s %s", r.Method, r.URL)
				http.NotFound(w, r)
				return
			}
			recordingLookups.Add(1)
			_, _ = fmt.Fprintf(w, `{"id":"66666666-6666-4666-8666-666666666666","title":"Fixture Track","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}],"releases":[]}`, artistMBID)
		case "/ws/2/release/" + releaseMBID:
			count, extra := 1, ""
			if partial {
				count = 2
				extra = fmt.Sprintf(`,{"id":"77777777-7777-4777-8777-777777777777","number":"2","position":2,"title":"ZZZZ","recording":{"id":"88888888-8888-4888-8888-888888888888","title":"ZZZZ","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}]}}`, artistMBID)
			}
			relations := ""
			if !recheckPhase.Load() {
				relations = `,"relations":[]`
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Fixture Album","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}],"media":[{"position":1,"track-count":%d,"track-offset":0,"tracks":[{"id":"55555555-5555-4555-8555-555555555555","number":"1","position":1,"title":"Fixture Track","recording":{"id":"66666666-6666-4666-8666-666666666666","title":"Fixture Track","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}]}}%s]}]%s}`, releaseMBID, artistMBID, count, artistMBID, extra, relations)
		default:
			t.Errorf("unexpected MusicBrainz request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := fixture.registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	db := fixture.database
	// Local is eligible, but the exact MusicBrainz track title scores higher.
	titles := []string{"Fixture Tracks"}
	if freeWork != uuid.Nil {
		titles = append(titles, "ZZZZ")
	}
	if partial {
		titles = []string{"Fixture Track", "ZZZZ", "Unmatched finale"}
	}
	localEdition := createMatchingLocalEdition(t, ctx, db, "Fixture Album", nil, titles...)
	grouping := persistence.NewIncomingGroupingRepository(db)
	groups := service.NewIncomingGroups(grouping)
	if err := groups.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	providerCache := persistence.NewProviderCacheRepository(db)
	httpClient := *server.Client()
	base := httpClient.Transport
	httpClient.Transport = lookupRetryTransport(func(req *http.Request) (*http.Response, error) {
		if !healthy.Load() && initialOutageRequests.Add(1) < 3 {
			return nil, context.DeadlineExceeded
		}
		return base.RoundTrip(req)
	})
	providerFactory := service.NewProviderFactory(fixture.registry, nil, nil, &httpClient, nil)
	fetch := service.NewProviderFetchService(fixture.registry, providerFactory, providerCache)
	candidates := persistence.NewIncomingMatchCandidateRepository(db)
	fallback := &captureLocalFallbackCommit{IncomingMatchCandidateRepository: candidates}
	var manualReceipt persistence.MatchingLocalPreview
	if scenario == "manual decision before apply" {
		fallback.before = func(ctx context.Context, commit persistence.AutomaticLocalFallbackCommit) {
			manualReceipt = confirmMatchingLocalFromFallbackCommit(t, ctx, candidates, commit)
		}
	}
	inserter := &incomingMatchingReconcileInserterSlot{}
	operations := service.NewOperationsWithRiver(fixture.setup, inserter)
	localCatalog := service.NewMatchingLocalCatalogSnapshotService(localcatalog.Catalog{
		Repository: persistence.NewMatchingLocalCatalogRepository(db),
	})
	reconcile := service.NewIncomingMatchingReconciliation(groups, grouping, fetch, fixture.setup, inserter, fixture.inventory).
		WithLocalFallback(fallback, localCatalog)
	reconcileWorker := NewIncomingMatchingReconcileWorker(fixture.inventory, reconcile)
	evaluator := service.NewMatchingEvaluationService(groups, grouping, providerCache, candidates, fixture.registry)
	matchingWorker := NewMatchingEvaluationWorker(fixture.setup, evaluator, operations).
		WithAcquisition(service.NewMatchingAcquisitionService(fixture.setup, fetch, inserter))
	providerWorker := NewProviderFetchWorker(fetch, operations)
	racingCandidates := &generationRaceRecheckRepository{IncomingMatchCandidateRepository: candidates, db: db, setup: fixture.setup, t: t, destinationRace: mode == localRecheckProviderDestinationRace, expectNewDestination: mode == localRecheckProviderGenerationRace && scenario == "different position"}
	var localRecheck *service.MatchingLocalRecheckService
	if partial || scenario == "without CURRENT" || mode == localRecheckProviderGenerationRace || mode == localRecheckProviderDestinationRace {
		localRecheck = service.NewMatchingLocalRecheckService(racingCandidates, fetch)
	} else {
		localRecheck = service.NewMatchingLocalRecheckService(candidates, fetch)
	}
	platform := tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}
	publicationService := service.NewLibraryPublications(fixture.setup, fixture.registry, inserter, platform)
	publicationAssets := service.NewPublicationAssetPreparer(fixture.setup, inserter,
		service.NewPublicationLyricsResolver(fixture.registry, nil), fixture.registry, platform, nil)
	client, pool, err := PrepareWithWorkers(ctx, fixture.databaseURL, db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, reconcileWorker)
		river.AddWorker(workers, matchingWorker)
		river.AddWorker(workers, &CurrentArtistCalculationWorker{})
		river.AddWorker(workers, NewMatchingApplyWorker(fixture.setup, operations))
		river.AddWorker(workers, providerWorker)
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
		river.AddWorker(workers, NewMatchingLocalRecheckDueWorker(localRecheck))
		river.AddWorker(workers, NewMatchingLocalRecheckFetchWorker(localRecheck))
		river.AddWorker(workers, NewMatchingLocalRecheckSettlementWorker(localRecheck))
		river.AddWorker(workers, &MatchingRecheckMovedFinalizeWorker{})
		river.AddWorker(workers, &PublicationWorker{})
		river.AddWorker(workers, &PublicationAssetWorker{})
		river.AddWorker(workers, &PublicationAutoAlbumWorker{})
		river.AddWorker(workers, NewAutomaticAlbumPositionWorker(publicationService, fixture.setup, groups))
		river.AddWorker(workers, NewAutomaticAlbumFirstLyricsWorker(publicationAssets))
		river.AddWorker(workers, &LibraryArtistPhotoWorker{})
		river.AddWorker(workers, &LibraryEditionArtworkWorker{})
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	inserter.inserter = client
	fetch.WithDurableOperations(fixture.setup, client)
	fixture.setup.SetRiverInserter(client)
	candidates.WithRiverInserter(client).
		WithAutomaticAlbumPublicationScorer(service.ScorePublicationMatchingLayoutCapture)
	fixture.setup.SetPublicationMatchingScorer(service.ScorePublicationMatchingCapture)
	deliverReconciliation := func(eventID uuid.UUID) error {
		t.Helper()
		if err := fixture.inventory.DispatchPendingMatchingReconciliations(ctx, client); err != nil {
			t.Fatal(err)
		}
		event, err := fixture.inventory.GetIncomingMatchingReconciliationEvent(ctx, eventID)
		if err != nil || event == nil || event.RegisteredJobID == nil {
			t.Fatalf("read exact reconciliation delivery: %v", err)
		}
		jobID := *event.RegisteredJobID
		setMatchingRiverJobRunning(t, ctx, db, jobID)
		return reconcileWorker.Work(ctx, &river.Job[persistence.IncomingMatchingReconcileJobArgs]{
			JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1}, Args: persistence.IncomingMatchingReconcileJobArgs{EventID: eventID},
		})
	}
	var eventID uuid.UUID
	if err := db.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='analysis_success' AND source_operation_id=?`,
		analysis.ID).Scan(ctx, &eventID); err != nil {
		t.Fatal(err)
	}
	if cleanupWaiting {
		if err := fixture.settings.Set(ctx, settings.PublicationAutoCompleteAlbumsKey, "false"); err != nil {
			t.Fatal(err)
		}
	} else if scenario == "without CURRENT" || partial {
		// The qualifying Local fallback must observe the setting before it
		// commits its automatic album handoff.
		if err := fixture.settings.Set(ctx, settings.PublicationAutoCompleteAlbumsKey, "true"); err != nil {
			t.Fatal(err)
		}
	}
	if mode == localOnlyFirstPublication || mode == localPreferredFirstPublication {
		if err := fixture.setup.SetCatalogPolicy(ctx, "musicbrainz", 10, mode == localPreferredFirstPublication); err != nil {
			t.Fatal(err)
		}
		if err := fixture.setup.SetCatalogPolicy(ctx, "local", 5, true); err != nil {
			t.Fatal(err)
		}
		var saved string
		var pendingID uuid.UUID
		var pendingGeneration int64
		probe := &interruptedLocalSelection{IncomingMatchCandidateRepository: candidates, stop: errors.New("interrupt before Local ACK")}
		if mode == localOnlyFirstPublication {
			reconcile.WithLocalFallback(probe, localCatalog)
			if err := deliverReconciliation(eventID); !errors.Is(err, probe.stop) || probe.scores != 1 {
				t.Fatalf("first Local delivery: scores=%d err=%v", probe.scores, err)
			}
			probe.stop = nil
			if err := db.NewRaw(`SELECT group_id,requested_generation,local_catalog_result::text
				FROM incoming_matching_generation WHERE reconciled_generation<requested_generation
				AND local_catalog_result->>'generation'=requested_generation::text
				AND catalog_apply_receipt IS NULL`).Scan(ctx, &pendingID, &pendingGeneration, &saved); err != nil {
				t.Fatal(err)
			}
			// A pass over another group moves only the shared revision.
			if _, err := db.ExecContext(ctx, `UPDATE incoming_grouping_state SET revision=revision+1 WHERE singleton`); err != nil {
				t.Fatal(err)
			}
			target, err := candidates.CaptureMatchingLayoutTarget(ctx, pendingID)
			if err != nil {
				t.Fatal(err)
			}
			var changed, invalid, missing, original string
			if err := db.NewRaw(`SELECT jsonb_set(t,'{target,group_revision}','"changed"')::text,
				jsonb_set(t,'{grouping_revision}','-1')::text, (t-'grouping_revision')::text, prior::text
				FROM (SELECT ?::jsonb AS t, ?::jsonb->'layout_target' AS prior) input
				WHERE t->'grouping_revision'<>prior->'grouping_revision'`,
				string(target.Evidence), saved).Scan(ctx, &changed, &invalid, &missing, &original); err != nil {
				t.Fatalf("expected a new grouping revision: %v", err)
			}
			for _, other := range []string{changed, invalid, missing} {
				result, err := candidates.ReadLocalCatalogResult(ctx, pendingID, pendingGeneration, json.RawMessage(other))
				if err != nil || result.Evidence != nil {
					t.Fatalf("changed or invalid Local target reused saved evidence: %v", err)
				}
			}
			resumed, err := candidates.ReadLocalCatalogResult(ctx, pendingID, pendingGeneration, target.Evidence)
			if err != nil || resumed.Evidence == nil || string(resumed.LayoutTarget) != original {
				t.Fatalf("resume Local after unrelated grouping: %v", err)
			}
			// Revoke authority between the cache hit and selection.
			if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision,updated_at)
				VALUES (?,'manual',1,now())`, pendingID); err != nil {
				t.Fatal(err)
			}
			if err := candidates.ResolveCatalogSelection(ctx, pendingID, pendingGeneration); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
				t.Fatalf("manual authority allowed Local selection: %v", err)
			}
			var pending bool
			if err := db.NewRaw(`SELECT reconciled_generation<requested_generation AND catalog_apply_receipt IS NULL
				AND local_catalog_result=?::jsonb AND NOT EXISTS (SELECT FROM track_source)
				FROM incoming_matching_generation WHERE group_id=? AND requested_generation=?`,
				saved, pendingID, pendingGeneration).Scan(ctx, &pending); err != nil || !pending {
				t.Fatalf("lost authority changed Local decision, applied or acknowledged: %v", err)
			}
			// Remove only the synthetic override inserted above to replay the original delivery.
			if _, err := db.ExecContext(ctx, `DELETE FROM incoming_group_matching_authority WHERE group_id=? AND mode='manual' AND revision=1`, pendingID); err != nil {
				t.Fatal(err)
			}
		}
		if err := deliverReconciliation(eventID); err != nil {
			t.Fatal(err)
		}
		var groupID uuid.UUID
		var generation int64
		var admitted bool
		if err := db.NewRaw(`SELECT group_id,requested_generation,
			EXISTS (SELECT 1 FROM matching_provider_dependency)
			FROM incoming_matching_generation WHERE requested_generation=reconciled_generation
			AND catalog_apply_receipt->>'code'='local'`).Scan(ctx, &groupID, &generation, &admitted); err != nil || admitted != (mode == localPreferredFirstPublication) {
			t.Fatalf("first Local publication MB admitted=%v, err=%v", admitted, err)
		}
		if mode == localOnlyFirstPublication {
			var unchanged bool
			if err := db.NewRaw(`SELECT local_catalog_result=?::jsonb FROM incoming_matching_generation
				WHERE group_id=? AND requested_generation=? AND reconciled_generation=requested_generation`,
				saved, pendingID, pendingGeneration).Scan(ctx, &unchanged); err != nil || !unchanged ||
				groupID != pendingID || generation != pendingGeneration || probe.scores != 1 {
				t.Fatalf("Local retry through ACK: unchanged=%t scores=%d err=%v", unchanged, probe.scores, err)
			}
		}
		verifyLocalFirstPublication(t, ctx, fixture, client, groupID, generation)
		if mode == localPreferredFirstPublication {
			var runID, applyID uuid.UUID
			if err := db.NewRaw(`SELECT d.parent_run_id,(g.catalog_apply_receipt->>'operation_id')::uuid
				FROM incoming_matching_generation g JOIN matching_provider_dependency d ON d.parent_run_id=g.current_run_id
				JOIN operation o ON o.id=d.request_id
				WHERE g.group_id=? AND o.kind='provider_artist_search' AND d.terminal_outcome IS NULL`,
				groupID).Scan(ctx, &runID, &applyID); err != nil {
				t.Fatalf("read pending MusicBrainz search after Local apply: %v", err)
			}
			if _, err := fixture.setup.ReadCurrentArtistCalculationStart(ctx, uuid.New(), groupID, nil); !errors.Is(err, persistence.ErrIncomingMatchingTargetInactive) {
				t.Fatalf("another run must not recover the Local winner's inputs: %v", err)
			}
			healthy.Store(true)
			deliverLateMusicBrainzEvaluation(t, ctx, db, client, runID, providerWorker, matchingWorker,
				NewCurrentArtistCalculationWorker(fixture.setup, client, operations))
			var preserved bool
			if err := db.NewRaw(`SELECT EXISTS (SELECT FROM incoming_match_evaluation e
				JOIN incoming_matching_generation g ON g.group_id=e.group_id
				WHERE e.group_id=? AND e.target_run_id=? AND e.result_kind=?
				AND e.current_artist_input->'release_ids'=jsonb_build_array(?::text)
				AND e.evaluation_evidence#>>'{evaluation_decision,outcome}'='unique'
				AND e.evaluation_evidence#>>'{evaluation_decision,selected_release,provider_release_key}'=?
				AND jsonb_array_length(e.evaluation_evidence#>'{evaluation_decision,assignments}')=1
				AND g.current_run_id=e.target_run_id
				AND g.local_catalog_result->>'generation'=g.requested_generation::text
				AND g.local_catalog_result#>>'{evidence,evaluation_decision,selected_release,provider_release_id}'=?
				AND g.requested_generation=? AND g.reconciled_generation=g.requested_generation
				AND g.catalog_apply_receipt->>'code'='local' AND g.catalog_apply_receipt->>'operation_id'=?)
				AND NOT EXISTS (SELECT FROM matching_apply_request WHERE parent_run_id=?)
				AND (SELECT count(*)=1 AND bool_and(apply_operation_id=?) FROM publication_automatic_album)`,
				groupID, runID, persistence.MatchingArtistCurrentResultKind, releaseMBID, releaseMBID, localEdition.ID.String(), generation, applyID.String(),
				runID, applyID).Scan(ctx, &preserved); err != nil || !preserved {
				t.Fatalf("late MusicBrainz run %s must save its evaluation and preserve the sole Local grant: %v", runID, err)
			}
		}
		return
	}
	if err := deliverReconciliation(eventID); err != nil {
		t.Fatal(err)
	}
	var parentID, childID uuid.UUID
	var childJob int64
	if err := db.NewRaw(`SELECT d.parent_run_id,d.request_id,o.river_job_id FROM matching_provider_dependency d
		JOIN operation o ON o.id=d.request_id WHERE o.kind='provider_artist_search'`).Scan(ctx, &parentID, &childID, &childJob); err != nil {
		t.Fatal(err)
	}
	setMatchingRiverJobRunning(t, ctx, db, childJob)
	providerDelivery := &river.Job[service.ProviderFetchOperationArgs]{
		JobRow: &rivertype.JobRow{ID: childJob, Attempt: 1, MaxAttempts: 1}, Args: service.ProviderFetchOperationArgs{OperationID: childID},
	}
	var initialWakes int
	if err := db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, parentID).Scan(ctx, &initialWakes); err != nil {
		t.Fatal(err)
	}
	for dispatch := 1; dispatch <= 3; dispatch++ {
		err := runProviderDelivery(t, ctx, db, client, providerWorker, providerDelivery)
		if got := initialOutageRequests.Load(); got != int64(dispatch) {
			t.Fatalf("provider delivery %d made %d cumulative outage requests; want %d", dispatch, got, dispatch)
		}
		var saved struct {
			Attempts  int
			State     string
			Pending   bool
			Released  bool
			Scheduled bool
			Wakes     int
		}
		if readErr := db.NewRaw(`SELECT o.mandatory_artist_search_attempts AS attempts, o.state,
			d.terminal_outcome IS NULL AS pending, o.provider_delivery_claimed_at IS NULL AS released,
			o.mandatory_artist_search_retry_at IS NOT NULL AS scheduled,
			(SELECT count(*) FROM matching_delivery WHERE run_id=d.parent_run_id) AS wakes
			FROM operation o JOIN matching_provider_dependency d ON d.request_id=o.id
			WHERE o.id=? AND d.parent_run_id=?`, childID, parentID).Scan(ctx, &saved); readErr != nil {
			t.Fatal(readErr)
		}
		if dispatch == 3 {
			if err != nil || saved.Attempts != dispatch || saved.Pending || saved.Wakes != initialWakes+1 {
				t.Fatalf("exhausted artist search did not settle and wake matching once: state=%+v err=%v", saved, err)
			}
			break
		}
		if !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || saved.Attempts != dispatch || saved.State != "running" ||
			!saved.Pending || !saved.Released || !saved.Scheduled || saved.Wakes != initialWakes {
			t.Fatalf("artist search retry %d settled or woke matching: state=%+v err=%v", dispatch, saved, err)
		}
		var successor int64
		if err := db.NewRaw(`SELECT river_job_id FROM operation WHERE id=? AND river_job_id<>?`, childID, providerDelivery.ID).Scan(ctx, &successor); err != nil {
			t.Fatal(err)
		}
		makeProviderDeliveryDue(t, ctx, db, successor)
		providerDelivery.JobRow = &rivertype.JobRow{ID: successor, MaxAttempts: 1}
		if _, err := db.ExecContext(ctx, `UPDATE operation SET mandatory_artist_search_retry_at=clock_timestamp()-interval '1 second' WHERE id=?`, childID); err != nil {
			t.Fatal(err)
		}
	}
	child, err := fixture.setup.GetOperation(ctx, childID)
	if err != nil || child.State != "failed" || child.Stage != persistence.MusicBrainzUnavailableStage {
		t.Fatalf("provider did not settle a terminal outage: operation=%+v err=%v", child, err)
	}
	var matchingJob int64
	if err := db.NewRaw(`SELECT river_job_id FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL
		ORDER BY river_job_id DESC LIMIT 1`, parentID).Scan(ctx, &matchingJob); err != nil {
		t.Fatal(err)
	}
	if matchingJob < 1 {
		t.Fatalf("outage did not wake matching run %s (job %d)", parentID, matchingJob)
	}
	setMatchingRiverJobRunning(t, ctx, db, matchingJob)
	if err := matchingWorker.Work(ctx, &river.Job[service.MatchingEvaluationOperationArgs]{
		JobRow: &rivertype.JobRow{ID: matchingJob, Attempt: 1}, Args: service.MatchingEvaluationOperationArgs{OperationID: parentID},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &eventID); err != nil {
		t.Fatalf("find terminal outage wake: %v", err)
	}
	deliveryErr := deliverReconciliation(eventID)
	if scenario == "manual decision before apply" {
		verifyManualLocalDecisionBeforeFallbackApply(t, ctx, fixture, fallback, manualReceipt, deliveryErr)
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("manual decision before the automatic Local fallback modified the original file: %v", err)
		}
		return
	}
	if deliveryErr != nil {
		t.Fatal(deliveryErr)
	}
	var recheckID, associationID, position, localApplyID, localReleaseID, providerTrackID uuid.UUID
	if err := db.NewRaw(`SELECT r.id,(src->>'track_source_id')::uuid,
		(src->>'release_track_id')::uuid,r.local_apply_operation_id,
		(r.incumbent_snapshot->>'local_release_id')::uuid,
		(src->>'provider_track_id')::uuid FROM matching_local_recheck r
		JOIN matching_local_recheck_source s ON s.recheck_id=r.id
		CROSS JOIN jsonb_array_elements(r.incumbent_snapshot->'sources') src
		WHERE src->>'work_id'=s.work_id::text AND s.work_id=? AND s.source_location_id=? AND r.state='waiting'`,
		fixture.work.ID, fixture.track.ID).Scan(ctx, &recheckID, &associationID, &position, &localApplyID, &localReleaseID, &providerTrackID); err != nil {
		t.Fatalf("read applied Local fallback and exact source veto: %v", err)
	}
	if afterFallback != nil {
		afterFallback(ctx, fixture, providerCache, recheckID)
		return
	}
	var automaticAlbumWakeID int64
	var localDelivery, thirdPosition, firstPosition uuid.UUID
	var firstAlbum *persistence.PublicationAutoAlbumRequest
	var localSource persistence.FirstPublicationSource
	if partial {
		localDelivery = scheduledAutomaticAlbumDelivery(t, ctx, db, localApplyID)
		if album, err := fixture.setup.ReadPublicationAutoAlbumDelivery(ctx, localApplyID, localDelivery); err != nil || album == nil || len(album.Scope) != 3 {
			t.Fatalf("missing original three-position Local grant: %+v, %v", album, err)
		}
		var secondPosition, secondAssociation uuid.UUID
		second := fixture
		second.work.ID = secondWork
		if err := db.NewRaw(`SELECT (s->>'release_track_id')::uuid,(s->>'track_source_id')::uuid,(s->>'source_location_id')::uuid
			FROM matching_local_recheck r CROSS JOIN jsonb_array_elements(r.incumbent_snapshot->'sources') s
			WHERE r.id=? AND s->>'work_id'=?`, recheckID, secondWork.String()).Scan(ctx, &secondPosition, &secondAssociation, &second.track.ID); err != nil {
			t.Fatal(err)
		}
		if err := db.NewRaw(`SELECT (s->>'release_track_id')::uuid FROM matching_local_recheck r
			CROSS JOIN jsonb_array_elements(r.incumbent_snapshot->'sources') s
			WHERE r.id=? AND s->>'work_id'=? AND jsonb_array_length(r.incumbent_snapshot->'sources')=3`, recheckID, thirdWork.String()).Scan(ctx, &thirdPosition); err != nil {
			t.Fatal(err)
		}
		racingCandidates.unpublished = thirdPosition
		prepareMatchingPublicationAdmissionFixture(t, ctx, second)
		if err := fixture.settings.Set(ctx, settings.PublicationPathTemplateKey, "{TRACK_NAME}.{EXT}"); err != nil {
			t.Fatal(err)
		}
		native, _ := seedLocalRecheckCurrent(t, ctx, second, secondPosition)
		if err := os.Rename(native, filepath.Join(filepath.Dir(native), "second.flac")); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `WITH moved AS (
			UPDATE track_publication SET relative_path='second.flac' WHERE position_id=? RETURNING position_id)
			UPDATE publication_namespace_claim SET relative_path='second.flac',canonical_key='second.flac',
				key_digest=sha256(convert_to('second.flac','UTF8')) WHERE owner_position_id IN (SELECT position_id FROM moved)`, secondPosition); err != nil {
			t.Fatal(err)
		}
		grantMatchingMovePredecessorSource(t, ctx, second, secondAssociation, secondPosition)
	} else if scenario == "without CURRENT" {
		// The temporary Local assignment is the automatic-album owner.
		delivery := scheduledAutomaticAlbumDelivery(t, ctx, db, localApplyID)
		localDelivery = delivery
		album, err := fixture.setup.ReadPublicationAutoAlbumDelivery(ctx, localApplyID, delivery)
		if err != nil || album == nil {
			t.Fatalf("Local apply did not store a readable automatic album request: %+v, %v", album, err)
		}
		var epoch uuid.UUID
		if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
			t.Fatal(err)
		}
		wantPositions := 1
		if secondWork != uuid.Nil {
			wantPositions++
		}
		if album.ApplyOperationID != localApplyID || album.ReleaseID != localReleaseID || album.OutputEpoch != epoch ||
			len(album.Scope) != wantPositions || !slices.Equal(album.PositionWorkIDs(position), []uuid.UUID{fixture.work.ID}) {
			t.Fatalf("unexpected Local grant for apply %s release %s epoch %s: %+v", localApplyID, localReleaseID, epoch, album)
		}
		firstAlbum, firstPosition = album, position
		for _, item := range album.Scope {
			if item.PositionID == position {
				if item.ProviderTrackID != providerTrackID {
					t.Fatalf("Local track = %s, want %s", item.ProviderTrackID, providerTrackID)
				}
			} else if !slices.Equal(item.WorkIDs, []uuid.UUID{secondWork}) {
				t.Fatalf("missing second Local assignment %s: %+v", secondWork, item)
			} else {
				// Admit the position the recovered catalog will leave for review.
				firstPosition = item.PositionID
			}
		}
		snapshot, err := fixture.setup.ReadLibraryFirstPublicationContext(ctx, localReleaseID, position)
		if err != nil || snapshot == nil || len(snapshot.Sources) != 1 {
			t.Fatalf("read live Local album source: %+v, %v", snapshot, err)
		}
		if err := fixture.setup.VerifyAutomaticAlbumPrerequisites(ctx, *album, position, snapshot.Sources[0].Selection); err != nil {
			t.Fatalf("read-only Local album preflight rejected the live grant: %v", err)
		}
		localSource = snapshot.Sources[0]
		if _, err := db.NewRaw(`UPDATE publication_automatic_album SET local_layout=jsonb_set(local_layout,'{sources}','[null]'::jsonb)
			WHERE apply_operation_id=?`, localApplyID).Exec(ctx); err == nil || !strings.Contains(err.Error(), "publication_automatic_album_local_layout_check") {
			t.Fatalf("malformed Local album evidence was not rejected by its constraint: %v", err)
		}
		var albumRows, albumWakes int
		if err := db.NewRaw(`SELECT count(*) FROM publication_automatic_album WHERE apply_operation_id=?`, localApplyID).
			Scan(ctx, &albumRows); err != nil || albumRows != 1 {
			t.Fatalf("Local automatic album rows=%d err=%v; want exactly one", albumRows, err)
		}
		if err := db.NewRaw(`SELECT count(*),COALESCE(min(id),0) FROM river_job
			WHERE kind='publication_auto_album_v1' AND queue=? AND (args->>'apply_operation_id')::uuid=?`,
			persistence.PublicationAutoAlbumQueue, localApplyID).Scan(ctx, &albumWakes, &automaticAlbumWakeID); err != nil || albumWakes != 1 {
			t.Fatalf("Local automatic album wakes=%d err=%v; want exactly one", albumWakes, err)
		}
		var attributedJob int64
		if err := db.NewRaw(`SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, localApplyID).
			Scan(ctx, &attributedJob); err != nil || attributedJob != automaticAlbumWakeID {
			t.Fatalf("Local album request must record its actual River job: id=%d err=%v; want %d",
				attributedJob, err, automaticAlbumWakeID)
		}
		replay, err := candidates.ApplyAutomaticLocalFallback(ctx, fallback.commit)
		if err != nil || !replay.Replayed || replay.Applied || replay.RecheckID != recheckID {
			t.Fatalf("exact outage replay did not reuse its committed result: %+v, %v", replay, err)
		}
		if freeWork != uuid.Nil {
			activity, err := persistence.ReadIncomingMembershipActivity(ctx, db, fallback.commit.GroupID)
			if err != nil || !activity.ReviewOnly || len(activity.ActiveReady) != 1 ||
				len(activity.ActiveLocations) != 1 || activity.ActiveLocations[0].WorkID != freeWork {
				t.Fatalf("Local replay did not preserve the free file for review: %+v, %v", activity, err)
			}
			input, err := candidates.ReadMatchingLocalSuggestionInput(ctx, fallback.commit.GroupID, localEdition.ID)
			if err != nil || len(input.Captures) != 1 || input.Captures[0].WorkID != freeWork || input.Release.ID != localEdition.ID {
				t.Fatalf("manual Local suggestions must see only the free file in the selected release: %v", err)
			}
			if _, err := candidates.ReadMatchingLocalSuggestionInput(ctx, fallback.commit.GroupID, localReleaseID); !errors.Is(err, persistence.ErrMatchingLocalConflict) {
				t.Fatalf("library release accepted as a Local catalog edition: %v", err)
			}
			var assignedOnly bool
			if err := db.NewRaw(`SELECT jsonb_array_length(r.incumbent_snapshot->'sources')=2
				AND jsonb_array_length(album.local_layout->'sources')=2
				AND (SELECT count(*) FROM matching_local_recheck_source WHERE recheck_id=r.id)=2
				AND (SELECT count(DISTINCT h.work_id)=2 FROM matching_local_recheck_source h
					JOIN LATERAL jsonb_array_elements(r.incumbent_snapshot->'sources') s ON s->>'work_id'=h.work_id::text
					JOIN LATERAL jsonb_array_elements(album.local_layout->'sources') a ON a->>'work_id'=h.work_id::text
					WHERE h.recheck_id=r.id AND h.work_id IN (?,?))
				FROM matching_local_recheck r JOIN publication_automatic_album album ON album.apply_operation_id=r.local_apply_operation_id
				WHERE r.id=?`, fixture.work.ID, secondWork, recheckID).Scan(ctx, &assignedOnly); err != nil || !assignedOnly {
				t.Fatalf("Local replay must retain only the assigned work in the snapshot, hold and album: %v", err)
			}
		}
		replayedAlbum, err := fixture.setup.ReadPublicationAutoAlbumDelivery(ctx, localApplyID, delivery)
		if err != nil || !reflect.DeepEqual(replayedAlbum, album) {
			t.Fatalf("exact outage replay changed its automatic album request: %+v, %v", replayedAlbum, err)
		}
		var replayedAlbumRows, replayedAlbumWakes int
		var replayedAlbumWakeID int64
		if err := db.NewRaw(`SELECT count(*) FROM publication_automatic_album WHERE apply_operation_id=?`, localApplyID).
			Scan(ctx, &replayedAlbumRows); err != nil || replayedAlbumRows != 1 {
			t.Fatalf("exact outage replay regenerated automatic album rows: %d, %v", replayedAlbumRows, err)
		}
		if err := db.NewRaw(`SELECT count(*),COALESCE(min(id),0) FROM river_job
			WHERE kind='publication_auto_album_v1' AND queue=? AND (args->>'apply_operation_id')::uuid=?`,
			persistence.PublicationAutoAlbumQueue, localApplyID).Scan(ctx, &replayedAlbumWakes, &replayedAlbumWakeID); err != nil ||
			replayedAlbumWakes != 1 || replayedAlbumWakeID != automaticAlbumWakeID {
			t.Fatalf("exact outage replay regenerated automatic album wakes: count=%d id=%d err=%v; want %d",
				replayedAlbumWakes, replayedAlbumWakeID, err, automaticAlbumWakeID)
		}
		var associations int
		if err := db.NewRaw(`SELECT count(*) FROM track_source
			WHERE media_variant_id=(SELECT media_variant_id FROM track_source WHERE id=?)`, associationID).
			Scan(ctx, &associations); err != nil || associations != 1 {
			t.Fatalf("exact outage replay changed source associations: count=%d, err=%v", associations, err)
		}
		// Redelivery retains the single-position fixture for the admission probes.
		if mode == localRecheckProviderRedelivery {
			verifyLocalAlbumCanAdmitDuringOutage(t, ctx, fixture, client, automaticAlbumWakeID, *album, artistMBID)
		}
	} else {
		// The same Local apply with the setting off must leave no grant.
		var albumRows, attributedRows int
		if err := db.NewRaw(`SELECT
			(SELECT count(*) FROM publication_automatic_album WHERE apply_operation_id=?),
			(SELECT count(*) FROM scan_pipeline_album WHERE apply_operation_id=?)`, localApplyID, localApplyID).
			Scan(ctx, &albumRows, &attributedRows); err != nil || albumRows != 0 || attributedRows != 0 {
			t.Fatalf("disabled automatic album setting stored %d requests, %d attributed jobs, err=%v", albumRows, attributedRows, err)
		}
	}
	const cleanedApplySQL = `SELECT NOT EXISTS (SELECT FROM operation WHERE id=?)
		AND EXISTS (SELECT FROM operation_completion_receipt WHERE operation_id=? AND kind='matching_evaluation_v1'
			AND stage='local_fallback_applied' AND created_at=? AND updated_at=? AND finished_at=?)`
	var created, updated, finished, cutoff time.Time
	if cleanupWaiting {
		// Exercise PostgreSQL history cleanup before any album protects the Local apply.
		if err := db.NewRaw(`SELECT created_at,updated_at,finished_at FROM operation WHERE id=? AND state='succeeded'
			AND stage='local_fallback_applied' AND EXISTS (SELECT FROM operation WHERE id=? AND state='succeeded')`,
			localApplyID, analysis.ID).Scan(ctx, &created, &updated, &finished); err != nil || finished.IsZero() {
			t.Fatalf("read Local apply %s completion: %v", localApplyID, err)
		}
		cutoff = finished.Add(time.Microsecond)
		if err := fixture.setup.DeleteSucceededBefore(ctx, cutoff); err != nil {
			t.Fatal(err)
		}
		var held, live, receipted, analysisCleaned bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT FROM matching_local_recheck r
			JOIN matching_local_recheck_source s ON s.recheck_id=r.id
			WHERE r.id=? AND r.state='waiting' AND r.local_apply_operation_id=? AND s.work_id=? AND s.source_location_id=?),
			EXISTS (SELECT FROM operation WHERE id=?),
			EXISTS (SELECT FROM operation_completion_receipt WHERE operation_id=?),
			NOT EXISTS (SELECT FROM operation WHERE id=?)
				AND EXISTS (SELECT FROM operation_completion_receipt WHERE operation_id=? AND kind='analyze_source')`,
			recheckID, localApplyID, fixture.work.ID, fixture.track.ID, localApplyID, localApplyID, analysis.ID, analysis.ID).
			Scan(ctx, &held, &live, &receipted, &analysisCleaned); err != nil {
			t.Fatal(err)
		}
		if !held || !live || receipted || !analysisCleaned {
			t.Fatalf("Local apply %s after waiting cleanup: held=%t operation=%t receipt=%t analysis cleaned=%t",
				localApplyID, held, live, receipted, analysisCleaned)
		}
		if err := fixture.settings.Set(ctx, settings.PublicationAutoCompleteAlbumsKey, "true"); err != nil {
			t.Fatal(err)
		}
	}
	// Verify admission created the exact scheduled delivery before advancing the
	// fixture's due version, without waiting for the real recheck interval.
	var admittedDue time.Time
	if err := db.NewRaw(`SELECT next_recheck_at FROM matching_local_recheck WHERE id=?`, recheckID).Scan(ctx, &admittedDue); err != nil {
		t.Fatal(err)
	}
	admittedJob := matchingLocalRecheckDueJob(t, ctx, fixture, recheckID)
	if !admittedJob.Args.DueAt.Equal(admittedDue) {
		t.Fatalf("admitted due job=%s, recheck=%s", admittedJob.Args.DueAt, admittedDue)
	}
	var due time.Time
	if err := db.NewRaw(`UPDATE matching_local_recheck SET next_recheck_at=now() WHERE id=? RETURNING next_recheck_at`, recheckID).Scan(ctx, &due); err != nil {
		t.Fatal(err)
	}
	dueArgs, err := json.Marshal(persistence.MatchingLocalRecheckDueArgs{RecheckID: recheckID, DueAt: due})
	if err != nil {
		t.Fatal(err)
	}
	updateResult, err := db.NewRaw(`UPDATE river_job SET args=?::jsonb, scheduled_at=? WHERE id=?`,
		string(dueArgs), due, admittedJob.ID).Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := updateResult.RowsAffected(); err != nil || count != 1 {
		t.Fatalf("advance exact due job: rows=%d err=%v", count, err)
	}
	if cancelWaiting {
		result, err := db.ExecContext(ctx, `UPDATE track_source SET selected=true,decision_method='manual',decision_origin=NULL WHERE id=?`, associationID)
		if err != nil {
			t.Fatal(err)
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			t.Fatalf("manual selection for association %s: rows=%d err=%v", associationID, count, err)
		}
		dispatchMatchingLocalRecheck(t, ctx, fixture, localRecheck, recheckID)
		var retired bool
		if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM matching_local_recheck WHERE id=?)
			AND NOT EXISTS (SELECT FROM matching_local_recheck_source WHERE recheck_id=?)
			AND EXISTS (SELECT FROM operation WHERE id=?)`, recheckID, recheckID, localApplyID).Scan(ctx, &retired); err != nil || !retired {
			t.Fatalf("manual selection did not retire waiting recheck %s: %v", recheckID, err)
		}
		if err := fixture.setup.DeleteSucceededBefore(ctx, cutoff); err != nil {
			t.Fatal(err)
		}
		var cleaned bool
		if err := db.NewRaw(cleanedApplySQL, localApplyID, localApplyID, created, updated, finished).Scan(ctx, &cleaned); err != nil || !cleaned {
			t.Fatalf("expected cleanup and receipt after cancellation for Local apply %s: %v", localApplyID, err)
		}
		var preserved bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT FROM track_source WHERE id=? AND selected=true
			AND decision_method='manual' AND decision_origin IS NULL)`, associationID).Scan(ctx, &preserved); err != nil || !preserved {
			t.Fatalf("cleanup lost manual selection for association %s: %v", associationID, err)
		}
		return
	}
	healthy.Store(true)
	coordinator := publication.NewCoordinator()
	publications := service.NewLibraryPublications(fixture.setup, fixture.registry, client,
		tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}).
		WithPublicationCoordinator(coordinator).WithPublicationCommands(matchingRecheckHashCommands{})
	var outputPath, outputHash string
	if scenario != "without CURRENT" && !cleanupWaiting {
		outputPath, outputHash = seedLocalRecheckCurrent(t, ctx, fixture, position)
		racingCandidates.position = position
		switch scenario {
		case "same position":
			if _, err := fetch.LookupRelease(ctx, releaseMBID); err != nil {
				t.Fatal(err)
			}
			bindRecheckPositionToMusicBrainz(t, ctx, db, position, releaseMBID)
		case "different position", "partial recovery":
			grantMatchingMovePredecessorSource(t, ctx, fixture, associationID, position)
		}
	}
	runner := localRecheck.WithPublicationAdmission(publications, client)
	if restartMove {
		runner.WithPublicationAdmission(matchingMoveAdmissionProbe{LibraryPublications: publications, fixture: fixture}, client)
	}
	var returnFirst func(time.Time)
	admitFirst := func() {
		returnFirst = admitLocalFirstForRecheck(t, ctx, fixture, runner, publications, coordinator, client, *firstAlbum, firstPosition, recheckID)
	}
	if freeWork != uuid.Nil {
		racingCandidates.beforeFirst = admitFirst
	} else if firstAlbum != nil {
		admitFirst()
	}
	recheckPhase.Store(true)
	switch mode {
	case localRecheckPinnedLocal:
		if err := fixture.setup.SetMetadataEdition(ctx, localReleaseID, position, localEdition.ID); err != nil {
			t.Fatal(err)
		}
		// Compare identities, allowing the recheck to refresh provider evidence.
		const pinnedState = `SELECT to_jsonb(p)::text,
			jsonb_agg(jsonb_build_array(c.code,b.provider_release_id,t.provider_track_id,r.provider_recording_id)
				ORDER BY c.code)::text
			FROM track_publication p JOIN release_track rt ON rt.id=p.position_id
			JOIN track_source s ON s.track_id=rt.track_id AND s.id=?
			JOIN metadata_edition e ON e.release_id=rt.release_id AND e.position_id=rt.id AND e.pinned AND e.provider_release_id=?
			JOIN provider_local_release b ON b.local_release_id=rt.release_id
			JOIN provider c ON c.id=b.provider_id AND c.code IN ('local','musicbrainz')
			JOIN provider_local_track t ON t.provider_id=c.id AND t.local_track_id=rt.track_id AND t.binding_release_id=b.provider_release_id
			JOIN provider_local_recording r ON r.provider_id=c.id AND r.local_recording_id=rt.recording_id
			WHERE p.position_id=? GROUP BY p.position_id HAVING count(DISTINCT c.code)=2`
		var current, bindings string
		if err := db.NewRaw(pinnedState, associationID, localEdition.ID, position).Scan(ctx, &current, &bindings); err != nil {
			t.Fatalf("read pinned CURRENT and both bindings: %v", err)
		}
		file, err := os.ReadFile(outputPath)
		if err != nil {
			t.Fatal(err)
		}
		driveMatchingLocalRecheckHandoff(t, ctx, fixture, runner, recheckID)
		var gotCurrent, gotBindings string
		if err := db.NewRaw(pinnedState, associationID, localEdition.ID, position).Scan(ctx, &gotCurrent, &gotBindings); err != nil || current != gotCurrent || bindings != gotBindings {
			t.Fatalf("pinned recheck changed CURRENT or bindings: %v, before=%s %s after=%s %s", err, current, bindings, gotCurrent, gotBindings)
		}
		if got, err := os.ReadFile(outputPath); err != nil || !bytes.Equal(file, got) {
			t.Fatalf("pinned recheck changed CURRENT file: %v", err)
		}
		var settled bool
		if err := db.NewRaw(`SELECT NOT EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)
			AND NOT EXISTS(SELECT 1 FROM matching_local_recheck_source WHERE work_id=?)
			AND NOT EXISTS(SELECT 1 FROM track_publication_attempt WHERE position_id=?)`,
			recheckID, fixture.work.ID, position).Scan(ctx, &settled); err != nil || !settled {
			t.Fatalf("pinned recheck did not finish without publication: settled=%t err=%v", settled, err)
		}
		verifyPinnedMetadataMove(t, ctx, fixture, publications, coordinator, localReleaseID, position, releaseMBID, outputPath, current, file)
	case localRecheckProviderGenerationRace, localRecheckProviderDestinationRace:
		driveMatchingLocalRecheckHandoff(t, ctx, fixture, runner, recheckID)
		if !racingCandidates.called || !errors.Is(racingCandidates.applyErr, persistence.ErrPublicationAdmissionConflict) {
			t.Fatalf("stale reconciliation plan: called=%v err=%v", racingCandidates.called, racingCandidates.applyErr)
		}
		if racingCandidates.before != racingCandidates.after {
			t.Fatalf("stale apply changed durable publication or matching state:\nbefore %s\nafter  %s", racingCandidates.before, racingCandidates.after)
		}
		retryMatchingLocalRecheck(t, ctx, fixture, runner, recheckID)
		if !racingCandidates.retried || racingCandidates.retryErr != nil {
			t.Fatalf("fresh reconciliation plan: retried=%v err=%v", racingCandidates.retried, racingCandidates.retryErr)
		}
	case localRecheckProviderBlocked:
		driveBlockedMatchingLocalRecheckHandoff(t, ctx, fixture, runner, recheckID, recheckEntered, recheckRelease, nil)
	case localRecheckProviderRetarget, localRecheckProviderRetargetCapture:
		var due time.Time
		if err := fixture.database.NewRaw(`SELECT next_recheck_at FROM matching_local_recheck WHERE id=?`, recheckID).Scan(ctx, &due); err != nil {
			t.Fatal(err)
		}
		driveBlockedMatchingLocalRecheckHandoff(t, ctx, fixture, runner, recheckID, recheckEntered, recheckRelease, func() {
			if mode == localRecheckProviderRetargetCapture {
				if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result
					SET observed_tags=observed_tags || '{"ALBUM":["Refreshed album tag"]}'::jsonb
					WHERE id=(SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id=? AND step='metadata')`,
					fixture.work.ID); err != nil {
					t.Errorf("change captured tag during provider retrieval: %v", err)
				}
				return
			}
			if err := fixture.settings.Set(ctx, settings.MatchingPairThresholdKey, "0.123"); err != nil {
				t.Errorf("change matching threshold during provider retrieval: %v", err)
			}
		})
		verifyMatchingLocalRecheckWitnessStale(t, ctx, fixture, recheckID, due)
		if mode == localRecheckProviderRetargetCapture {
			target, err := persistence.NewIncomingMatchCandidateRepository(db).ReadExactDueMatchingLocalRecheck(ctx, recheckID, due)
			if err != nil || target == nil || len(target.Captures) != 1 ||
				!bytes.Contains(target.Captures[0].Tags, []byte("Refreshed album tag")) {
				t.Fatalf("recheck did not reread analysis for the exact held file: %+v, %v", target, err)
			}
		}
		return
	case localRecheckProviderRedelivery:
		verifyMatchingLocalRecheckHandoffRedelivery(t, ctx, fixture, runner, publications, client, recheckID, server.Config.Handler)
	default:
		driveMatchingLocalRecheckHandoff(t, ctx, fixture, runner, recheckID)
	}
	if mode == localRecheckProviderHealthy && recordingLookups.Load() != 1 {
		t.Fatalf("cold recheck fetched the first Recording %d times, want one", recordingLookups.Load())
	}
	if returnFirst != nil {
		returnFirst(due)
		if len(racingCandidates.firstHandoffs) != 1 || !errors.Is(racingCandidates.applyErr, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("expected one blocked MusicBrainz decision across settlement replay: %v, %v", racingCandidates.firstHandoffs, racingCandidates.applyErr)
		}
		if secondWork != uuid.Nil {
			if err := fixture.settings.Set(ctx, settings.PublicationAutoCompleteAlbumsKey, "true"); err != nil {
				t.Fatal(err)
			}
		}
		retryMatchingLocalRecheck(t, ctx, fixture, runner, recheckID)
		handoffs := racingCandidates.firstHandoffs
		if len(handoffs) != 2 || handoffs[0] == handoffs[1] {
			t.Fatalf("expected a fresh MusicBrainz decision after FIRST returned: %v", handoffs)
		}
	}
	if partial && (recordingBrowses.Load() != 1 || secondRecordingLookups.Load() != 1) {
		t.Fatalf("two CURRENT recordings: browses=%d second lookups=%d, want one each", recordingBrowses.Load(), secondRecordingLookups.Load())
	}
	if scenario == "same position" && mode == localRecheckProviderHealthy {
		response, err := fetch.CachedResponse(ctx, "release-lookup:"+releaseMBID)
		if err != nil || response == nil || !bytes.Contains(response.Payload, []byte(`"relations"`)) {
			t.Fatalf("equal lookup must retain accepted relations: response=%+v err=%v", response, err)
		}
	}
	if failureDelay > 0 {
		verifyMatchingLocalRecheckPostponed(t, ctx, fixture, recheckID, failureDelay)
		return
	}
	switch scenario {
	case "same position":
		switch mode {
		case localRecheckPinnedLocal:
			// Already verified the no-op above.
		case localRecheckProviderMissingReceipt, localRecheckProviderManualChange, localRecheckPinAfterAdmission:
			verifyMatchingRecheckPublicationLostAuthority(t, ctx, fixture, recheckID, position, outputPath, mode, localReleaseID, localEdition.ID)
		default:
			generation := verifyMatchingRecheckSamePositionPublication(t, ctx, fixture, coordinator,
				recheckID, associationID, position, outputPath, outputHash, mode == localRecheckProviderBindingChange)
			if mode == localRecheckProviderHealthy {
				prepared, err := publications.PrepareMatchingRecheckPublication(ctx, localReleaseID, position, generation)
				if err != nil || prepared == nil || prepared.NoOp == nil || prepared.Admission != nil {
					t.Fatalf("unchanged CURRENT did not yield a no-op proof: %+v, %v", prepared, err)
				}
				if err := os.Truncate(outputPath, 1); err != nil {
					t.Fatal(err)
				}
				prepared, err = publications.PrepareMatchingRecheckPublication(ctx, localReleaseID, position, generation)
				if !errors.Is(err, persistence.ErrPublicationAdmissionConflict) || prepared != nil {
					t.Fatalf("damaged CURRENT yielded preparation=%+v, err=%v", prepared, err)
				}
			}
		}
	case "partial recovery":
		var transitioned bool
		if err := db.NewRaw(`SELECT (SELECT count(*) FROM matching_local_recheck_publication WHERE recheck_id=?)=2
			AND (SELECT count(*) FROM matching_local_recheck_source WHERE recheck_id=?)=3
			AND NOT EXISTS (SELECT FROM publication_automatic_album WHERE apply_operation_id=?)
			AND NOT EXISTS (SELECT FROM track_publication_attempt WHERE position_id=?)
			AND EXISTS (SELECT FROM release_track r JOIN provider_local_track b ON b.local_track_id=r.track_id
				JOIN provider p ON p.id=b.provider_id AND p.code='local'
				WHERE r.id=? AND NOT EXISTS (SELECT FROM track_source WHERE track_id=r.track_id))`,
			recheckID, recheckID, localApplyID, thirdPosition, thirdPosition).Scan(ctx, &transitioned); err != nil || !transitioned {
			t.Fatalf("partial recovery lost a CURRENT, source hold or Local binding, or left stale work: %v", err)
		}
		activity, err := persistence.ReadIncomingMembershipActivity(ctx, db, fallback.commit.GroupID)
		if err != nil || !activity.ReviewOnly || len(activity.ActiveLocations) != 1 || activity.ActiveLocations[0].WorkID != thirdWork {
			t.Fatalf("unassigned third source is not available for review: %+v, %v", activity, err)
		}
		if data, err := os.ReadFile(filepath.Join(fixture.source, "album", "third.flac")); err != nil || string(data) != "bonus audio 3" {
			t.Fatalf("third original changed: %q, %v", data, err)
		}
	case "different position":
		verifyMatchingMoveAdmission(t, ctx, fixture, client, recheckID, position, outputHash, samePath)
		if restartMove {
			verifyMatchingMoveRestart(t, ctx, fixture, client, recheckID, position, outputPath, outputHash, samePath)
		}
	}
	if scenario == "without CURRENT" {
		old, err := fixture.setup.ReadPublicationAutoAlbumDelivery(ctx, localApplyID, localDelivery)
		if mode == localRecheckProviderRedelivery {
			if old != nil || err != nil {
				t.Fatalf("removed Local grant = %+v, %v", old, err)
			}
		} else if old != nil || !errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale) {
			t.Fatalf("replaced Local delivery = %+v, %v", old, err)
		}
	}
	if scenario == "without CURRENT" && mode == localRecheckProviderRedelivery {
		var disabled bool
		if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM publication_automatic_album WHERE apply_operation_id=?)
			AND NOT EXISTS (SELECT FROM river_job WHERE kind='publication_auto_album_v1'
				AND args->>'apply_operation_id'=? AND args->>'delivery'<>?)`,
			localApplyID, localApplyID.String(), localDelivery.String()).Scan(ctx, &disabled); err != nil || !disabled {
			t.Fatalf("disabled automatic publication kept a grant or scheduled another delivery: %v", err)
		}
	} else if scenario == "without CURRENT" {
		activity, err := persistence.ReadIncomingMembershipActivity(ctx, db, fallback.commit.GroupID)
		if err != nil || !activity.ReviewOnly || len(activity.ActiveReady) != 2 || len(activity.ActiveLocations) != 2 {
			t.Fatalf("expected both unmatched files for review: %+v, %v", activity, err)
		}
		// ReviewOnly alone would also be true if only the original free file were reserved.
		var reserved int
		if err := db.NewRaw(`SELECT count(DISTINCT l.work_id) FROM incoming_group_location_execution l
			JOIN incoming_matching_generation g ON g.group_id=l.group_id AND l.variant_id=ANY(g.review_member_ids)
			WHERE l.group_id=? AND l.work_id IN (?,?)`, fallback.commit.GroupID, secondWork, freeWork).
			Scan(ctx, &reserved); err != nil || reserved != 2 {
			t.Fatalf("reserved review files=%d, want both: %v", reserved, err)
		}
		for _, work := range []uuid.UUID{secondWork, freeWork} {
			if activity.ActiveLocations[0].WorkID != work && activity.ActiveLocations[1].WorkID != work {
				t.Fatalf("missing review work %s: %+v", work, activity)
			}
		}
		var unassigned bool
		if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM track_source s JOIN source_location l ON l.media_variant_id=s.media_variant_id
			JOIN source_analysis_work w ON w.location_id=l.id WHERE w.id IN (?,?))`, secondWork, freeWork).Scan(ctx, &unassigned); err != nil || !unassigned {
			t.Fatalf("review files retained a track assignment: %v", err)
		}
		for name, want := range map[string]string{"bonus.flac": "bonus audio", "third.flac": "bonus audio 3"} {
			if data, err := os.ReadFile(filepath.Join(fixture.source, "album", name)); err != nil || string(data) != want {
				t.Fatalf("review file %s changed: %q, %v", name, data, err)
			}
		}
	}
	if cleanupWaiting {
		if err := fixture.setup.DeleteSucceededBefore(ctx, cutoff); err != nil {
			t.Fatal(err)
		}
		var protected bool
		if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM matching_local_recheck WHERE id=?)
			AND EXISTS (SELECT FROM operation op JOIN publication_automatic_album a ON a.apply_operation_id=op.id
				JOIN scan_pipeline_album p ON p.apply_operation_id=op.id
				JOIN river_job j ON j.id=p.job_id AND j.args->>'apply_operation_id'=op.id::text
				AND j.args->>'delivery'=a.album_delivery::text
				WHERE op.id=? AND p.completed_at IS NULL AND NOT p.failed)
			AND NOT EXISTS (SELECT FROM operation_completion_receipt WHERE operation_id=?)`,
			recheckID, localApplyID, localApplyID).Scan(ctx, &protected); err != nil || !protected {
			t.Fatalf("open recovered album lost Local apply %s after recheck settlement: %v", localApplyID, err)
		}
	}
	var recoveredDelivery uuid.UUID
	if cleanupWaiting || (scenario == "without CURRENT" && mode != localRecheckProviderRedelivery) {
		delivery := scheduledAutomaticAlbumDelivery(t, ctx, db, localApplyID)
		recoveredDelivery = delivery
		album, err := fixture.setup.ReadPublicationAutoAlbumDelivery(ctx, localApplyID, delivery)
		if err != nil || album == nil || album.ApplyOperationID != localApplyID || delivery == localDelivery ||
			len(album.Scope) != 1 || album.ConfirmationID != uuid.Nil ||
			album.Scope[0].ProviderEdition == nil || album.Scope[0].ProviderTrackID == providerTrackID ||
			!slices.Equal(album.Scope[0].WorkIDs, []uuid.UUID{fixture.work.ID}) {
			t.Fatalf("recovered MusicBrainz grant = %+v, %v", album, err)
		}
		pos := album.Scope[0].PositionID
		first, err := fixture.setup.ReadLibraryFirstPublicationContext(ctx, album.ReleaseID, pos)
		if err != nil || first == nil || first.MetadataEdition != "musicbrainz" || len(first.Sources) != 1 {
			t.Fatalf("recovered first publication = %+v, %v", first, err)
		}
		if err := fixture.setup.VerifyAutomaticAlbumPrerequisites(ctx, *album, pos, first.Sources[0].Selection); err != nil {
			t.Fatalf("MusicBrainz first admission rejected the transferred source: %v", err)
		}
		if persistence.LocalFirstSelectionCandidateForTest(album, pos, first.Sources[0]) {
			t.Fatal("recovered MusicBrainz grant claimed Local selection ownership")
		}
		wantTotal := 1
		if scenario == "without CURRENT" {
			wantTotal = 2
			// Isolate ProviderEdition from the changed position and association after recovery.
			if !persistence.LocalFirstSelectionCandidateForTest(firstAlbum, position, localSource) {
				t.Fatal("original Local grant is not a selection candidate")
			}
			withEdition := *firstAlbum
			withEdition.Scope = slices.Clone(firstAlbum.Scope)
			for i := range withEdition.Scope {
				if withEdition.Scope[i].PositionID == position {
					withEdition.Scope[i].ProviderEdition = album.Scope[0].ProviderEdition
				}
			}
			if persistence.LocalFirstSelectionCandidateForTest(&withEdition, position, localSource) {
				t.Fatal("provider edition did not exclude an otherwise eligible Local source")
			}
		}
		var wakes, total int
		if err := db.NewRaw(`SELECT count(*) FILTER (WHERE args->>'delivery'=?),count(*) FROM river_job
			WHERE kind='publication_auto_album_v1' AND args->>'apply_operation_id'=?`, delivery.String(), localApplyID.String()).
			Scan(ctx, &wakes, &total); err != nil || wakes != 1 || total != wantTotal {
			t.Fatalf("recovered album wakes=%d, total=%d, %v", wakes, total, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("Local outage/recovery modified the original file: %v", err)
	}
	if scenario != "without CURRENT" && !cleanupWaiting {
		return
	}
	var result struct {
		Local, MusicBrainz, Recheck, Veto, Attempt, Published bool
	}
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_source WHERE id=?) AS local,
		EXISTS(SELECT 1 FROM track_source s
			JOIN provider_local_track binding ON binding.local_track_id=s.track_id
			JOIN provider p ON p.id=binding.provider_id AND p.code='musicbrainz'
			JOIN source_location location ON location.media_variant_id=s.media_variant_id
			WHERE s.decision_method='automatic' AND location.id=?) AS music_brainz,
		EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?) AS recheck,
		EXISTS(SELECT 1 FROM matching_local_recheck_source WHERE work_id IN (?,?)) AS veto,
		EXISTS(SELECT 1 FROM track_publication_attempt) AS attempt,
		EXISTS(SELECT 1 FROM track_publication) AS published`, associationID, fixture.track.ID, recheckID, fixture.work.ID, secondWork).Scan(ctx, &result); err != nil {
		t.Fatal(err)
	}
	if result.Local || !result.MusicBrainz || result.Recheck || result.Veto || result.Attempt || result.Published {
		t.Fatalf("preferred MusicBrainz did not transfer the assignment after FIRST returned: %+v", result)
	}
	if cleanupWaiting {
		if err := fixture.setup.CompletePublicationAutoAlbumDelivery(ctx, localApplyID, recoveredDelivery, false); err != nil {
			t.Fatal(err)
		}
		var completed bool
		if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM publication_automatic_album WHERE apply_operation_id=?)
			AND EXISTS (SELECT FROM scan_pipeline_album WHERE apply_operation_id=? AND completed_at IS NOT NULL AND NOT failed)`,
			localApplyID, localApplyID).Scan(ctx, &completed); err != nil || !completed {
			t.Fatalf("recovered album did not complete for Local apply %s: %v", localApplyID, err)
		}
		if err := fixture.setup.DeleteSucceededBefore(ctx, cutoff); err != nil {
			t.Fatal(err)
		}
		var cleaned bool
		if err := db.NewRaw(cleanedApplySQL, localApplyID, localApplyID, created, updated, finished).Scan(ctx, &cleaned); err != nil || !cleaned {
			t.Fatalf("expected cleanup and completion receipt for Local apply %s: %v", localApplyID, err)
		}
	}
}

// Exercise the durable handoffs on both sides of a native collision. The
// first install must return the candidate before a new decision can move it.
func verifyPinnedMetadataMove(t *testing.T, ctx context.Context, f analysisDispatchFixture, publications *service.LibraryPublications,
	coordinator *publication.Coordinator, release, position uuid.UUID, mbid, original, current string, before []byte,
) {
	must := func(stage string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("pinned metadata move for position %s: %s: %v", position, stage, err)
		}
	}
	// CURRENT has no MUSICBRAINZ_ALBUMID, even though both bindings exist.
	must("configure publication", f.settings.SetMany(ctx, map[string]string{
		settings.PublicationPathTemplateKey: `{ALBUM_MBID_PART | "local"}.{EXT}`,
		settings.PublicationFormatKey:       "source",
		settings.LRCLIBEnabledKey:           "false",
	}))
	initial, err := (metadata.Reader{}).Read(ctx, original, metadata.ReadRequest{})
	must("read Local metadata", err)
	if len(initial.Tags["MUSICBRAINZ_ALBUMID"]) != 0 || filepath.Base(original) != "local.flac" {
		t.Fatalf("unexpected Local path inputs: %s %v", original, initial.Tags)
	}
	intent := persistence.MetadataSourceIntent{ReleaseID: release, PositionID: position}
	var epoch uuid.UUID
	if err := f.database.NewRaw(`SELECT b.provider_release_id,p.epoch FROM provider_local_release b
		JOIN provider c ON c.id=b.provider_id AND c.code='musicbrainz'
		JOIN release_track r ON r.release_id=b.local_release_id JOIN track_publication p ON p.position_id=r.id
		WHERE b.local_release_id=? AND r.id=?`, release, position).Scan(ctx, &intent.ProviderReleaseID, &epoch); err != nil {
		t.Fatalf("read MusicBrainz binding and CURRENT epoch for release %s position %s: %v", release, position, err)
	}
	f.setup.SetMetadataSourcePlanner(service.PlanMetadataSourcePath)
	// The matching client's worker list does not include obsolete output cleanup.
	client := newMatchingHandoffInserter(t, f.database)
	f.setup.SetRiverInserter(client)
	platform := tools.Platform{GOOS: f.platform.Platform.GOOS, GOARCH: f.platform.Platform.GOARCH}
	preparer := service.NewPublicationAssetPreparer(f.setup, client, service.NewPublicationLyricsResolver(f.registry, matchingRecheckNoLyrics{}),
		f.registry, platform, matchingRecheckHashCommands{})
	bootID := uuid.New()
	executor := service.NewPublicationExecutor(f.setup, f.registry, platform, coordinator, bootID, matchingRecheckHashCommands{}).
		WithPreparedCandidateInserter(client)
	root := filepath.Dir(original)
	base := mbid[:8] + ".flac"
	suffix := mbid[:8] + " [" + position.String()[:8] + "].flac"
	foreign := filepath.Join(root, base)
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(name)
		must("read "+name, err)
		return data
	}
	readReview := func() string {
		t.Helper()
		detail, err := persistence.NewLibraryRepository(f.database).ReadReleaseDetail(ctx, release)
		must("read album review", err)
		review := detail.MatchingReview
		if review == nil || review.Reason != "replacement_blocked" || review.Token == "" ||
			!slices.Equal(review.PositionIDs, []uuid.UUID{position}) {
			t.Fatalf("expected active replacement review for %s: %+v", position, review)
		}
		return review.Token
	}
	openReview := func() {
		t.Helper()
		// Isolate the album fence from any new matching or reconciliation work.
		_, err := f.database.ExecContext(ctx, `UPDATE local_release a SET matching_review=jsonb_build_object(
			'id',?::uuid,'reason','replacement_blocked','epoch',p.epoch,
			'sources',jsonb_build_object(p.position_id::text,encode(p.source_sha256,'hex')))
			FROM track_publication p JOIN release_track r ON r.id=p.position_id
			WHERE a.id=? AND r.release_id=a.id AND p.position_id=? AND p.epoch=? AND a.matching_review IS NULL`,
			uuid.New(), release, position, epoch)
		must("open late album review", err)
		readReview()
	}
	readScope := func() string {
		t.Helper()
		var scope string
		must("read guarded delta", f.database.NewRaw(`SELECT to_jsonb(d)::text FROM publication_reconciliation_dirty_scope d
			WHERE output_epoch=? AND position_id=? AND scope='musicbrainz_metadata' AND provider_delta IS NOT NULL`,
			epoch, position).Scan(ctx, &scope))
		return scope
	}
	checkSameFile := func(name string, previous os.FileInfo) {
		t.Helper()
		info, err := os.Stat(name)
		must("stat "+name, err)
		if !os.SameFile(previous, info) || !previous.ModTime().Equal(info.ModTime()) {
			t.Fatalf("unexpected replacement or rewrite of %s", name)
		}
	}
	checkUninstalled := func(stage string, collision bool) {
		t.Helper()
		var got string
		var settled bool
		must(stage, f.database.NewRaw(`SELECT to_jsonb(p)::text,
			NOT EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=p.position_id)
			AND NOT EXISTS (SELECT 1 FROM publication_prepared_install_permit WHERE position_id=p.position_id)
			AND NOT EXISTS (SELECT 1 FROM publication_ordinary_install_permit WHERE position_id=p.position_id)
			AND NOT EXISTS (SELECT 1 FROM obsolete_publication_output_cleanup WHERE position_id=p.position_id AND generation=p.generation)
			FROM track_publication p WHERE p.position_id=?`, position).Scan(ctx, &got, &settled))
		if !settled || got != current || !bytes.Equal(read(original), before) {
			t.Fatalf("%s: settled=%t CURRENT=%s", stage, settled, got)
		}
		entries, err := os.ReadDir(root)
		must(stage, err)
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".flac") && entry.Name() != filepath.Base(original) && !(collision && entry.Name() == base) {
				t.Fatalf("%s: unapproved installation: %s", stage, entry.Name())
			}
		}
	}
	publish := func(target string, refresh bool) (persistence.MetadataSourceFileDiff, *persistence.Operation, uuid.UUID) {
		t.Helper()
		review := target == base || refresh
		preview, err := f.setup.PreviewMetadataSource(ctx, intent)
		must("preview "+target, err)
		if preview.ActiveReview != review || len(preview.Blockers) != 0 || len(preview.FileDiff) != 1 {
			t.Fatalf("preview for %s: %+v", target, preview)
		}
		diff := preview.FileDiff[0]
		if diff.PositionID != position || diff.AfterPath != target || diff.Lyrics.State != "disabled" || diff.OriginUnknown == refresh {
			t.Fatalf("unexpected publication to %s: %+v", target, diff)
		}
		if refresh {
			if diff.BeforePath != target || preview.RequiresFullProjection || len(diff.Tags) != 1 {
				t.Fatalf("expected partial in-place refresh: %+v", preview)
			}
		} else if diff.BeforePath != filepath.Base(original) || !slices.Equal(diff.Tags["TITLE"].After, []string{"Fixture Track"}) ||
			!slices.Equal(diff.Tags["CATALOGNUMBER"].Before, []string{"LOCAL-1"}) || len(diff.Tags["CATALOGNUMBER"].After) != 0 {
			t.Fatalf("unexpected move to %s: %+v", target, diff)
		}
		requestID := uuid.New()
		confirmed, err := f.setup.ConfirmMetadataSource(ctx, requestID, intent, preview.Token, true)
		must("confirm "+target, err)
		if confirmed.Queued != 1 || confirmed.RequestID != requestID || confirmed.Token != preview.Token ||
			confirmed.ReleaseID != release || !slices.ContainsFunc(confirmed.Source.Tracks, func(track persistence.MetadataSourceTrack) bool {
			return track.ID == position && track.Pinned != nil && *track.Pinned == intent.ProviderReleaseID &&
				track.Current != nil && track.Current.ProviderReleaseID == intent.ProviderReleaseID
		}) {
			t.Fatalf("unexpected confirmation for %s: %+v", target, confirmed)
		}
		readPending := func() *persistence.PendingPublicationUpdate {
			t.Helper()
			pending, err := f.setup.ReadPendingPublicationUpdate(ctx, epoch, position)
			must("read pending update for "+target, err)
			if pending == nil {
				t.Fatalf("missing pending move to %s epoch %s position %s", target, epoch, position)
			}
			return pending
		}
		readApproval := func(active bool) persistence.MetadataSourceGuard {
			t.Helper()
			var approval persistence.MetadataSourceGuard
			must("read pin and guard for "+target, f.database.NewRaw(`SELECT g.* FROM metadata_source_guard g
				JOIN metadata_edition e ON e.position_id=g.position_id AND e.pinned AND e.provider_release_id=g.edition_id
				JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=g.position_id
					AND m.provider_id=g.provider_id AND m.provider_track_id=g.provider_track_id
				JOIN local_release a ON a.id=e.release_id
				WHERE a.id=? AND (a.matching_review IS NOT NULL)=? AND g.position_id=? AND g.output_epoch=?
				AND g.generation=? AND g.scope='musicbrainz_metadata' AND g.edition_id=? AND g.request_id=? AND g.target_path=?`,
				release, active, position, epoch, diff.Generation, intent.ProviderReleaseID, requestID, target).Scan(ctx, &approval))
			return approval
		}
		guard := readPending()
		approval := readApproval(review)
		if review {
			// A metadata pin does not resolve the assignment review. The first
			// reconciliation may acknowledge its generation without installing.
			readReview()
			if !refresh {
				checkUninstalled("after pin", false)
			}
			must("reconcile during album review", publications.ReconcilePublication(ctx, *guard))
			if refresh {
				var queued bool
				must("read blocked refresh", f.database.NewRaw(`SELECT EXISTS (SELECT FROM publication_reconciliation_dirty_scope
					WHERE output_epoch=? AND position_id=? AND scope='musicbrainz_metadata')`, epoch, position).Scan(ctx, &queued))
				if queued {
					t.Fatal("review must recreate the refresh from the retained approval")
				}
			} else {
				checkUninstalled("after blocked reconciliation", false)
			}
			if readApproval(true) != approval {
				t.Fatalf("blocked reconciliation changed approval for %s", requestID)
			}
			token := readReview()
			must("keep current assignment", f.setup.ConfirmAlbumReview(ctx, release, token, uuid.Nil))
			next := readPending()
			if next.ObservedGeneration <= guard.ObservedGeneration || readApproval(false) != approval {
				t.Fatalf("review did not restore request %s: before=%+v after=%+v", requestID, *guard, *next)
			}
			guard = next
		}
		var op, candidate uuid.UUID
		start := func(queue string) int64 {
			t.Helper()
			var id int64
			if err := f.database.NewRaw(`SELECT j.id FROM operation o JOIN river_job j ON j.id=o.river_job_id
				JOIN track_publication_attempt a ON a.operation_id=o.id
				WHERE o.id=? AND j.queue=? AND (a.prepared_candidate IS NOT NULL)=?`,
				op, queue, queue == publication.Queue).Scan(ctx, &id); err != nil {
				var route string
				readErr := f.database.NewRaw(`SELECT json_build_object('state',o.state,'stage',o.stage,
					'safe_error',o.safe_error,'job',o.river_job_id,'kind',j.kind,'queue',j.queue,
					'phase',a.phase,'prepared',a.prepared_candidate IS NOT NULL)::text
					FROM operation o LEFT JOIN river_job j ON j.id=o.river_job_id
					LEFT JOIN track_publication_attempt a ON a.operation_id=o.id WHERE o.id=?`, op).Scan(ctx, &route)
				t.Fatalf("move to %s operation %s: expected queue=%s prepared=%t: %v (route=%s readErr=%v)",
					target, op, queue, queue == publication.Queue, err, route, readErr)
			}
			setMatchingRiverJobRunning(t, ctx, f.database, id)
			return id
		}
		prepare := func(pending *persistence.PendingPublicationUpdate) int64 {
			t.Helper()
			must("reconcile move to "+target, publications.ReconcilePublication(ctx, *pending))
			must("read admitted move to "+target, f.database.NewRaw(`SELECT operation_id,candidate_generation
				FROM track_publication_attempt WHERE position_id=? AND frozen_inputs#>>'{provider_tags,refresh,metadata_request_id}'=?
				AND COALESCE((frozen_inputs#>>'{provider_tags,refresh,catalog_switch}')::boolean,false)=?
				AND frozen_inputs#>'{provider_tags,metadata_source}'=jsonb_build_object(
					'provider_id',?::uuid,'edition_id',?::uuid,'provider_track_id',?::uuid)`,
				position, requestID.String(), !refresh, approval.ProviderID, approval.EditionID, approval.ProviderTrackID).Scan(ctx, &op, &candidate))
			must("prepare assets for "+target, preparer.PreparePublicationAssets(ctx, op, start(publication.AssetsQueue), 1))
			must("prepare candidate for "+target, executor.ExecutePublicationPreparationDelivery(ctx, op, start(publication.PreparationQueue), 1))
			return start(publication.Queue)
		}
		install := prepare(guard)
		if refresh {
			must("install refreshed tags", executor.ExecutePublicationDelivery(ctx, op, install, 1))
		} else if target == base {
			scope := readScope()
			localFile, err := os.Stat(original)
			must("stat CURRENT before late review", err)
			openReview()
			if readApproval(true) != approval || readScope() != scope {
				t.Fatalf("opening review changed guard or delta for %s", requestID)
			}
			if _, err := os.Lstat(foreign); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected free destination before late review refusal: %v", err)
			}
			must("return staged candidate during review", executor.ExecutePublicationDelivery(ctx, op, install, 1))
			checkUninstalled("after late review", false)
			checkSameFile(original, localFile)
			refused := f.readOperation(t, ctx, op)
			if refused.State != "failed" || refused.Stage != persistence.CurrentFirstPublicationReturnedStage ||
				readApproval(true) != approval || readScope() != scope {
				t.Fatalf("late review changed request %s or failed to return candidate: %s/%s", requestID, refused.State, refused.Stage)
			}
			must("resolve late review", f.setup.ConfirmAlbumReview(ctx, release, readReview(), uuid.Nil))
			install = prepare(readPending())
			if op == refused.ID || readApproval(false) != approval {
				t.Fatalf("expected new admission for unchanged request %s", requestID)
			}
			file, err := os.OpenFile(foreign, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			must("create "+foreign, err)
			_, err = file.WriteString("foreign")
			must("write "+foreign, errors.Join(err, file.Close()))
			must("install "+target, executor.ExecutePublicationDelivery(ctx, op, install, 1))
			if readApproval(false) != approval {
				t.Fatalf("collision changed approval for %s", requestID)
			}
		} else {
			// Roll back only settlement. The rename and its committed Begin permit survive.
			_, err := f.database.ExecContext(ctx, `CREATE FUNCTION reject_pinned_move() RETURNS trigger LANGUAGE plpgsql
				AS $$ BEGIN RAISE EXCEPTION 'interrupted pinned move'; END $$`)
			must("create settlement fault", err)
			_, err = f.database.ExecContext(ctx, `CREATE TRIGGER reject_pinned_move BEFORE UPDATE OF generation ON track_publication
				FOR EACH ROW EXECUTE FUNCTION reject_pinned_move()`)
			must("interrupt CURRENT replacement", err)
			installErr := executor.ExecutePublicationDelivery(ctx, op, install, 1)
			_, err = f.database.ExecContext(ctx, `DROP TRIGGER reject_pinned_move ON track_publication`)
			must("remove settlement trigger", err)
			_, err = f.database.ExecContext(ctx, `DROP FUNCTION reject_pinned_move()`)
			must("remove settlement fault", err)
			if !errors.Is(installErr, persistence.ErrPreparedPublicationInstallPending) || !strings.Contains(installErr.Error(), "interrupted pinned move") {
				t.Fatalf("expected interrupted settlement after rename: %v", installErr)
			}
			path := filepath.Join(root, target)
			moved, err := os.Stat(path)
			must("stat renamed candidate", err)
			var got string
			must("read retained permit and CURRENT", f.database.NewRaw(`SELECT to_jsonb(p)::text FROM track_publication p
				JOIN publication_prepared_install_permit i USING (position_id,epoch)
				WHERE p.position_id=? AND i.operation_id=? AND i.candidate_generation=? AND i.native_authorized
				AND i.river_job_id=? AND i.river_attempt=1 AND i.boot_uuid=?`, position, op, candidate, install, bootID).Scan(ctx, &got))
			if got != current || !bytes.Equal(read(original), before) {
				t.Fatal("interrupted settlement changed CURRENT")
			}
			openReview()
			var attempt int
			must("redeliver install", f.database.NewRaw(`UPDATE river_job SET attempt=2
				WHERE id=? AND queue=? AND state='running' AND attempt=1 RETURNING attempt`, install, publication.Queue).Scan(ctx, &attempt))
			restarted := service.NewPublicationExecutor(f.setup, f.registry, platform, publication.NewCoordinator(), uuid.New(), matchingRecheckHashCommands{}).
				WithPreparedCandidateInserter(client)
			must("recover renamed candidate during review", restarted.ExecutePublicationDelivery(ctx, op, install, attempt))
			checkSameFile(path, moved)
			readReview()
		}
		return diff, f.readOperation(t, ctx, op), candidate
	}

	_, refused, _ := publish(base, false)
	checkUninstalled("after collision", true)
	if refused.State != "failed" || refused.Stage != persistence.CurrentFirstPublicationReturnedStage ||
		string(read(foreign)) != "foreign" {
		t.Fatalf("late collision: operation=%s/%s", refused.State, refused.Stage)
	}

	diff, completed, candidate := publish(suffix, false)
	var settled bool
	var generation uuid.UUID
	must("read CURRENT generation after installing "+suffix, f.database.NewRaw(`SELECT generation,
		NOT EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=p.position_id)
		AND NOT EXISTS (SELECT 1 FROM publication_prepared_install_permit WHERE position_id=p.position_id)
		FROM track_publication p WHERE p.position_id=? AND epoch=?`, position, epoch).Scan(ctx, &generation, &settled))
	if completed.State != "succeeded" || !settled || generation != candidate || generation == diff.Generation {
		t.Fatalf("approved move to %s: operation=%s/%s settled=%t CURRENT=%s candidate=%s", suffix, completed.State, completed.Stage, settled, generation, candidate)
	}
	var cleanup uuid.UUID
	var job int64
	if err := f.database.NewRaw(`SELECT o.id,j.id FROM obsolete_publication_output_cleanup c
		JOIN operation o ON o.id=c.operation_id JOIN river_job j ON j.id=o.river_job_id
		WHERE c.position_id=? AND c.generation=? AND j.kind=? AND j.queue=? AND j.args->>'operation_id'=o.id::text`,
		position, diff.Generation, persistence.ObsoletePublicationOutputCleanupJobKind, persistence.MaintenanceQueue).Scan(ctx, &cleanup, &job); err != nil {
		t.Fatalf("read obsolete output cleanup on %s for position %s generation %s: %v", persistence.MaintenanceQueue, position, diff.Generation, err)
	}
	setMatchingRiverJobRunning(t, ctx, f.database, job)
	worker := NewObsoletePublicationOutputCleanupWorker(service.NewObsoletePublicationOutputCleanupRunner(f.setup, f.registry, coordinator, nil))
	must("run cleanup "+cleanup.String(), worker.Work(ctx, &river.Job[persistence.ObsoletePublicationOutputCleanupJobArgs]{
		JobRow: &rivertype.JobRow{ID: job, Attempt: 1}, Args: persistence.ObsoletePublicationOutputCleanupJobArgs{OperationID: cleanup},
	}))
	must("read cleanup operation and reservation "+cleanup.String(), f.database.NewRaw(`SELECT state='succeeded'
		AND NOT EXISTS (SELECT 1 FROM publication_namespace_reservation WHERE position_id=? AND generation=?)
		FROM operation WHERE id=?`, position, diff.Generation, cleanup).Scan(ctx, &settled))
	if !settled {
		t.Fatalf("cleanup %s did not finish and release generation %s", cleanup, diff.Generation)
	}
	if _, err := os.Lstat(original); !errors.Is(err, os.ErrNotExist) || string(read(foreign)) != "foreign" {
		t.Fatalf("expected only the obsolete Local file to be removed: %v", err)
	}
	want := maps.Clone(initial.Tags)
	for key, change := range diff.Tags {
		if !slices.Equal(want[key], change.Before) {
			t.Fatalf("%s before=%q, preview=%q", key, want[key], change.Before)
		}
		if len(change.After) == 0 {
			delete(want, key)
		} else {
			want[key] = change.After
		}
	}
	installed := filepath.Join(root, diff.AfterPath)
	checkInstalled := func() {
		t.Helper()
		actual, err := (metadata.Reader{}).Read(ctx, installed, metadata.ReadRequest{})
		must("read installed metadata", err)
		for key, value := range map[string]string{
			"X-USER":                     "keep",
			"MUSICBRAINZ_ALBUMID":        mbid,
			"MUSICBRAINZ_RELEASETRACKID": "55555555-5555-4555-8555-555555555555",
			"MUSICBRAINZ_TRACKID":        "66666666-6666-4666-8666-666666666666",
		} {
			if !slices.Equal(actual.Tags[key], []string{value}) {
				t.Fatalf("installed %s=%q, want %q", key, actual.Tags[key], value)
			}
		}
		data := read(installed)
		tags, err := json.Marshal(want)
		must("encode expected tags", err)
		var matches bool
		must("read installed CURRENT and pin", f.database.NewRaw(`SELECT relative_path=? AND generation=? AND actual_metadata->'tags'=?::jsonb
			AND ownership->'identity'->>'sha256'=? AND EXISTS (SELECT 1 FROM metadata_edition e
				JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=e.position_id
				WHERE e.position_id=p.position_id AND e.release_id=? AND e.pinned AND e.provider_release_id=?
				AND (p.metadata_provider_id,p.metadata_release_id,p.metadata_track_id)=(m.provider_id,m.provider_release_id,m.provider_track_id))
			FROM track_publication p WHERE position_id=? AND epoch=?`,
			diff.AfterPath, generation, string(tags), fmt.Sprintf("%x", sha256.Sum256(data)), release, intent.ProviderReleaseID, position, epoch).Scan(ctx, &matches))
		if !matches || !maps.EqualFunc(actual.Tags, want, slices.Equal[[]string]) {
			t.Fatalf("installed %s: CURRENT matches=%t tags=%v want=%v", installed, matches, actual.Tags, want)
		}
		if !bytes.Equal(localRecheckFLACFrames(t, before), localRecheckFLACFrames(t, data)) {
			t.Fatal("metadata move changed encoded FLAC audio")
		}
	}
	checkInstalled()

	// Reuse the installed MB pair and the review left open by recovery.
	// A barcode change forces a real rewrite while label-info is omitted.
	for i, step := range []struct {
		field, value, key string
		after             []string
	}{
		{"label-info", `[{"catalog-number":"MB-1"}]`, "CATALOGNUMBER", []string{"MB-1"}},
		{"barcode", `"1234567890128"`, "BARCODE", []string{"1234567890128"}},
		{"label-info", `[]`, "CATALOGNUMBER", nil},
	} {
		if i > 0 {
			openReview()
		}
		_, err := f.database.ExecContext(ctx, `UPDATE provider_source_entity SET
			fields=(fields-'label-info') || jsonb_build_object(?::text,?::jsonb),
			field_evidence=(field_evidence-'label-info') || jsonb_build_object(?::text,field_evidence->'title'),
			content_revision=content_revision+1 WHERE entity_kind='release' AND provider_key=?`,
			step.field, step.value, step.field, mbid)
		must("update release "+step.value, err)
		change, op, next := publish(suffix, true)
		tag, ok := change.Tags[step.key]
		if !ok || !slices.Equal(tag.Before, want[step.key]) || !slices.Equal(tag.After, step.after) ||
			change.Generation != generation || next == generation || op.State != "succeeded" {
			t.Fatalf("refresh %s: preview=%+v operation=%s/%s", step.value, change, op.State, op.Stage)
		}
		if step.after == nil {
			delete(want, step.key)
		} else {
			want[step.key] = step.after
		}
		generation = next
		checkInstalled()
	}
}

// matchingRecheckHashCommands returns a constant payload hash.
func localRecheckFLACFrames(t *testing.T, data []byte) []byte {
	t.Helper()
	if !bytes.HasPrefix(data, []byte("fLaC")) {
		t.Fatal("missing FLAC signature")
	}
	data = data[4:]
	for len(data) >= 4 {
		last := data[0]&0x80 != 0
		size := int(data[1])<<16 | int(data[2])<<8 | int(data[3])
		if size >= len(data)-4 {
			t.Fatal("truncated FLAC metadata or missing audio")
		}
		data = data[4+size:]
		if last {
			return data
		}
	}
	t.Fatal("truncated FLAC block header")
	return nil
}

// The request is committed after the service's preflight and before the real
// repository starts its transaction. No scheduling or timing race is required.
type generationRaceRecheckRepository struct {
	*persistence.IncomingMatchCandidateRepository
	db                   *bun.DB
	setup                *persistence.SetupManagerRepository
	t                    *testing.T
	destinationRace      bool
	expectNewDestination bool
	position             uuid.UUID
	unpublished          uuid.UUID
	firstHandoffs        []uuid.UUID
	beforeFirst          func()
	called               bool
	retried              bool
	retryErr             error
	applyErr             error
	before               string
	after                string
}

func (repo *generationRaceRecheckRepository) ApplyMatchingLocalRecheck(
	ctx context.Context, target persistence.MatchingLocalRecheckTarget,
	evidence []persistence.MatchingProviderLayoutEvidence, decision persistence.MatchingLayoutDecision,
	plan persistence.MatchingRecheckPublicationPlan, client persistence.RiverInserter,
) error {
	if repo.unpublished != uuid.Nil {
		apply := func(d persistence.MatchingLayoutDecision) error {
			return repo.IncomingMatchCandidateRepository.ApplyMatchingLocalRecheck(ctx, target, evidence, d, plan, client)
		}
		if len(decision.Assignments) != 2 || len(target.Assignments) != 3 {
			return fmt.Errorf("recovery pairs=%d, Local=%d", len(decision.Assignments), len(target.Assignments))
		}
		lost := decision
		lost.Assignments = lost.Assignments[:1]
		before, err := repo.snapshot(ctx)
		if err != nil {
			return err
		}
		if err := apply(lost); !errors.Is(err, persistence.ErrMatchingAlbumReview) {
			return fmt.Errorf("missing CURRENT must block the whole transition: %v", err)
		}
		after, err := repo.snapshot(ctx)
		if err != nil {
			return err
		}
		if before != after {
			return fmt.Errorf("missing CURRENT changed durable publication or matching state:\nbefore %s\nafter  %s", before, after)
		}
		// An unresolved first attempt on the omitted position must protect
		// both CURRENTs, the Local grant and the complete source veto.
		attempt, candidate := uuid.New(), uuid.New()
		if _, err := repo.db.ExecContext(ctx, `WITH op AS (
			INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,'publish_track_v1','queued','queued',jsonb_build_object(
				'version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'))
			RETURNING id,input_snapshot)
			INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			SELECT id,(input_snapshot->>'position_id')::uuid,(input_snapshot->>'output_epoch')::uuid,
				?,'audio','queued','{}','{}' FROM op`, attempt, repo.unpublished, plan.Observation.Epoch, candidate); err != nil {
			return err
		}
		if err := apply(decision); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			return fmt.Errorf("unresolved third publication: %v", err)
		}
		var preserved bool
		if err := repo.db.NewRaw(`SELECT EXISTS (SELECT FROM matching_local_recheck r
			JOIN publication_automatic_album a ON a.apply_operation_id=r.local_apply_operation_id
			JOIN track_publication_attempt t ON t.operation_id=? AND t.position_id=?
			WHERE r.id=? AND r.state='waiting' AND (SELECT count(*) FROM matching_local_recheck_source WHERE recheck_id=r.id)=3
			AND NOT EXISTS (SELECT FROM matching_local_recheck_publication WHERE recheck_id=r.id))`,
			attempt, repo.unpublished, target.ID).Scan(ctx, &preserved); err != nil || !preserved {
			return fmt.Errorf("busy recovery changed Local state: %v", err)
		}
		// Model the committed slot change only. The album was already published,
		// so checking Published alone cannot detect this third CURRENT.
		var generation uuid.UUID
		if err := repo.db.NewRaw(`WITH freed AS (
			DELETE FROM track_publication_attempt WHERE operation_id=? RETURNING position_id,epoch,candidate_generation)
			INSERT INTO track_publication(position_id,epoch,generation,relative_path,ownership,actual_audio,
				actual_metadata,actual_assets,quality_policy_version,validated_at,source_sha256,source_probe_result_id)
			SELECT f.position_id,f.epoch,f.candidate_generation,'third.flac','{}','{}','{}','{}',1,now(),p.source_sha256,p.id
			FROM freed f JOIN release_track r ON r.id=f.position_id JOIN track_source s ON s.track_id=r.track_id
			JOIN matching_local_recheck_source h ON h.recheck_id=? AND h.media_variant_id=s.media_variant_id
			JOIN source_analysis_step step ON step.work_id=h.work_id AND step.step='probe'
			JOIN media_probe_result p ON p.id=step.success_probe_result_id RETURNING generation`,
			attempt, target.ID).Scan(ctx, &generation); err != nil || generation != candidate {
			return fmt.Errorf("publish third CURRENT: %s, %v", generation, err)
		}
		if err := apply(decision); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			return fmt.Errorf("stale plan after third CURRENT: %v", err)
		}
		if err := repo.probePartialReview(ctx, target, evidence, decision); err != nil {
			return err
		}
		// Restore coverage and isolate a manual choice made after preflight.
		var revision uuid.UUID
		if err := repo.db.NewRaw(`WITH restored AS (
			DELETE FROM track_publication WHERE position_id=? AND generation=? RETURNING position_id)
			UPDATE position_source_authority SET mode='manual' WHERE position_id=? AND mode='automatic'
			AND EXISTS (SELECT FROM restored) RETURNING revision`, repo.unpublished, candidate, repo.position).Scan(ctx, &revision); err != nil {
			return err
		}
		if err := apply(decision); !errors.Is(err, persistence.ErrMatchingAlbumReview) {
			return fmt.Errorf("manual source after slot release: %v", err)
		}
		if err := repo.db.NewRaw(`UPDATE position_source_authority SET mode='automatic'
			WHERE position_id=? AND revision=? AND mode='manual'
			AND NOT EXISTS (SELECT FROM track_publication_attempt)
			AND NOT EXISTS (SELECT FROM matching_local_recheck_publication WHERE recheck_id=?)
			RETURNING revision`, repo.position, revision, target.ID).Scan(ctx, &revision); err != nil {
			return fmt.Errorf("stale recovery changed manual authority or admitted work: %w", err)
		}
		return apply(decision)
	}
	if repo.position == uuid.Nil {
		if target.Published || target.HandoffID == uuid.Nil || len(decision.Assignments) != 1 {
			return fmt.Errorf("unexpected MusicBrainz decision before CURRENT: published=%t handoff=%s pairs=%d",
				target.Published, target.HandoffID, len(decision.Assignments))
		}
		repo.firstHandoffs = append(repo.firstHandoffs, target.HandoffID)
		if len(repo.firstHandoffs) == 1 {
			if repo.beforeFirst != nil {
				// Prove the transfer can replace the untouched Local grant, then
				// roll it back at enqueue so FIRST can win the same race.
				stop := errors.New("roll back recovered album before FIRST")
				probe := abortLocalRecheckSettlement{RiverInserter: client, kind: (persistence.PublicationAutoAlbumArgs{}).Kind(), err: stop}
				if err := repo.IncomingMatchCandidateRepository.ApplyMatchingLocalRecheck(ctx, target, evidence, decision, plan, probe); !errors.Is(err, stop) {
					return fmt.Errorf("before FIRST: expected recovered album enqueue, got %v", err)
				}
				repo.beforeFirst()
			}
			// Leave priorities untouched while the admitted FIRST owns the slot.
			repo.applyErr = repo.IncomingMatchCandidateRepository.ApplyMatchingLocalRecheck(ctx, target, evidence, decision, plan, client)
			return repo.applyErr
		}
		if err := repo.setup.SetCatalogPolicy(ctx, "local", 5, true); err != nil {
			return err
		}
		if err := repo.IncomingMatchCandidateRepository.ApplyMatchingLocalRecheck(ctx, target, evidence, decision, plan, client); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			return fmt.Errorf("unpublished apply ignored changed priority: %v", err)
		}
		local, err := repo.ReadDueMatchingLocalRecheck(ctx, target.ID)
		if err != nil || local == nil || local.MusicBrainzPreferred {
			return fmt.Errorf("unpublished Local priority: %v", err)
		}
		if err := repo.setup.SetCatalogPolicy(ctx, "local", 20, true); err != nil {
			return err
		}
		if err := repo.RetainMatchingLocalAssignment(ctx, *local, nil, ""); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			return fmt.Errorf("unpublished retain ignored changed priority: %v", err)
		}
		return repo.IncomingMatchCandidateRepository.ApplyMatchingLocalRecheck(ctx, target, evidence, decision, plan, client)
	}
	if repo.called {
		repo.retried = true
		if repo.expectNewDestination {
			if plan.Observation.DestinationLocalReleaseID != uuid.Nil || len(plan.Observation.DestinationSlots) != 0 || decision.ProviderReleaseID == nil || len(evidence) == 0 {
				repo.retryErr = fmt.Errorf("fresh plan did not observe a missing destination: %+v", plan.Observation)
				return repo.retryErr
			}
			var exists bool
			if err := repo.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_local_release WHERE provider_id=? AND provider_release_id=?)`,
				evidence[len(evidence)-1].ProviderID, *decision.ProviderReleaseID).Scan(ctx, &exists); err != nil || exists {
				repo.retryErr = fmt.Errorf("fresh destination mapping already exists=%v: %v", exists, err)
				return repo.retryErr
			}
		}
		repo.retryErr = repo.IncomingMatchCandidateRepository.ApplyMatchingLocalRecheck(ctx, target, evidence, decision, plan, client)
		if repo.retryErr == nil && repo.expectNewDestination {
			var created bool
			err := repo.db.NewRaw(`SELECT EXISTS(
				SELECT 1 FROM provider_local_release binding
				JOIN release_track position ON position.release_id=binding.local_release_id
				JOIN matching_local_recheck_publication receipt ON receipt.position_id=position.id
				WHERE binding.provider_id=? AND binding.provider_release_id=? AND receipt.recheck_id=?
				AND receipt.predecessor_position_id=? AND position.id<>receipt.predecessor_position_id)`,
				evidence[len(evidence)-1].ProviderID, *decision.ProviderReleaseID, target.ID, repo.position).Scan(ctx, &created)
			if err != nil || !created {
				repo.retryErr = fmt.Errorf("fresh apply did not create and admit mapped destination: created=%v: %v", created, err)
			}
		}
		return repo.retryErr
	}
	repo.called = true
	var err error
	if repo.destinationRace {
		if plan.Observation.DestinationLocalReleaseID != uuid.Nil || len(plan.Observation.DestinationSlots) != 0 {
			return fmt.Errorf("expected preflight to observe a missing destination: %+v", plan.Observation)
		}
		release, track, recording, position := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		err = repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			for _, statement := range []struct {
				query string
				args  []any
			}{
				{`INSERT INTO local_release(id,title) VALUES (?,'Fixture Album')`, []any{release}},
				{`INSERT INTO local_track(id,title,metadata)
					SELECT ?,'Fixture Track',metadata FROM local_track WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, []any{track, repo.position}},
				{`INSERT INTO local_recording(id,title) VALUES (?,'Fixture Track')`, []any{recording}},
				{`WITH fixture_position AS (
					INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,0) RETURNING release_id, medium
				), fixture_medium AS (
					INSERT INTO release_medium(release_id,medium)
					SELECT DISTINCT release_id, medium FROM fixture_position
					ON CONFLICT (release_id,medium) DO NOTHING
				) SELECT 1 FROM fixture_position`, []any{position, release, track, recording}},
				{`INSERT INTO release_artist(release_id,artist_id,position,name,name_join_phrase)
					SELECT ?,artist_id,position,name,name_join_phrase FROM release_artist
					WHERE release_id=(SELECT release_id FROM release_track WHERE id=?)`, []any{release, repo.position}},
				{`INSERT INTO recording_artist(recording_id,artist_id,position,name,name_join_phrase)
					SELECT ?,artist_id,position,name,name_join_phrase FROM recording_artist
					WHERE recording_id=(SELECT recording_id FROM release_track WHERE id=?)`, []any{recording, repo.position}},
			} {
				if _, err := tx.NewRaw(statement.query, statement.args...).Exec(ctx); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		bindRecheckPositionToMusicBrainz(repo.t, ctx, repo.db, position, "44444444-4444-4444-8444-444444444444")
	} else {
		err = repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var epoch uuid.UUID
			if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
				return err
			}
			return repo.setup.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{repo.position}, []string{"binding_change"})
		})
		if err != nil {
			return err
		}
	}
	repo.before, err = repo.snapshot(ctx)
	if err != nil {
		return err
	}
	repo.applyErr = repo.IncomingMatchCandidateRepository.ApplyMatchingLocalRecheck(ctx, target, evidence, decision, plan, client)
	repo.after, err = repo.snapshot(ctx)
	if err != nil {
		return err
	}
	return repo.applyErr
}

// A tie is resolved before persistence. Exercise the winner's two real SQL
// bindings while all three CURRENTs exist. Abort at the final DELETE so the
// original delivery can still exercise the manual fence and successful move.
func (repo *generationRaceRecheckRepository) probePartialReview(ctx context.Context, target persistence.MatchingLocalRecheckTarget,
	evidence []persistence.MatchingProviderLayoutEvidence, winner persistence.MatchingLayoutDecision,
) error {
	review, err := repo.ReadDueMatchingLocalRecheck(ctx, target.ID)
	if err != nil || review == nil || !review.Published || winner.ProviderReleaseID == nil || len(winner.Assignments) != 2 || len(evidence) == 0 {
		return fmt.Errorf("read three CURRENTs for partial review: %v", err)
	}
	review.HandoffID, review.ReviewCandidate = target.HandoffID, &winner
	provider := evidence[len(evidence)-1].ProviderID
	// The fixture seeds CURRENT directly, skipping FIRST's album selection.
	edition := uuid.New()
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO metadata_edition(decision_id,release_id,provider_id,provider_release_id,pinned,admitted)
		SELECT ?,local_release_id,provider_id,provider_release_id,false,true FROM provider_local_release
		WHERE provider_release_id=? ON CONFLICT DO NOTHING`, edition, review.Local.ID); err != nil {
		return err
	}
	const state = `SELECT jsonb_build_object(
		'current',(SELECT sha256(convert_to(jsonb_agg(p ORDER BY position_id)::text,'UTF8')) FROM track_publication p),
		'sources',(SELECT sha256(convert_to(jsonb_agg(s ORDER BY id)::text,'UTF8')) FROM track_source s),
		'edition',(SELECT jsonb_agg(e ORDER BY decision_id) FROM metadata_edition e),
		'local',(SELECT jsonb_agg(b ORDER BY local_track_id) FROM provider_local_track b JOIN provider c ON c.id=b.provider_id WHERE c.code='local'),
		'work',(SELECT count(*) FROM matching_local_recheck_publication),
		'attempts',(SELECT count(*) FROM track_publication_attempt),
		'tracks',jsonb_agg(links ORDER BY provider_track_id))::text FROM (`
	const end = `) links HAVING count(*)=2 AND count(DISTINCT local_track_id)=2
		AND (SELECT count(*) FROM track_publication p JOIN release_track r ON r.id=p.position_id
			JOIN track_source s ON s.track_id=r.track_id AND s.media_variant_id=p.source_sha256)=3`
	if _, err := repo.db.ExecContext(ctx, `CREATE FUNCTION inspect_partial_review() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NOT EXISTS (SELECT FROM provider_local_release b JOIN local_release a ON a.id=b.local_release_id
				WHERE b.local_release_id=(OLD.incumbent_snapshot->>'local_release_id')::uuid
				AND b.provider_id=? AND b.provider_release_id=? AND b.method='automatic'
				AND a.matching_review#>>'{proposal,provider_release_id}'=b.provider_release_id::text) THEN
				RAISE EXCEPTION 'missing review winner';
			END IF;
			RAISE EXCEPTION 'inspect partial review' USING DETAIL = COALESCE((`+state+`
				SELECT provider_track_id,local_track_id,method,decision_origin FROM provider_local_track WHERE provider_id=?`+end+`),'unexpected pair or source count');
		END $$`, provider, *winner.ProviderReleaseID, provider); err != nil {
		return err
	}
	if _, err := repo.db.ExecContext(ctx, `CREATE TRIGGER inspect_partial_review BEFORE DELETE ON matching_local_recheck
		FOR EACH ROW EXECUTE FUNCTION inspect_partial_review()`); err != nil {
		return err
	}
	first, second := winner.Assignments[0], winner.Assignments[1]
	for _, occupied := range []string{"", "manual", "automatic"} {
		if occupied != "" {
			if _, err := repo.db.ExecContext(ctx, testpostgres.BindingSQL("track",
				`SELECT ?::uuid,?::uuid,track_id,?,CASE WHEN ?='automatic' THEN 'matching' END FROM release_track WHERE id=?`),
				provider, first.ProviderTrackID, occupied, occupied, repo.unpublished); err != nil {
				return err
			}
		}
		var want string
		if err := repo.db.NewRaw(state+`
			SELECT pair.provider_track_id,r.track_id AS local_track_id,COALESCE(pair.taken,'automatic') AS method,
				CASE WHEN pair.taken IS NULL THEN 'local_fallback' WHEN pair.taken='automatic' THEN 'matching' END AS decision_origin
			FROM (VALUES (?::uuid,?::text,NULLIF(?,'')),(?::uuid,?::text,NULL)) pair(provider_track_id,sha,taken)
			JOIN track_publication p ON encode(p.source_sha256,'hex')=pair.sha
			JOIN release_track r ON r.id=CASE WHEN pair.taken IS NOT NULL THEN ?::uuid ELSE p.position_id END`+end,
			first.ProviderTrackID, first.FileMemberID.String(), occupied, second.ProviderTrackID, second.FileMemberID.String(), repo.unpublished).Scan(ctx, &want); err != nil {
			return err
		}
		err := repo.RetainMatchingLocalAssignment(ctx, *review, evidence, "assignment_unconfirmed")
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Message != "inspect partial review" {
			return fmt.Errorf("partial review did not reach rollback (occupied=%q): %v", occupied, err)
		}
		if pg.Detail != want {
			return fmt.Errorf("partial review changed CURRENT, sources or winner bindings (occupied=%q): got %s, want %s", occupied, pg.Detail, want)
		}
		if occupied != "" {
			if _, err := repo.db.ExecContext(ctx, `DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=? AND method=?`,
				provider, first.ProviderTrackID, occupied); err != nil {
				return err
			}
		}
	}
	for _, query := range []string{"DROP TRIGGER inspect_partial_review ON matching_local_recheck", "DROP FUNCTION inspect_partial_review()"} {
		if _, err := repo.db.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	_, err = repo.db.ExecContext(ctx, `DELETE FROM metadata_edition WHERE decision_id=?`, edition)
	return err
}

func (repo *generationRaceRecheckRepository) snapshot(ctx context.Context) (string, error) {
	var value string
	err := repo.db.NewRaw(`SELECT jsonb_build_object(
		'sources', (SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY t.id), '[]'::jsonb) FROM track_source t),
		'rechecks', (SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY t.id), '[]'::jsonb) FROM matching_local_recheck t),
		'holds', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM matching_local_recheck_source t),
		'positions', (SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY t.id), '[]'::jsonb) FROM release_track t),
		'metadata_edition_track', (SELECT jsonb_agg(t ORDER BY t.decision_id,t.position_id) FROM metadata_edition_track t),
		'metadata_edition', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM metadata_edition t),
		'position_source_authority', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM position_source_authority t),
		'release_medium', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM release_medium t),
		'release_artist', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM release_artist t),
		'track_artist', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM track_artist t),
		'recording_artist', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM recording_artist t),
		'publication_automatic_album_position', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM publication_automatic_album_position t),
		'incoming_matching_generation', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM incoming_matching_generation t),
		'incoming_group_matching_authority', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM incoming_group_matching_authority t),
		'release_bindings', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM provider_local_release t),
		'track_bindings', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM provider_local_track t),
		'recording_bindings', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM provider_local_recording t),
		'artist_bindings', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM provider_local_artist t),
		'grants', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM publication_automatic_album t),
		'current', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM track_publication t),
		'attempts', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM track_publication_attempt t),
		'receipts', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM matching_apply_receipt t),
		'recheck_publications', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM matching_local_recheck_publication t),
		'requests', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM publication_reconciliation_request t),
		'dirty_scopes', (SELECT coalesce(jsonb_agg(to_jsonb(t)::text ORDER BY to_jsonb(t)::text), '[]'::jsonb) FROM publication_reconciliation_dirty_scope t),
		'publication_jobs', (SELECT coalesce(jsonb_agg(t.id ORDER BY t.id), '[]'::jsonb) FROM river_job t WHERE t.kind LIKE 'publication%'),
		'operations', (SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY t.id), '[]'::jsonb) FROM operation t)
	)::text`).Scan(ctx, &value)
	return value, err
}

type abortLocalRecheckSettlement struct {
	persistence.RiverInserter
	kind string
	err  error
}

func (inserter abortLocalRecheckSettlement) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	result, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	if err == nil && args.Kind() == inserter.kind {
		err = inserter.err
	}
	return result, err
}

func verifyMatchingLocalRecheckHandoffRedelivery(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, runner *service.MatchingLocalRecheckService,
	publications *service.LibraryPublications, client persistence.RiverInserter, id uuid.UUID, provider http.Handler,
) {
	t.Helper()
	db := fixture.database
	dispatchMatchingLocalRecheck(t, ctx, fixture, runner, id)
	dueJob := matchingLocalRecheckDueJob(t, ctx, fixture, id)
	fetchID := matchingLocalRecheckFetchJob(t, ctx, fixture, id)
	fetchArgs := matchingLocalRecheckFetchArgs(t, ctx, fixture, fetchID)
	checkKeys := func(jobID int64, want int) {
		t.Helper()
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM river_job j, jsonb_object_keys(j.args) WHERE j.id=?`, jobID).
			Scan(ctx, &count); err != nil || count != want {
			t.Fatalf("job %d argument keys: got %d, want %d; err=%v", jobID, count, want, err)
		}
	}
	checkKeys(fetchID, 2)

	// Change the source and comparison input after dispatch but before fetch.
	currentProvider := httptest.NewServer(provider)
	t.Cleanup(currentProvider.Close)
	if err := fixture.registry.SetMusicBrainzConfig(ctx, "self-hosted", currentProvider.URL); err != nil {
		t.Fatal(err)
	}
	if err := fixture.settings.Set(ctx, settings.MatchingPairThresholdKey, "0.123"); err != nil {
		t.Fatal(err)
	}
	// The URL change wakes matching, but all members are already linked.
	// ACK the new request without applying another catalog decision.
	var group uuid.UUID
	var generation int64
	if err := db.NewRaw(`SELECT group_id,requested_generation FROM incoming_matching_generation
		WHERE catalog_apply_receipt->>'recheck_id'=? AND requested_generation>reconciled_generation
		AND requested_generation>(catalog_apply_receipt->>'generation')::bigint`, id.String()).Scan(ctx, &group, &generation); err != nil {
		t.Fatal(err)
	}
	if ok, err := fixture.inventory.AcknowledgeRemovedActiveCurrentGroup(ctx, group, generation); err != nil || !ok {
		t.Fatalf("acknowledge linked group after URL change: %v, %v", ok, err)
	}
	setMatchingRiverJobRunning(t, ctx, db, fetchID)
	injected := errors.New("abort after inserting settlement")
	runner.WithPublicationAdmission(publications, abortLocalRecheckSettlement{RiverInserter: client, kind: persistence.MatchingLocalRecheckSettlementJobKind, err: injected})
	err := NewMatchingLocalRecheckFetchWorker(runner).Work(ctx, &river.Job[persistence.MatchingLocalRecheckFetchArgs]{
		JobRow: &rivertype.JobRow{ID: fetchID, Attempt: 1}, Args: fetchArgs,
	})
	if !errors.Is(err, injected) {
		t.Fatalf("fetch with failing delivery: %v", err)
	}
	var resultRows, settlementRows int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM matching_local_recheck_handoff WHERE recheck_id=?),
		(SELECT count(*) FROM river_job WHERE kind=? AND args->>'recheck_id'=?)`,
		id, persistence.MatchingLocalRecheckSettlementJobKind, id.String()).Scan(ctx, &resultRows, &settlementRows); err != nil ||
		resultRows != 0 || settlementRows != 0 {
		t.Fatalf("rolled-back handoff: results=%d settlements=%d err=%v", resultRows, settlementRows, err)
	}

	runner.WithPublicationAdmission(publications, client)
	executeMatchingLocalRecheckFetch(t, ctx, fixture, runner, fetchID)
	var handoffID uuid.UUID
	if err := db.NewRaw(`SELECT id FROM matching_local_recheck_handoff
		WHERE recheck_id=? AND endpoint LIKE ? AND threshold='0.123' AND retrieval IS NOT NULL`,
		id, currentProvider.URL+"/%").Scan(ctx, &handoffID); err != nil {
		t.Fatalf("handoff did not capture current source and target: %v", err)
	}
	var settlementID int64
	settlementJob := func() int64 {
		t.Helper()
		if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args->>'handoff_id'=? ORDER BY id DESC LIMIT 1`,
			persistence.MatchingLocalRecheckSettlementJobKind, handoffID.String()).Scan(ctx, &settlementID); err != nil {
			t.Fatal(err)
		}
		return settlementID
	}
	checkKeys(settlementJob(), 3)
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id IN (?,?)`, dueJob.ID, fetchID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, settlementID); err != nil {
		t.Fatal(err)
	}
	repo := persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(client)
	if count, err := repo.CatchUpMatchingLocalRecheckDueJobs(ctx, 10); err != nil || count != 1 {
		t.Fatalf("catch up missing settlement: %d, %v", count, err)
	}
	dispatchMatchingLocalRecheck(t, ctx, fixture, runner, id)
	checkKeys(settlementJob(), 3)
	// A terminal settlement is also only failed delivery, not lost evidence.
	dueJob = matchingLocalRecheckDueJob(t, ctx, fixture, id)
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, dueJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, settlementID); err != nil {
		t.Fatal(err)
	}
	if created, err := repo.RecoverMatchingLocalRecheckForTerminalJob(ctx, settlementID); err != nil || !created {
		t.Fatalf("recover discarded settlement: %v, %v", created, err)
	}
	oldSettlementID := settlementID
	dispatchMatchingLocalRecheck(t, ctx, fixture, runner, id)
	if settlementJob() == oldSettlementID {
		t.Fatal("terminal settlement suppressed a new delivery")
	}
	var fetchCount int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'recheck_id'=?`,
		persistence.MatchingLocalRecheckFetchJobKind, id.String()).Scan(ctx, &fetchCount); err != nil || fetchCount != 1 {
		t.Fatalf("recovered settlement fetched again: fetches=%d err=%v", fetchCount, err)
	}
	verifyLocalComparisonRecovery(t, ctx, db, id, handoffID, fetchArgs.Due)
	executeMatchingLocalRecheckSettlement(t, ctx, fixture, runner, id, fetchArgs.Due)
}

// Use the real accepted handoff to exercise the transaction boundary, including
// a rejected failure write, loss of a delivery and rollback after comparison.
func verifyLocalComparisonRecovery(t *testing.T, ctx context.Context, db *bun.DB, id, handoffID uuid.UUID, due time.Time) {
	t.Helper()
	var source persistence.AutomaticFallbackProviderSource
	if err := db.NewRaw(`SELECT provider_source_id AS id, provider_id, endpoint, configuration_identity
		FROM matching_local_recheck_handoff WHERE id=?`, handoffID).Scan(ctx, &source); err != nil {
		t.Fatal(err)
	}
	repository := persistence.NewIncomingMatchCandidateRepository(db)
	target, handoff, err := repository.ReadMatchingLocalRecheckHandoffTarget(ctx, id, due, source)
	if err != nil || target == nil || handoff == nil || handoff.ID != handoffID {
		t.Fatalf("missing accepted comparison inputs: %v", err)
	}
	claim := *target
	claim.HandoffID = handoffID
	var saved service.MatchingLocalRecheckRetrievalResult
	if err := json.Unmarshal(handoff.Retrieval, &saved); err != nil || len(saved.Evidence) != 1 {
		t.Fatalf("invalid comparison evidence: %v", err)
	}
	evidence := saved.Evidence
	evidence[0].CanonicalDependencies = saved.CanonicalDependencies
	evidence[0].CanonicalScoringDependencies = saved.CanonicalScoringDependencies
	outdated := slices.Clone(evidence)
	outdated[0].AcceptedProjectionRevision = strings.Repeat("0", 64)
	ran, err := repository.CompareMatchingLocalRecheck(ctx, claim, outdated, "changed", func() error {
		return errors.New("compared a stale provider projection")
	})
	if ran || err != nil {
		t.Fatalf("stale provider comparison: ran=%v err=%v", ran, err)
	}
	// Incumbent identities gate admission independently of the score key.
	threshold, local, pairs := claim, claim, claim
	threshold.Threshold = 0.9
	local.LocalDigest = "stale"
	pairs.Assignments = slices.Clone(claim.Assignments)
	pairs.Assignments[0].ProviderTrackID = uuid.New()
	for _, stale := range []persistence.MatchingLocalRecheckTarget{threshold, local, pairs} {
		ran, err = repository.CompareMatchingLocalRecheck(ctx, stale, evidence, "changed", func() error {
			return errors.New("compared a stale target")
		})
		if ran || err != nil {
			t.Fatalf("stale comparison: ran=%v err=%v", ran, err)
		}
	}
	// A parent interruption during scoring does not exhaust this input.
	parent, interrupt := context.WithCancel(ctx)
	ran, err = repository.CompareMatchingLocalRecheck(parent, claim, evidence, "changed", func() error {
		interrupt()
		return persistence.ErrEditionInterrupted
	})
	interrupt()
	if !ran || !errors.Is(err, persistence.ErrEditionInterrupted) {
		t.Fatalf("interrupted comparison: ran=%v err=%v", ran, err)
	}
	for _, failure := range []error{context.DeadlineExceeded, sql.ErrConnDone, fmt.Errorf("independent failure: %w", context.Canceled)} {
		key := uuid.NewString()
		worker, cancel := context.WithCancel(ctx)
		ran, err := repository.CompareMatchingLocalRecheck(worker, claim, evidence, key, func() error {
			cancel()
			return failure
		})
		cancel()
		if !ran || !errors.Is(err, failure) {
			t.Fatalf("comparison failure: ran=%v err=%v", ran, err)
		}
		original := claim.HandoffID
		claim.HandoffID = uuid.New()
		if _, err := db.ExecContext(ctx, `UPDATE matching_local_recheck_handoff SET id=? WHERE id=?`, claim.HandoffID, original); err != nil {
			t.Fatal(err)
		}
		restarted := persistence.NewIncomingMatchCandidateRepository(db)
		ran, err = restarted.CompareMatchingLocalRecheck(ctx, claim, evidence, key, func() error {
			return errors.New("repeated terminal comparison")
		})
		if ran || err != nil {
			t.Fatalf("failure lost on restart: ran=%v err=%v", ran, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE matching_local_recheck_handoff SET id=? WHERE id=?`, original, claim.HandoffID); err != nil {
			t.Fatal(err)
		}
		claim.HandoffID = original
	}
	// A failed write is an unknown outcome, not a successful settlement.
	if _, err := db.ExecContext(ctx, `ALTER TABLE matching_local_recheck ADD CONSTRAINT reject_comparison
		CHECK (NOT jsonb_exists(failed_comparisons, 'changed')) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	ran, err = repository.CompareMatchingLocalRecheck(ctx, claim, evidence, "changed", func() error { return context.DeadlineExceeded })
	if !ran || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "outcome uncertain") ||
		!strings.Contains(err.Error(), "reject_comparison") {
		t.Fatalf("lost failure or recording error: ran=%v err=%v", ran, err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE matching_local_recheck DROP CONSTRAINT reject_comparison`); err != nil {
		t.Fatal(err)
	}
	// A successful score with no committed application is unfinished.
	for attempt := range 2 {
		ran, err := repository.CompareMatchingLocalRecheck(ctx, claim, evidence, "changed", func() error { return nil })
		if !ran || err != nil {
			t.Fatalf("lost unfinished application: ran=%v err=%v", ran, err)
		}
		if attempt == 0 {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM matching_local_recheck WHERE id=?`, id); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func retryMatchingLocalRecheck(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, runner *service.MatchingLocalRecheckService, recheckID uuid.UUID) {
	t.Helper()
	db := fixture.database
	// The service postpones an admission conflict. Advance the exact new
	// due delivery and drive a fresh preflight against the committed request.
	var retry time.Time
	if err := db.NewRaw(`UPDATE matching_local_recheck SET next_recheck_at=now() WHERE id=? RETURNING next_recheck_at`, recheckID).Scan(ctx, &retry); err != nil {
		t.Fatal(err)
	}
	job := matchingLocalRecheckDueJob(t, ctx, fixture, recheckID)
	args, err := json.Marshal(persistence.MatchingLocalRecheckDueArgs{RecheckID: recheckID, DueAt: retry})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET args=?::jsonb,scheduled_at=? WHERE id=?`, string(args), retry, job.ID); err != nil {
		t.Fatal(err)
	}
	dispatchMatchingLocalRecheck(t, ctx, fixture, runner, recheckID)
	var retryFetchID int64
	if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND (args->>'recheck_id')::uuid=?
		AND (args->>'due')::timestamptz=? ORDER BY id DESC LIMIT 1`,
		persistence.MatchingLocalRecheckFetchJobKind, recheckID, retry).Scan(ctx, &retryFetchID); err != nil {
		t.Fatal(err)
	}
	retryFetch := executeMatchingLocalRecheckFetch(t, ctx, fixture, runner, retryFetchID)
	executeMatchingLocalRecheckSettlement(t, ctx, fixture, runner, recheckID, retryFetch.Due)
}

// driveMatchingLocalRecheckHandoff executes the production two-phase flow:
// dispatch on matching-local-recheck, retrieval on the captured provider queue,
// then scoring/settlement back on matching-local-recheck.
func driveMatchingLocalRecheckHandoff(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, runner *service.MatchingLocalRecheckService, recheckID uuid.UUID,
) {
	t.Helper()
	dispatchMatchingLocalRecheck(t, ctx, fixture, runner, recheckID)
	fetchJobID := matchingLocalRecheckFetchJob(t, ctx, fixture, recheckID)
	fetchArgs := executeMatchingLocalRecheckFetch(t, ctx, fixture, runner, fetchJobID)
	executeMatchingLocalRecheckSettlement(t, ctx, fixture, runner, recheckID, fetchArgs.Due)
}

// driveBlockedMatchingLocalRecheckHandoff proves a provider wait occupies only
// the provider queue: the retrieval blocks in HTTP while another exact delivery
// completes without duplicating the retrieval or continuation.
func driveBlockedMatchingLocalRecheckHandoff(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, runner *service.MatchingLocalRecheckService,
	recheckID uuid.UUID, entered <-chan struct{}, release chan<- struct{}, whileBlocked func(),
) {
	t.Helper()
	dispatchMatchingLocalRecheck(t, ctx, fixture, runner, recheckID)
	dueJob := matchingLocalRecheckDueJob(t, ctx, fixture, recheckID)
	fetchJobID := matchingLocalRecheckFetchJob(t, ctx, fixture, recheckID)
	fetchArgs := matchingLocalRecheckFetchArgs(t, ctx, fixture, fetchJobID)
	setMatchingRiverJobRunning(t, ctx, fixture.database, fetchJobID)
	fetched := make(chan error, 1)
	go func() {
		fetched <- NewMatchingLocalRecheckFetchWorker(runner).Work(ctx, &river.Job[persistence.MatchingLocalRecheckFetchArgs]{
			JobRow: &rivertype.JobRow{ID: fetchJobID, Attempt: 1}, Args: fetchArgs,
		})
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatalf("provider retrieval did not start before deadline: %v", ctx.Err())
	}
	dispatched := make(chan error, 1)
	go func() {
		dispatched <- NewMatchingLocalRecheckDueWorker(runner).Work(ctx, dueJob)
	}()
	select {
	case err := <-dispatched:
		if err != nil {
			t.Fatalf("dispatch while the provider is blocked: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("matching-local-recheck dispatch stayed blocked behind provider retrieval")
	}
	var fetchCount, settlementCount int
	if err := fixture.database.NewRaw(`SELECT
		(SELECT count(*) FROM river_job WHERE kind=? AND (args->>'recheck_id')::uuid=?),
		(SELECT count(*) FROM river_job WHERE kind=? AND (args->>'recheck_id')::uuid=?)`,
		persistence.MatchingLocalRecheckFetchJobKind, recheckID,
		persistence.MatchingLocalRecheckSettlementJobKind, recheckID).Scan(ctx, &fetchCount, &settlementCount); err != nil {
		t.Fatalf("count blocked provider handoffs: %v", err)
	}
	if fetchCount != 1 || settlementCount != 0 {
		t.Fatalf("blocked provider created fetch=%d settlement=%d handoffs; want exactly one active retrieval and no continuation", fetchCount, settlementCount)
	}
	if whileBlocked != nil {
		whileBlocked()
	}
	close(release)
	if err := <-fetched; err != nil {
		t.Fatalf("execute provider retrieval: %v", err)
	}
	if whileBlocked != nil {
		var count int
		if err := fixture.database.NewRaw(`SELECT count(*) FROM matching_local_recheck_handoff WHERE recheck_id=?`,
			recheckID).Scan(ctx, &count); err != nil || count != 0 {
			t.Fatalf("stale fetch stored evidence: count=%d, err=%v", count, err)
		}
		return
	}
	executeMatchingLocalRecheckSettlement(t, ctx, fixture, runner, recheckID, fetchArgs.Due)
}

func dispatchMatchingLocalRecheck(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, runner *service.MatchingLocalRecheckService, recheckID uuid.UUID) {
	t.Helper()
	if err := NewMatchingLocalRecheckDueWorker(runner).Work(ctx, matchingLocalRecheckDueJob(t, ctx, fixture, recheckID)); err != nil {
		t.Fatalf("dispatch Local matching recheck: %v", err)
	}
}

func matchingLocalRecheckDueJob(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, recheckID uuid.UUID) *river.Job[persistence.MatchingLocalRecheckDueArgs] {
	t.Helper()
	var id int64
	var raw []byte
	if err := fixture.database.NewRaw(`SELECT id,args FROM river_job WHERE kind=? AND args->>'recheck_id'=? ORDER BY id DESC LIMIT 1`,
		persistence.MatchingLocalRecheckDueJobKind, recheckID.String()).Scan(ctx, &id, &raw); err != nil {
		t.Fatalf("read exact Local recheck due job: %v", err)
	}
	var args persistence.MatchingLocalRecheckDueArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatal(err)
	}
	return &river.Job[persistence.MatchingLocalRecheckDueArgs]{JobRow: &rivertype.JobRow{ID: id, Attempt: 1}, Args: args}
}

func matchingLocalRecheckFetchJob(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, recheckID uuid.UUID) int64 {
	t.Helper()
	var job struct {
		ID    int64  `bun:"id"`
		Queue string `bun:"queue"`
	}
	if err := fixture.database.NewRaw(`SELECT id,queue FROM river_job
		WHERE kind=? AND (args->>'recheck_id')::uuid=? ORDER BY id LIMIT 1`,
		persistence.MatchingLocalRecheckFetchJobKind, recheckID).Scan(ctx, &job); err != nil {
		t.Fatalf("read dispatched provider retrieval: %v", err)
	}
	if job.Queue != persistence.MusicBrainzFetchQueue {
		t.Fatalf("provider retrieval queued on %q, want a MusicBrainz provider queue", job.Queue)
	}
	return job.ID
}

func executeMatchingLocalRecheckFetch(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, runner *service.MatchingLocalRecheckService, jobID int64,
) persistence.MatchingLocalRecheckFetchArgs {
	t.Helper()
	args := matchingLocalRecheckFetchArgs(t, ctx, fixture, jobID)
	setMatchingRiverJobRunning(t, ctx, fixture.database, jobID)
	if err := NewMatchingLocalRecheckFetchWorker(runner).Work(ctx, &river.Job[persistence.MatchingLocalRecheckFetchArgs]{
		JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1}, Args: args,
	}); err != nil {
		t.Fatalf("execute provider retrieval: %v", err)
	}
	return args
}

func executeMatchingLocalRecheckSettlement(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, runner *service.MatchingLocalRecheckService,
	recheckID uuid.UUID, due time.Time,
) {
	t.Helper()
	var settlementJobID int64
	if err := fixture.database.NewRaw(`SELECT id FROM river_job
		WHERE kind=? AND (args->>'recheck_id')::uuid=? AND (args->>'due')::timestamptz=?
		ORDER BY id DESC LIMIT 1`,
		persistence.MatchingLocalRecheckSettlementJobKind, recheckID, due).Scan(ctx, &settlementJobID); err != nil {
		t.Fatalf("read Local matching recheck settlement: %v", err)
	}
	settlementArgs := matchingLocalRecheckSettlementArgs(t, ctx, fixture, settlementJobID)
	setMatchingRiverJobRunning(t, ctx, fixture.database, settlementJobID)
	if err := NewMatchingLocalRecheckSettlementWorker(runner).Work(ctx, &river.Job[persistence.MatchingLocalRecheckSettlementArgs]{
		JobRow: &rivertype.JobRow{ID: settlementJobID, Attempt: 1}, Args: settlementArgs,
	}); err != nil {
		t.Fatalf("execute Local matching recheck settlement: %v", err)
	}
}

func matchingLocalRecheckFetchArgs(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, jobID int64) persistence.MatchingLocalRecheckFetchArgs {
	t.Helper()
	var raw string
	if err := fixture.database.NewRaw(`SELECT args::text FROM river_job WHERE id=?`, jobID).Scan(ctx, &raw); err != nil {
		t.Fatalf("read provider retrieval arguments: %v", err)
	}
	var args persistence.MatchingLocalRecheckFetchArgs
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatalf("decode provider retrieval arguments: %v", err)
	}
	return args
}

func matchingLocalRecheckSettlementArgs(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, jobID int64) persistence.MatchingLocalRecheckSettlementArgs {
	t.Helper()
	var raw string
	if err := fixture.database.NewRaw(`SELECT args::text FROM river_job WHERE id=?`, jobID).Scan(ctx, &raw); err != nil {
		t.Fatalf("read settlement arguments: %v", err)
	}
	var args persistence.MatchingLocalRecheckSettlementArgs
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatalf("decode settlement arguments: %v", err)
	}
	return args
}

// verifyMatchingLocalRecheckWitnessStale proves a changed comparison input did
// not decide the old retrieval: the obligation stays due with its exact veto.
func verifyMatchingLocalRecheckWitnessStale(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, recheckID uuid.UUID, due time.Time,
) {
	t.Helper()
	var stored struct {
		State string    `bun:"state"`
		Next  time.Time `bun:"next_recheck_at"`
	}
	if err := fixture.database.NewRaw(`SELECT state,next_recheck_at FROM matching_local_recheck WHERE id=?`, recheckID).
		Scan(ctx, &stored); err != nil {
		t.Fatalf("read stale-witness Local matching recheck: %v", err)
	}
	if stored.State != "waiting" || !stored.Next.Equal(due) {
		t.Fatalf("stale-witness Local matching recheck state=%q due=%s; want waiting at the unchanged due %s", stored.State, stored.Next, due)
	}
	var vetoSources, attempts int
	if err := fixture.database.NewRaw(`SELECT
		(SELECT count(*) FROM matching_local_recheck_source WHERE recheck_id=?),
		(SELECT count(*) FROM track_publication_attempt)`, recheckID).Scan(ctx, &vetoSources, &attempts); err != nil {
		t.Fatalf("read stale-witness Local matching recheck veto: %v", err)
	}
	if vetoSources == 0 || attempts != 0 {
		t.Fatalf("stale-witness Local matching recheck veto sources=%d publication attempts=%d; want a retained veto and no attempt", vetoSources, attempts)
	}
}

// verifyMatchingLocalRecheckPostponed proves a terminal provider classification
// advanced only the due time and kept the exact cleanup veto intact.
func verifyMatchingLocalRecheckPostponed(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, recheckID uuid.UUID, delay time.Duration,
) {
	t.Helper()
	var stored struct {
		State string    `bun:"state"`
		Next  time.Time `bun:"next_recheck_at"`
	}
	if err := fixture.database.NewRaw(`SELECT state,next_recheck_at FROM matching_local_recheck WHERE id=?`, recheckID).
		Scan(ctx, &stored); err != nil {
		t.Fatalf("read postponed Local matching recheck: %v", err)
	}
	if stored.State != "waiting" {
		t.Fatalf("postponed Local matching recheck state=%q, want waiting", stored.State)
	}
	remaining := time.Until(stored.Next)
	if remaining < delay-time.Minute || remaining > delay+time.Minute {
		t.Fatalf("postponed Local matching recheck for %s, want about %s", remaining, delay)
	}
	var vetoSources, attempts int
	if err := fixture.database.NewRaw(`SELECT
		(SELECT count(*) FROM matching_local_recheck_source WHERE recheck_id=?),
		(SELECT count(*) FROM track_publication_attempt)`, recheckID).Scan(ctx, &vetoSources, &attempts); err != nil {
		t.Fatalf("read postponed Local matching recheck veto: %v", err)
	}
	if vetoSources == 0 || attempts != 0 {
		t.Fatalf("postponed Local matching recheck veto sources=%d publication attempts=%d; want a retained veto and no attempt", vetoSources, attempts)
	}
}

func verifyManualLocalDecisionBeforeFallbackApply(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture,
	fallback *captureLocalFallbackCommit, receipt persistence.MatchingLocalPreview, deliveryErr error,
) {
	t.Helper()
	if fallback.commit.GroupID == uuid.Nil {
		t.Fatal("automatic Local fallback was never calculated")
	}
	if !errors.Is(fallback.applyErr, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("old automatic Local fallback apply after the manual decision = %v; want %v",
			fallback.applyErr, persistence.ErrIncomingMatchConflict)
	}
	if receipt.LocalReleaseID == nil || len(receipt.ConfirmedSources) == 0 {
		t.Fatalf("manual Local decision did not commit a layout: %+v", receipt)
	}
	if receipt.GroupID != fallback.commit.GroupID || receipt.ProviderReleaseID != fallback.commit.ProviderReleaseID {
		t.Fatalf("manual Local decision saved a different target: group=%s release=%s; want group=%s release=%s",
			receipt.GroupID, receipt.ProviderReleaseID, fallback.commit.GroupID, fallback.commit.ProviderReleaseID)
	}
	var authority persistence.IncomingGroupMatchingAuthority
	if err := fixture.database.NewRaw(`SELECT group_id,mode,revision FROM incoming_group_matching_authority WHERE group_id=?`,
		fallback.commit.GroupID).Scan(ctx, &authority); err != nil {
		t.Fatalf("read matching authority after the manual decision: %v", err)
	}
	if authority.Mode != "manual" || authority.Revision != receipt.AuthorityRevision {
		t.Fatalf("matching authority after the manual decision = %+v; want manual revision %d", authority, receipt.AuthorityRevision)
	}
	for _, source := range receipt.ConfirmedSources {
		var method string
		if err := fixture.database.NewRaw(`SELECT source.decision_method FROM track_source source
			JOIN release_track position ON position.track_id=source.track_id
			WHERE source.id=? AND source.media_variant_id=? AND position.id=? AND position.release_id=?`,
			source.TrackSourceID, source.MediaVariantID, source.PositionID, *receipt.LocalReleaseID).
			Scan(ctx, &method); err != nil || method != "manual" {
			t.Fatalf("confirmed manual source %s = %q, %v; want the preserved manual association", source.TrackSourceID, method, err)
		}
		var automatic int
		if err := fixture.database.NewRaw(`SELECT count(*) FROM track_source WHERE media_variant_id=? AND decision_method<>'manual'`,
			source.MediaVariantID).Scan(ctx, &automatic); err != nil || automatic != 0 {
			t.Fatalf("automatic source associations after the manual decision = %d, %v; want none", automatic, err)
		}
	}
	var persisted struct {
		Rechecks          int   `bun:"rechecks"`
		Sources           int   `bun:"sources"`
		Admissions        int   `bun:"admissions"`
		AppliedOperations int   `bun:"applied_operations"`
		Reconciled        int64 `bun:"reconciled"`
	}
	if err := fixture.database.NewRaw(`SELECT
		(SELECT count(*) FROM matching_local_recheck) AS rechecks,
		(SELECT count(*) FROM matching_local_recheck_source) AS sources,
		(SELECT count(*) FROM scan_pipeline_match_admission WHERE group_id=? AND generation=?) AS admissions,
		(SELECT count(*) FROM operation WHERE input_snapshot->>'group_id'=? AND stage='local_fallback_applied') AS applied_operations,
		(SELECT reconciled_generation FROM incoming_matching_generation WHERE group_id=?) AS reconciled`,
		fallback.commit.GroupID, fallback.commit.ObservedRequestGeneration,
		fallback.commit.GroupID.String(), fallback.commit.GroupID).Scan(ctx, &persisted); err != nil {
		t.Fatalf("read automatic Local fallback persistence: %v", err)
	}
	if persisted.Rechecks != 0 || persisted.Sources != 0 || persisted.Admissions != 0 || persisted.AppliedOperations != 0 {
		t.Fatalf("stale automatic Local fallback persisted rechecks=%d sources=%d admissions=%d operations=%d",
			persisted.Rechecks, persisted.Sources, persisted.Admissions, persisted.AppliedOperations)
	}
	if persisted.Reconciled >= fallback.commit.ObservedRequestGeneration {
		t.Fatalf("stale automatic Local fallback acknowledged generation %d (reconciled=%d)",
			fallback.commit.ObservedRequestGeneration, persisted.Reconciled)
	}
	var snooze *river.JobSnoozeError
	if !errors.As(deliveryErr, &snooze) {
		t.Fatalf("stale automatic Local fallback delivery = %v; want the deferred snooze boundary", deliveryErr)
	}
}

func deliverLateMusicBrainzEvaluation(t *testing.T, ctx context.Context, db *bun.DB, client *river.Client[*sql.Tx], runID uuid.UUID,
	provider *ProviderFetchWorker, matching *MatchingEvaluationWorker, calculation *CurrentArtistCalculationWorker,
) {
	t.Helper()
	// This single-release fixture has one provider request per acquisition phase.
	for range 16 {
		var operationID uuid.UUID
		var jobID int64
		var kind string
		if err := db.NewRaw(`SELECT pending.operation_id,j.id,j.kind FROM (
				SELECT o.id AS operation_id,o.river_job_id FROM matching_provider_dependency d
				JOIN operation o ON o.id=d.request_id WHERE d.parent_run_id=? AND d.terminal_outcome IS NULL
				UNION ALL
				SELECT run_id,river_job_id FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL
			) pending JOIN river_job j ON j.id=pending.river_job_id
			ORDER BY pending.operation_id=?,j.id DESC LIMIT 1`, runID, runID, runID).Scan(ctx, &operationID, &jobID, &kind); err != nil {
			t.Fatalf("read next MusicBrainz delivery: %v", err)
		}
		if kind != (service.ProviderFetchOperationArgs{}).Kind() {
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=attempt+1,attempted_at=clock_timestamp()
				WHERE id=? AND state IN ('available','scheduled')`, jobID); err != nil {
				t.Fatal(err)
			}
		}
		row, err := client.JobGet(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		switch kind {
		case (service.ProviderFetchOperationArgs{}).Kind():
			err = runProviderDelivery(t, ctx, db, client, provider, &river.Job[service.ProviderFetchOperationArgs]{
				JobRow: row, Args: service.ProviderFetchOperationArgs{OperationID: operationID},
			})
		case (service.MatchingEvaluationOperationArgs{}).Kind():
			workCtx, admissionErr := WithMusicBrainzDelivery(ctx, db, client, row)
			if admissionErr != nil {
				t.Fatal(admissionErr)
			}
			err = matching.Work(workCtx, &river.Job[service.MatchingEvaluationOperationArgs]{
				JobRow: row, Args: service.MatchingEvaluationOperationArgs{OperationID: runID},
			})
		case (persistence.CurrentArtistCalculationJobArgs{}).Kind():
			if err := calculation.Work(ctx, &river.Job[persistence.CurrentArtistCalculationJobArgs]{
				JobRow: row, Args: persistence.CurrentArtistCalculationJobArgs{OperationID: runID},
			}); err != nil {
				t.Fatalf("calculate late MusicBrainz evaluation: %v", err)
			}
			return
		default:
			t.Fatalf("unexpected MusicBrainz delivery %q", kind)
		}
		if errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
			// Follow only the committed owner selected by the next iteration.
			var moved bool
			if err := db.NewRaw(`SELECT state='completed' AND jsonb_exists(metadata,'mb_successor')
				FROM river_job WHERE id=?`, jobID).Scan(ctx, &moved); err != nil || !moved {
				t.Fatalf("delivery %d deferred without successor: %v", jobID, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("deliver %s job %d: %v", kind, jobID, err)
		}
	}
	t.Fatalf("MusicBrainz run %s did not reach calculation", runID)
}

func verifyLocalFirstPublication(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, client persistence.RiverInserter, groupID uuid.UUID, generation int64) {
	t.Helper()
	db := fixture.database
	candidates := persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(client).
		WithAutomaticAlbumPublicationScorer(service.ScorePublicationMatchingLayoutCapture)
	var applyID uuid.UUID
	if err := db.NewRaw(`SELECT (catalog_apply_receipt->>'operation_id')::uuid FROM incoming_matching_generation
		WHERE group_id=? AND requested_generation=?`,
		groupID, generation).Scan(ctx, &applyID); err != nil {
		t.Fatalf("read first Local admission: %v", err)
	}
	delivery := scheduledAutomaticAlbumDelivery(t, ctx, db, applyID)
	if err := candidates.ResolveCatalogSelection(ctx, groupID, generation); err != nil {
		t.Fatalf("replay Local selection: %v", err)
	}
	var preserved bool
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM publication_automatic_album)=1
		AND NOT EXISTS (SELECT FROM matching_local_recheck)
		AND EXISTS (SELECT FROM incoming_matching_generation g
			JOIN scan_pipeline_match_admission a ON a.group_id=g.group_id
			JOIN publication_automatic_album album ON album.apply_operation_id=(g.catalog_apply_receipt->>'operation_id')::uuid
			WHERE g.group_id=? AND a.generation=? AND album.apply_operation_id=? AND album.local_layout IS NOT NULL
			AND (a.run_id=album.apply_operation_id OR EXISTS (SELECT 1 FROM scan_pipeline_publication p
				WHERE p.parent_operation_id=a.run_id AND p.operation_id=album.apply_operation_id))
			AND g.catalog_apply_receipt->>'code'='local'
			AND (g.catalog_apply_receipt->>'generation')::bigint=a.generation
			AND (g.catalog_apply_receipt->>'local_release_id')::uuid=album.release_id)`,
		groupID, generation, applyID).Scan(ctx, &preserved); err != nil || !preserved {
		t.Fatalf("replay must preserve one Local grant and its admission without a recheck: preserved=%t err=%v", preserved, err)
	}
	album, err := fixture.setup.ReadPublicationAutoAlbumDelivery(ctx, applyID, delivery)
	if err != nil || album == nil || album.ApplyOperationID != applyID || len(album.Scope) != 1 ||
		!slices.Equal(album.Scope[0].WorkIDs, []uuid.UUID{fixture.work.ID}) {
		t.Fatalf("read original Local grant after replay: %+v, %v", album, err)
	}
	position := album.Scope[0].PositionID
	snapshot, err := fixture.setup.ReadLibraryFirstPublicationContext(ctx, album.ReleaseID, position)
	if err != nil || snapshot == nil || len(snapshot.Sources) != 1 {
		t.Fatalf("read first Local publication source: %+v, %v", snapshot, err)
	}
	if err := fixture.setup.VerifyAutomaticAlbumPrerequisites(ctx, *album, position, snapshot.Sources[0].Selection); err != nil {
		t.Fatalf("first publication rejected Local grant without recheck: %v", err)
	}
}

func scheduledAutomaticAlbumDelivery(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID) uuid.UUID {
	t.Helper()
	var delivery uuid.UUID
	err := db.NewRaw(`SELECT (job.args->>'delivery')::uuid FROM scan_pipeline_album album
		JOIN river_job job ON job.id=album.job_id WHERE album.apply_operation_id=? AND job.kind=?`,
		applyID, (persistence.PublicationAutoAlbumArgs{}).Kind()).Scan(ctx, &delivery)
	if err != nil || delivery == uuid.Nil {
		t.Fatalf("read scheduled automatic album delivery: %s, %v", delivery, err)
	}
	return delivery
}

// Keep the real queued FIRST alive across the provider fetch and settlement.
// The returned function checks the postponement before returning that same job.
func admitLocalFirstForRecheck(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, runner *service.MatchingLocalRecheckService,
	publications *service.LibraryPublications, coordinator *publication.Coordinator, client persistence.RiverInserter,
	album persistence.PublicationAutoAlbumRequest, position, recheck uuid.UUID,
) func(time.Time) {
	t.Helper()
	db := fixture.database
	var source uuid.UUID
	if err := db.NewRaw(`SELECT s.id FROM release_track p JOIN track_source s ON s.track_id=p.track_id
		JOIN matching_local_recheck_source h ON h.media_variant_id=s.media_variant_id
		WHERE p.id=? AND h.recheck_id=? AND h.work_id=? AND NOT s.selected AND s.decision_method='automatic'`,
		position, recheck, album.PositionWorkIDs(position)[0]).Scan(ctx, &source); err != nil {
		t.Fatalf("read unselected Local source: %v", err)
	}
	if err := fixture.settings.Set(ctx, settings.LRCLIBEnabledKey, "false"); err != nil {
		t.Fatal(err)
	}
	if err := publications.AdmitAutomaticAlbum(ctx, album); !errors.Is(err, service.ErrAutomaticAlbumPrerequisitesPending) {
		t.Fatalf("dispatch Local positions: %v", err)
	}
	args := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: album.ApplyOperationID, Delivery: album.Delivery, PositionID: position}
	var execution persistence.AutomaticAlbumJobExecution
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
		WHERE kind=? AND args->>'apply_operation_id'=? AND args->>'delivery'=? AND args->>'position_id'=?
		RETURNING id,attempt,attempted_at`, args.Kind(), album.ApplyOperationID.String(), album.Delivery.String(), position.String()).
		Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	worker := NewAutomaticAlbumPositionWorker(publications, fixture.setup, nil)
	job := &river.Job[persistence.AutomaticAlbumPositionArgs]{
		JobRow: &rivertype.JobRow{ID: execution.ID, Attempt: execution.Attempt, AttemptedAt: execution.AttemptedAt}, Args: args,
	}
	if len(album.Scope) == 1 {
		for _, lock := range []struct {
			query string
			id    uuid.UUID
			late  bool
		}{
			{`SELECT source_sha256 FROM media_variant WHERE source_sha256=(SELECT media_variant_id FROM track_source WHERE id=?) FOR UPDATE`, source, false},
			{`SELECT id FROM matching_local_recheck WHERE id=? FOR UPDATE`, recheck, false},
			// Only the selection proof locks this row, after the River insert.
			{`SELECT work_id FROM matching_local_recheck_source WHERE recheck_id=? FOR UPDATE`, recheck, true},
		} {
			probe := worker
			inserter := &abortLocalAlbumAdmission{RiverInserter: client, positionID: position}
			if lock.late {
				observed := service.NewLibraryPublications(fixture.setup, fixture.registry, inserter,
					tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}).
					WithPublicationCoordinator(coordinator).WithPublicationCommands(matchingRecheckHashCommands{})
				probe = NewAutomaticAlbumPositionWorker(observed, fixture.setup, nil)
			}
			err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, lock.query, lock.id); err != nil {
					return err
				}
				bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				err := probe.Work(bounded, job)
				var retry deliverySnooze
				var pg *pgconn.PgError
				if !errors.As(err, &retry) || !errors.Is(retry.reason, service.ErrAutomaticAlbumCurrentInputsChanged) ||
					!errors.As(retry.reason, &pg) || pg.Code != "55P03" {
					return fmt.Errorf("expected NOWAIT retry, got %v", err)
				}
				if lock.late && (!inserter.selectedInAdmission || !strings.Contains(pg.Message, "matching_local_recheck_source")) {
					return fmt.Errorf("expected recheck source contention after selection and enqueue, got %v", err)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("busy %s: %v", lock.query, err)
			}
			var intact bool
			if err := db.NewRaw(`SELECT NOT s.selected AND NOT p.done
				AND NOT EXISTS (SELECT FROM track_publication_attempt)
				AND NOT EXISTS (SELECT FROM publication_source_hold)
				AND NOT EXISTS (SELECT FROM river_job WHERE kind=?)
				FROM track_source s, publication_automatic_album_position p WHERE s.id=? AND p.position_job_id=?`,
				(publication.TrackArgs{}).Kind(), source, execution.ID).Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("busy FIRST consumed work or leaked admission: %v", err)
			}
		}
	}
	if err := worker.Work(ctx, job); err != nil {
		t.Fatalf("admit Local FIRST: %v", err)
	}

	if len(album.Scope) > 1 {
		consumed, err := fixture.setup.ReadAutomaticAlbumConsumedPositions(ctx, album.ApplyOperationID, album.Delivery)
		if err != nil || !slices.Equal(consumed, []uuid.UUID{position}) {
			t.Fatalf("consumed Local positions=%v, want only %s: %v", consumed, position, err)
		}
	}

	var operation uuid.UUID
	var jobID int64
	snapshot := func() string {
		t.Helper()
		var state string
		if err := db.NewRaw(`SELECT o.id,j.id,jsonb_build_array(o,a,h,j,s,outcome,
			(SELECT to_jsonb(g) FROM publication_automatic_album g WHERE g.apply_operation_id=outcome.apply_operation_id),
			(SELECT jsonb_agg(id ORDER BY id) FROM river_job WHERE kind IN (?,?,?,?)))::text
			FROM track_publication_attempt a JOIN operation o ON o.id=a.operation_id
			JOIN river_job j ON j.id=o.river_job_id JOIN publication_source_hold h ON h.operation_id=o.id
			JOIN automatic_publication_outcome outcome ON outcome.publication_operation_id=o.id
			JOIN track_source s ON s.id=? AND s.media_variant_id=h.media_variant_id AND s.selected
			JOIN metadata_edition e ON e.release_id=outcome.release_id AND e.position_id IS NULL AND e.admitted
			WHERE a.position_id=? AND a.phase='queued' AND a.expected_generation IS NULL
			AND o.state='queued' AND o.stage='queued' AND j.kind=? AND j.queue=?
			AND a.frozen_inputs->>'source_authority_mode'='automatic'
			AND a.current_first_scope->>'association_id'=s.id::text AND h.work_id=?
			AND a.current_first_scope->'local_selection'->>'recheck_id'=?
			AND outcome.apply_operation_id=? AND outcome.position_id=a.position_id AND outcome.state='admitted'
			AND (SELECT count(*) FROM track_publication_attempt)=1 AND NOT EXISTS (SELECT FROM track_publication)
			AND (SELECT count(*) FROM river_job WHERE kind=?)=1
			AND (EXISTS (SELECT FROM publication_automatic_album WHERE apply_operation_id=?))=?
			AND NOT EXISTS (SELECT FROM matching_local_recheck_publication WHERE recheck_id=?)`,
			args.Kind(), (persistence.PublicationAutoAlbumArgs{}).Kind(), (publication.TrackArgs{}).Kind(), (publication.AssetsArgs{}).Kind(),
			source, position, (publication.TrackArgs{}).Kind(), publication.PreparationQueue, album.PositionWorkIDs(position)[0], recheck.String(), album.ApplyOperationID,
			(publication.TrackArgs{}).Kind(), album.ApplyOperationID, len(album.Scope) > 1, recheck).Scan(ctx, &operation, &jobID, &state); err != nil {
			t.Fatalf("read committed automatic Local FIRST: %v", err)
		}
		return state
	}
	before := snapshot()
	if len(album.Scope) == 1 {
		verifyQueuedLocalFirstSelection(t, ctx, db, album, position, source, recheck, operation, jobID)
	}
	return func(due time.Time) {
		t.Helper()
		next := matchingLocalRecheckDueJob(t, ctx, fixture, recheck)
		for pass := range 2 {
			if pass == 1 {
				executeMatchingLocalRecheckSettlement(t, ctx, fixture, runner, recheck, due)
			}
			var waiting bool
			if err := db.NewRaw(`SELECT state='waiting' AND next_recheck_at=? AND next_recheck_at>now()+interval '59 minutes'
				AND NOT EXISTS (SELECT FROM matching_local_recheck_handoff WHERE recheck_id=r.id)
				AND (SELECT count(*) FROM matching_local_recheck_source WHERE recheck_id=r.id)=?
				FROM matching_local_recheck r WHERE id=?`, next.Args.DueAt, len(album.Scope), recheck).Scan(ctx, &waiting); err != nil || !waiting {
				t.Fatalf("late MusicBrainz settlement %d lost the deferred recheck: %v", pass, err)
			}
			if snapshot() != before {
				t.Fatalf("late MusicBrainz settlement %d changed the admitted FIRST or dispatched more work", pass)
			}
		}

		if err := fixture.settings.Set(ctx, settings.PublicationAutoCompleteAlbumsKey, "false"); err != nil {
			t.Fatal(err)
		}
		var attemptedAt time.Time
		if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
			WHERE id=? RETURNING attempted_at`, jobID).Scan(ctx, &attemptedAt); err != nil {
			t.Fatal(err)
		}
		executor := service.NewPublicationExecutor(fixture.setup, fixture.registry,
			tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH},
			coordinator, uuid.New(), matchingRecheckHashCommands{}).WithPreparedCandidateInserter(client)
		worker := NewPublicationWorker(executor, nil)
		job := &river.Job[publication.TrackArgs]{
			JobRow: &rivertype.JobRow{ID: jobID, Queue: publication.PreparationQueue, State: rivertype.JobStateRunning, Attempt: 1, AttemptedAt: &attemptedAt},
			Args:   publication.TrackArgs{OperationID: operation},
		}
		for pass := range 2 {
			if err := worker.Work(ctx, job); err != nil {
				t.Fatalf("return Local FIRST delivery %d: %v", pass, err)
			}
			var returned bool
			if err := db.NewRaw(`SELECT o.state='failed' AND o.stage=? AND NOT s.selected
				AND EXISTS (SELECT FROM automatic_publication_outcome WHERE apply_operation_id=? AND position_id=?
					AND state='superseded' AND publication_operation_id IS NULL)
				AND NOT EXISTS (SELECT FROM track_publication_attempt)
				AND NOT EXISTS (SELECT FROM track_publication)
				AND NOT EXISTS (SELECT FROM publication_source_hold WHERE operation_id=o.id)
				AND NOT EXISTS (SELECT FROM operation_tool_read_hold WHERE operation_id=o.id)
				AND NOT EXISTS (SELECT FROM publication_namespace_reservation WHERE position_id=?)
				AND NOT EXISTS (SELECT FROM publication_automatic_album WHERE apply_operation_id=?)
				AND (SELECT count(*) FROM river_job WHERE kind=?)=1
				AND (SELECT count(*) FROM river_job WHERE kind=?)=1
				FROM operation o JOIN track_source s ON s.id=?
				JOIN matching_local_recheck_source h ON h.media_variant_id=s.media_variant_id
				JOIN matching_local_recheck r ON r.id=h.recheck_id AND r.state='waiting' AND r.next_recheck_at=?
				WHERE o.id=? AND r.id=?`, persistence.CurrentFirstPublicationReturnedStage, album.ApplyOperationID, position,
				position, album.ApplyOperationID, (publication.TrackArgs{}).Kind(), (persistence.PublicationAutoAlbumArgs{}).Kind(),
				source, next.Args.DueAt, operation, recheck).Scan(ctx, &returned); err != nil || !returned {
				t.Fatalf("delivery %d did not return only its Local selection and keep the recheck protected: %v", pass, err)
			}
		}
	}
}

const insertLocalCurrentDuringReview = `INSERT INTO track_publication(position_id,epoch,generation,relative_path,
	ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at,source_sha256,source_probe_result_id)
	SELECT ?,?,?,'published-while-reviewing.flac','{}','{}','{}','{}',1,clock_timestamp(),probe.source_sha256,probe.id
	FROM track_source link JOIN media_probe_result probe ON probe.source_sha256=link.media_variant_id
	JOIN source_analysis_step step ON step.success_probe_result_id=probe.id
	WHERE link.id=? AND step.work_id=? AND step.step='probe'`

func verifyQueuedLocalFirstSelection(
	t *testing.T, ctx context.Context, db *bun.DB, album persistence.PublicationAutoAlbumRequest,
	position, source, recheck, operation uuid.UUID, jobID int64,
) {
	t.Helper()
	// Each rollback restores the original admission, including PostgreSQL row
	// versions. The control proves that the same queued delivery can release it.
	runProbe := func(name string, change func(bun.Tx)) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := tx.Rollback(); err != nil {
				t.Fatalf("%s: rollback: %v", name, err)
			}
		}()
		if change != nil {
			change(tx)
		}
		if err := persistence.ReleaseQueuedLocalFirstSelectionsForTest(ctx, tx, album.OutputEpoch); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var selected bool
		if err := tx.NewRaw(`SELECT selected FROM track_source WHERE id=?`, source).Scan(ctx, &selected); err != nil || selected != (change != nil) {
			t.Fatalf("%s: selected=%t: %v", name, selected, err)
		}
	}
	changeOne := func(tx bun.Tx, name, query string, args ...any) {
		t.Helper()
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("%s: changed %d rows, want one: %v", name, n, err)
		}
	}
	probe := func(name, query string, args ...any) {
		t.Helper()
		runProbe(name, func(tx bun.Tx) { changeOne(tx, name, query, args...) })
	}
	runProbe("untouched FIRST", nil)
	probe("no selection proof", `UPDATE track_publication_attempt SET current_first_scope=current_first_scope-'local_selection'
		WHERE operation_id=?`, operation)
	probe("same source selected again", `UPDATE track_source SET selected=true WHERE id=? AND selected`, source)
	for _, kind := range []string{"location", "work"} {
		probe("later "+kind+" hold", `UPDATE publication_source_lifecycle SET revision=revision+1
			WHERE identity_kind=? AND identity_id IN (SELECT CASE WHEN ?='work' THEN work_id ELSE source_location_id END
				FROM publication_source_hold WHERE operation_id=?)`, kind, kind, operation)
	}
	probe("changed track revision", `UPDATE manual_track_revision SET revision=revision+1
		WHERE track_id=(SELECT track_id FROM track_source WHERE id=?)`, source)
	probe("new owner revision", `UPDATE publication_owner_revision SET revision=revision+1 WHERE position_id=?`, position)
	probe("already selected at fallback", `UPDATE matching_local_recheck
		SET incumbent_snapshot=jsonb_set(incumbent_snapshot,'{sources,0,track_source_selected}','true')
		WHERE id=? AND incumbent_snapshot#>>'{sources,0,track_source_id}'=?`, recheck, source.String())
	runProbe("shared track", func(tx bun.Tx) {
		sibling := uuid.New()
		evidence := func(shared bool) string {
			t.Helper()
			var state string
			if err := tx.NewRaw(`SELECT jsonb_build_array(e,p,a,o.revision,m.revision,s.selected,s.xmin::text,
				(SELECT jsonb_agg(t ORDER BY t.position_id) FROM metadata_edition_track t WHERE t.decision_id=e.decision_id))::text
				FROM track_publication_attempt a JOIN release_track p ON p.id=a.position_id
				JOIN metadata_edition e ON e.release_id=p.release_id AND e.position_id IS NULL AND e.admitted
				JOIN metadata_edition_track pair ON pair.decision_id=e.decision_id AND pair.position_id=p.id
				JOIN publication_owner_revision o ON o.position_id=p.id
				JOIN manual_track_revision m ON m.track_id=p.track_id
				JOIN track_source s ON s.track_id=p.track_id AND s.id=? AND s.selected
				WHERE a.operation_id=? AND p.id=?
				AND a.current_first_scope#>>'{local_selection,owner_revision}'=o.revision::text
				AND a.current_first_scope#>>'{local_selection,track_revision}'=m.revision::text
				AND a.current_first_scope#>>'{local_selection,source_version}'=s.xmin::text
				AND (EXISTS (SELECT FROM release_track WHERE id=? AND release_id=p.release_id AND track_id=p.track_id))=?
				AND NOT EXISTS (SELECT FROM metadata_edition_track WHERE position_id=?)
				AND NOT EXISTS (SELECT FROM metadata_edition_fresh WHERE position_id=?)`,
				source, operation, position, sibling, shared, sibling, sibling).Scan(ctx, &state); err != nil {
				t.Fatalf("read FIRST evidence and edition with shared=%t: %v", shared, err)
			}
			return state
		}
		before := evidence(false)
		// Share the track only after the new position has its own freshness marker.
		changeOne(tx, "insert sibling", `WITH unbound AS (INSERT INTO local_track(id) VALUES (gen_random_uuid()) RETURNING id)
			INSERT INTO release_track(id,release_id,medium,position,track_id)
			SELECT ?,p.release_id,p.medium,p.position+1,u.id FROM release_track p CROSS JOIN unbound u WHERE p.id=?`, sibling, position)
		if err := persistence.SyncMetadataPositionsForTest(ctx, tx, []uuid.UUID{sibling}, nil); err != nil {
			t.Fatal(err)
		}
		changeOne(tx, "share track", `UPDATE release_track SET track_id=(SELECT track_id FROM release_track WHERE id=?)
			WHERE id=? AND EXISTS (SELECT FROM metadata_edition_fresh WHERE position_id=?)`, position, sibling, sibling)
		if err := persistence.SyncMetadataPositionsForTest(ctx, tx, nil, []uuid.UUID{sibling}); err != nil {
			t.Fatal(err)
		}
		if evidence(true) != before {
			t.Fatal("sharing the track changed the accepted edition or original FIRST evidence")
		}
	})
	const foreignHold = `INSERT INTO operation_source_work_hold(operation_id,work_id)
		SELECT o.id,h.work_id FROM publication_source_hold h JOIN operation o ON o.id<>h.operation_id
		WHERE h.operation_id=? ORDER BY o.id LIMIT 1`
	probe("foreign work hold", foreignHold, operation)
	probe("CURRENT appeared", insertLocalCurrentDuringReview, position, album.OutputEpoch, uuid.New(), source, album.PositionWorkIDs(position)[0])
	probe("install endpoint", `INSERT INTO publication_install_endpoint(epoch,operation_id,permit_kind,endpoint_kind,endpoint_value,endpoint_digest)
		SELECT epoch,operation_id,'ordinary','position',position_id::text,sha256(convert_to(position_id::text,'UTF8'))
		FROM track_publication_attempt WHERE operation_id=?`, operation)
	probe("previous delivery outcome unknown", `UPDATE river_job SET attempt=1,attempted_at=now() WHERE id=?`, jobID)

	// The uncommitted hold is invisible to NOT EXISTS. Only the FK's KEY
	// SHARE on the work can stop the return before the next snapshot.
	other, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback() }()
	if _, err := other.ExecContext(ctx, foreignHold, operation); err != nil {
		t.Fatal(err)
	}
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return persistence.ReleaseQueuedLocalFirstSelectionsForTest(ctx, tx, album.OutputEpoch)
	})
	var busy *pgconn.PgError
	if !errors.As(err, &busy) || busy.Code != "55P03" || !strings.Contains(busy.Message, "source_analysis_work") {
		t.Fatalf("concurrent work hold did not fence the return: %v", err)
	}
}

func verifyLocalAlbumCanAdmitDuringOutage(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture,
	client persistence.RiverInserter, jobID int64, album persistence.PublicationAutoAlbumRequest, artistMBID string,
) {
	t.Helper()
	verifyLocalAlbumManualSourceReview(t, ctx, fixture, client, album)
	injected := errors.New("roll back lyrics enrollment after real River insert")
	inserter := &abortLocalAlbumAdmission{RiverInserter: client, abort: injected}
	publications := service.NewLibraryPublications(fixture.setup, fixture.registry, inserter,
		tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}).
		WithPublicationCommands(matchingRecheckHashCommands{})
	worker := NewPublicationAutoAlbumWorker(fixture.setup, publications)
	setMatchingRiverJobRunning(t, ctx, fixture.database, jobID)
	job := &river.Job[persistence.PublicationAutoAlbumArgs]{
		JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1},
		Args:   persistence.PublicationAutoAlbumArgs{ApplyOperationID: album.ApplyOperationID, Delivery: album.Delivery},
	}
	// Roll back after proving the real lyrics prerequisite reached enqueue. This
	// preserves the no-CURRENT baseline needed by the MusicBrainz recheck below.
	if err := worker.Work(ctx, job); !errors.Is(err, injected) || inserter.inserts != 1 {
		preview, previewErr := publications.PreviewFirst(ctx, album.ReleaseID, album.Scope[0].PositionID)
		t.Fatalf("Local album did not reach first publication admission during the outage: inserts=%d err=%v; preview=%+v err=%v",
			inserter.inserts, err, preview, previewErr)
	}
	verifyCurrentLocalAlbumSelectsUnselectedSource(t, ctx, fixture, client, album, inserter.lookup)
	if err := fixture.settings.Set(ctx, settings.MatchingPairThresholdKey, "1"); err != nil {
		t.Fatal(err)
	}
	if err := publications.AdmitAutomaticAlbum(ctx, album); err != nil || inserter.inserts != 1 {
		t.Fatalf("stale Local threshold reached publication enqueue: inserts=%d err=%v", inserter.inserts, err)
	}
	if _, err := fixture.database.NewRaw(`DELETE FROM app_setting WHERE setting_name=?`, settings.MatchingPairThresholdKey).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	providerArtistID := uuid.New()
	result, err := fixture.database.NewRaw(testpostgres.ResolvedBindingSQL("artist", `WITH artist AS (
		INSERT INTO provider_artist(id,provider_id,provider_key,name)
		SELECT ?,id,?,'Fixture Artist' FROM provider WHERE code='musicbrainz' RETURNING id,provider_id,binding_provider_key
	), binding_destination AS (
		SELECT artist.provider_id,artist.id AS entity_id,credit.artist_id AS local_id,'manual'::text AS method,
			NULL::text AS decision_origin,artist.binding_provider_key FROM artist
		JOIN release_artist credit ON credit.release_id=? AND credit.position=0
	)`),
		providerArtistID, artistMBID, album.ReleaseID).Exec(ctx)
	if err != nil {
		t.Fatalf("link the existing primary artist to MusicBrainz: %v", err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("link the existing primary artist to MusicBrainz: rows=%d err=%v", rows, err)
	}
	if err := worker.Work(ctx, job); !errors.Is(err, injected) || inserter.inserts != 2 {
		t.Fatalf("linked artist without a complete discography must reach publication admission: inserts=%d err=%v",
			inserter.inserts, err)
	}
	if request, err := fixture.setup.ReadPublicationAutoAlbumDelivery(ctx, album.ApplyOperationID, album.Delivery); err != nil || request == nil {
		t.Fatalf("rolled-back publication lost its album delivery: request=%+v err=%v", request, err)
	}
	var providerJobs int
	if err := fixture.database.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?`,
		"publication_album_discography_v1", album.ApplyOperationID.String()).Scan(ctx, &providerJobs); err != nil || providerJobs != 0 {
		t.Fatalf("publication must not wait for discography: jobs=%d err=%v", providerJobs, err)
	}
	if _, err := fixture.database.NewRaw(`DELETE FROM provider_local_artist WHERE provider_artist_id=?`, providerArtistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
}

func verifyLocalAlbumManualSourceReview(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, client persistence.RiverInserter, album persistence.PublicationAutoAlbumRequest) {
	t.Helper()
	db := fixture.database
	pos := album.Scope[0].PositionID
	var associationID uuid.UUID
	var selected bool
	var origin string
	if err := db.NewRaw(`SELECT source.id,source.selected,source.decision_origin FROM track_source source
		JOIN release_track position ON position.track_id=source.track_id WHERE position.id=? AND source.decision_method='automatic'`, pos).
		Scan(ctx, &associationID, &selected, &origin); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE track_source SET selected=true,decision_method='manual',decision_origin=NULL WHERE id=?`, associationID); err != nil {
		t.Fatal(err)
	}
	publications := service.NewLibraryPublications(fixture.setup, fixture.registry, client,
		tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH})
	decisionFor := func(reason persistence.ScanPipelinePublicationManualReason) *service.AutomaticAlbumManualDecision {
		t.Helper()
		var decision *service.AutomaticAlbumManualDecision
		err := publications.AdmitAutomaticAlbum(ctx, album)
		if !errors.As(err, &decision) || decision.Failure != (persistence.ScanPipelinePublicationManualFailure{
			Reason: reason, ReleaseID: album.ReleaseID, PositionID: pos,
		}) {
			t.Fatalf("first album lost exact manual decision for %s: %v", reason, err)
		}
		return decision
	}
	sourceDecision := decisionFor(persistence.ScanPipelineAutomaticAlbumManualSourceRequired)
	assertNoPrerequisiteWork := func() {
		t.Helper()
		var bare bool
		if err := db.NewRaw(`SELECT NOT jsonb_path_exists(scope,'$[*].prerequisites')
			AND NOT jsonb_path_exists(scope,'$[*].first_lyrics_lookup')
			AND NOT jsonb_path_exists(scope,'$[*].first_cover_demand')
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p WHERE p.apply_operation_id=album.apply_operation_id)
			AND NOT EXISTS (SELECT 1 FROM river_job job WHERE job.args->>'apply_operation_id'=album.apply_operation_id::text AND job.kind IN (?, ?, ?))
			FROM publication_automatic_album album WHERE apply_operation_id=?`,
			(persistence.AutomaticAlbumFirstLyricsArgs{}).Kind(),
			(persistence.AutomaticAlbumFirstCoverArgs{}).Kind(), (persistence.AutomaticAlbumPositionArgs{}).Kind(), album.ApplyOperationID).
			Scan(ctx, &bare); err != nil || !bare {
			t.Fatalf("blocked first album created prerequisite state or work: untouched=%t error=%v", bare, err)
		}
	}
	assertNoPrerequisiteWork()
	var oldJobID int64
	if err := db.NewRaw(`SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, album.ApplyOperationID).Scan(ctx, &oldJobID); err != nil {
		t.Fatal(err)
	}
	for _, malformed := range []persistence.ScanPipelinePublicationManualFailure{
		{Reason: "made_up", ReleaseID: album.ReleaseID, PositionID: pos},
		{Reason: sourceDecision.Failure.Reason, ReleaseID: album.ReleaseID, PositionID: uuid.New()},
	} {
		forged := *sourceDecision
		forged.Failure = malformed
		if settled, err := publications.SettleAutomaticAlbumManualDecision(ctx, &forged); settled || !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			t.Fatalf("malformed decision consumed the request: settled=%t err=%v", settled, err)
		}
	}
	assertManualSettlement := func(decision *service.AutomaticAlbumManualDecision) {
		t.Helper()
		if settled, err := publications.SettleAutomaticAlbumManualDecision(ctx, decision); err != nil || !settled {
			t.Fatalf("unchanged blocker was not settled: %t, %v", settled, err)
		}
		var exact bool
		if err := db.NewRaw(`SELECT completed_at IS NOT NULL AND NOT failed
			AND manual_failure_reason=? AND manual_failure_release_id=? AND manual_failure_position_id=?
			AND artwork_failure_reason IS NULL AND lyrics_failure_release_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album request WHERE request.apply_operation_id=album.apply_operation_id)
			FROM scan_pipeline_album album WHERE apply_operation_id=?`,
			decision.Failure.Reason, album.ReleaseID, pos, album.ApplyOperationID).Scan(ctx, &exact); err != nil || !exact {
			t.Fatalf("manual settlement lost its kind or exact target: %t, %v", exact, err)
		}
		// Restore the fixture to exercise a second decision on the same live
		// matching grant without changing the album eligibility evidence.
		rawScope, err := json.Marshal(album.Scope)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO publication_automatic_album
			(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout) VALUES (?,?,?,?,?::jsonb,?::jsonb)`,
			album.ApplyOperationID, album.Delivery, album.OutputEpoch, album.ReleaseID, string(rawScope), string(album.LocalLayout)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE scan_pipeline_album SET completed_at=NULL,manual_failure_reason=NULL,
			manual_failure_release_id=NULL,manual_failure_position_id=NULL WHERE apply_operation_id=?`, album.ApplyOperationID); err != nil {
			t.Fatal(err)
		}
	}
	assertReconsider := func(decision *service.AutomaticAlbumManualDecision) {
		t.Helper()
		if settled, err := publications.SettleAutomaticAlbumManualDecision(ctx, decision); err != nil || settled {
			t.Fatalf("repaired or changed blocker consumed the grant: %t, %v", settled, err)
		}
		var wake int64
		if err := db.NewRaw(`SELECT job.id FROM scan_pipeline_album album JOIN river_job job ON job.id=album.job_id
			WHERE album.apply_operation_id=? AND album.completed_at IS NULL AND NOT album.failed AND album.manual_failure_reason IS NULL
			AND job.kind=? AND job.args->>'delivery'=?`, album.ApplyOperationID, (persistence.PublicationAutoAlbumArgs{}).Kind(), album.Delivery.String()).
			Scan(ctx, &wake); err != nil || wake == oldJobID {
			t.Fatalf("manual decision changed without a fresh dispatcher wake: job=%d, %v", wake, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE scan_pipeline_album SET job_id=? WHERE apply_operation_id=?`, oldJobID, album.ApplyOperationID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, wake); err != nil {
			t.Fatal(err)
		}
	}
	verifyOverlappingManualSettlementSeesSourceRepair(t, ctx, fixture, client, sourceDecision, associationID, selected, origin, oldJobID)
	assertManualSettlement(sourceDecision)
	published := uuid.New()
	if _, err := db.ExecContext(ctx, insertLocalCurrentDuringReview,
		pos, album.OutputEpoch, published, associationID, fixture.work.ID); err != nil {
		t.Fatal(err)
	}
	assertReconsider(sourceDecision) // A publication committed before settlement outranks manual review.
	var preserved uuid.UUID
	if err := db.NewRaw(`DELETE FROM track_publication WHERE position_id=? AND epoch=? RETURNING generation`,
		pos, album.OutputEpoch).Scan(ctx, &preserved); err != nil || preserved != published {
		t.Fatalf("manual reconsideration altered the published generation: %s, %v", preserved, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE track_source SET selected=?,decision_method='automatic',decision_origin=? WHERE id=?`, selected, origin, associationID); err != nil {
		t.Fatal(err)
	}
	assertReconsider(sourceDecision)

	// A successful probe with unusable media facts is different from a
	// pending probe, even when the pending step retains that old result ID.
	workID := album.PositionWorkIDs(pos)[0]
	var probeID uuid.UUID
	var goodProbe string
	if err := db.NewRaw(`SELECT v.id,v.ffprobe_json::text FROM source_analysis_step step
		JOIN media_probe_result v ON v.id=step.success_probe_result_id
		WHERE step.work_id=? AND step.step='probe' AND step.state='succeeded'`, workID).Scan(ctx, &probeID, &goodProbe); err != nil {
		t.Fatal(err)
	}
	setProbe := func(probe string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE media_probe_result SET ffprobe_json=?::jsonb WHERE id=?`, probe, probeID); err != nil {
			t.Fatal(err)
		}
	}
	badProbe := `{"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","sample_rate":"0","channels":0}],"format":{"format_name":"mp3"}}`
	setProbe(badProbe)
	unusableDecision := decisionFor(persistence.ScanPipelineAutomaticAlbumManualSourceRequired)
	assertNoPrerequisiteWork()
	setProbeState := func(state string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state=? WHERE work_id=? AND step='probe'`, state, workID); err != nil {
			t.Fatal(err)
		}
	}
	setProbeState("pending")
	if err := publications.AdmitAutomaticAlbum(ctx, album); !errors.Is(err, service.ErrAutomaticAlbumCurrentSourcePending) {
		t.Fatalf("pending probe with a prior unusable result: %v", err)
	}
	assertReconsider(unusableDecision)
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET success_probe_result_id=NULL
		WHERE work_id=? AND step='probe'`, workID); err != nil {
		t.Fatal(err)
	}
	if err := publications.AdmitAutomaticAlbum(ctx, album); !errors.Is(err, service.ErrAutomaticAlbumCurrentSourcePending) {
		t.Fatalf("missing probe result was treated as unusable: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET success_probe_result_id=?
		WHERE work_id=? AND step='probe'`, probeID, workID); err != nil {
		t.Fatal(err)
	}
	setProbeState("succeeded")
	setProbe(goodProbe)
	assertReconsider(unusableDecision)
	setProbe(badProbe)
	assertManualSettlement(decisionFor(persistence.ScanPipelineAutomaticAlbumManualSourceRequired))
	setProbe(goodProbe)
}

func verifyCurrentLocalAlbumSelectsUnselectedSource(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, client persistence.RiverInserter, album persistence.PublicationAutoAlbumRequest, lookup persistence.AutomaticAlbumFirstLyricsArgs) {
	t.Helper()
	db := fixture.database
	var oldScope string
	if err := db.NewRaw(`SELECT scope::text FROM publication_automatic_album WHERE apply_operation_id=?`, album.ApplyOperationID).Scan(ctx, &oldScope); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_first_lyrics_result(position_id,lookup_key,outcome)
		VALUES (?,?,'not_found')`, lookup.PositionID, lookup.LookupKey); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("roll back current FIRST after selecting the source")
	inserter := &abortLocalAlbumAdmission{RiverInserter: client, abortTrack: injected, positionID: lookup.PositionID}
	publications := service.NewLibraryPublications(fixture.setup, fixture.registry, inserter,
		tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}).
		WithPublicationCommands(matchingRecheckHashCommands{})
	if err := publications.AdmitAutomaticAlbum(ctx, album); !errors.Is(err, service.ErrAutomaticAlbumPrerequisitesPending) {
		t.Fatalf("current exact lyrics did not unblock local FIRST: %v", err)
	}
	args := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: album.ApplyOperationID, Delivery: album.Delivery, PositionID: lookup.PositionID}
	var execution persistence.AutomaticAlbumJobExecution
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
		WHERE kind=? AND args->>'apply_operation_id'=? AND args->>'position_id'=?
		RETURNING id,attempt,attempted_at`, args.Kind(), args.ApplyOperationID.String(), args.PositionID.String()).
		Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	if err := publications.AdmitAutomaticAlbumPosition(ctx, args, execution); !errors.Is(err, injected) || !inserter.selectedInAdmission {
		t.Fatalf("unselected source was not selected inside current admission: selected=%t, err=%v", inserter.selectedInAdmission, err)
	}
	var selectedAfterRollback bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM track_source source JOIN release_track position ON position.track_id=source.track_id
		WHERE position.id=? AND source.selected)`, lookup.PositionID).Scan(ctx, &selectedAfterRollback); err != nil || selectedAfterRollback {
		t.Fatalf("failed admission left a selected source: %t, %v", selectedAfterRollback, err)
	}
	// Keep the fallback snapshot unchanged. An intervening selection belongs
	// to somebody else even when the automatic grant still names that source.
	var source uuid.UUID
	if err := db.NewRaw(`UPDATE track_source s SET selected=true FROM release_track p
		WHERE p.id=? AND s.track_id=p.track_id AND NOT s.selected RETURNING s.id`, lookup.PositionID).Scan(ctx, &source); err != nil {
		t.Fatal(err)
	}
	inserter.abortTrack = nil
	inserter.preselected = true
	var pg *pgconn.PgError
	if err := publications.AdmitAutomaticAlbumPosition(ctx, args, execution); !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != "reject_preselected_without_proof" {
		t.Fatalf("expected a FIRST attempt without selection ownership: %v", err)
	}
	if ready, err := fixture.setup.ReadAutomaticAlbumReadyPosition(ctx, args, execution); err != nil || ready == nil {
		t.Fatalf("rolled-back FIRST lost the original ready position: %v", err)
	}
	var intact bool
	if err := db.NewRaw(`SELECT selected
		AND NOT EXISTS (SELECT FROM track_publication_attempt)
		AND NOT EXISTS (SELECT FROM publication_source_hold)
		AND NOT EXISTS (SELECT FROM operation WHERE kind='publish_track_v1')
		AND NOT EXISTS (SELECT FROM river_job WHERE kind IN (?,?))
		AND (SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?)=1
		AND (SELECT count(*) FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?)=1
		FROM track_source WHERE id=?`, (publication.TrackArgs{}).Kind(), (publication.AssetsArgs{}).Kind(),
		(persistence.PublicationAutoAlbumArgs{}).Kind(), args.ApplyOperationID.String(), args.Kind(), args.ApplyOperationID.String(), source).
		Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("rolled-back FIRST lost the preselection or left extra work: %v", err)
	}
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE track_source SET selected=false WHERE id=?`, []any{source}},
		{`DELETE FROM publication_first_lyrics_result WHERE position_id=?`, []any{lookup.PositionID}},
		{`UPDATE publication_automatic_album SET scope=?::jsonb WHERE apply_operation_id=?`, []any{oldScope, album.ApplyOperationID}},
		{`DELETE FROM publication_automatic_album_position WHERE apply_operation_id=? AND position_id=? AND position_job_id=?`,
			[]any{album.ApplyOperationID, lookup.PositionID, execution.ID}},
		{`DELETE FROM river_job WHERE id=?`, []any{execution.ID}},
	} {
		if _, err := db.ExecContext(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}
}

type abortLocalAlbumAdmission struct {
	persistence.RiverInserter
	abort               error
	inserts             int
	lookup              persistence.AutomaticAlbumFirstLyricsArgs
	abortTrack          error
	positionID          uuid.UUID
	selectedInAdmission bool
	preselected         bool
}

func (inserter *abortLocalAlbumAdmission) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	result, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return result, err
	}
	switch typed := args.(type) {
	case persistence.AutomaticAlbumFirstLyricsArgs:
		inserter.inserts++
		inserter.lookup = typed
		return result, inserter.abort
	case publication.AssetsArgs, publication.TrackArgs:
		if inserter.preselected {
			// Fail at the attempt insert, after the scope is assembled. Both
			// this constraint and the enqueue roll back with the admission.
			_, err := tx.ExecContext(ctx, `ALTER TABLE track_publication_attempt ADD CONSTRAINT reject_preselected_without_proof
				CHECK (current_first_scope->>'association_id' IS NULL OR jsonb_exists(current_first_scope,'local_selection')) NOT VALID`)
			return result, err
		}
		if inserter.positionID != uuid.Nil {
			if result == nil || result.Job == nil {
				return nil, errors.New("missing River job for Local FIRST")
			}
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM track_source source
				JOIN release_track position ON position.track_id=source.track_id
				WHERE position.id=$1 AND source.selected AND source.decision_method='automatic')
				AND EXISTS (SELECT FROM river_job WHERE id=$2 AND kind=$3)`, inserter.positionID, result.Job.ID, args.Kind()).
				Scan(&inserter.selectedInAdmission); err != nil {
				return nil, err
			}
			return result, inserter.abortTrack
		}
		return result, nil
	default:
		return result, nil
	}
}
