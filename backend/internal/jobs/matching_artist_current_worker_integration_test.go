//go:build integration

package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	localcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/local"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type currentArtistAcquisitionScenario struct {
	wireOnly, notFit, emptyCatalog, independentAnalysis, recoveredRecording, supersededApply bool
	recordingOutage                                                                          bool
	lateLocal, autoPublish                                                                   bool
	headerRetry                                                                              string
}

func TestMatchingCanonicalArtistAcquisitionDispatchesCurrentCalculationPostgreSQL(t *testing.T) {
	runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{lateLocal: true, autoPublish: true})
}

func TestMatchingCurrentArtistIgnoresHistoricalRecordingWaveFailurePostgreSQL(t *testing.T) {
	runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{recoveredRecording: true})
}

func TestCurrentArtistRecordingOutageAfterAck(t *testing.T) {
	runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{recordingOutage: true})
}

func TestMatchingReleaseHeaderExplicitRetryPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"cached", "retried_child", "fetched", "exhausted"} {
		t.Run(outcome, func(t *testing.T) {
			runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{headerRetry: outcome})
		})
	}
}

func TestMatchingCanonicalArtistCardNotFitReviewPostgreSQL(t *testing.T) {
	runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{notFit: true})
}

func TestMatchingCanonicalArtistEmptyCatalogReviewPostgreSQL(t *testing.T) {
	runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{emptyCatalog: true})
}

func TestMatchingCanonicalArtistWireOnlyRefreshPreviewApplyPostgreSQL(t *testing.T) {
	runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{wireOnly: true, lateLocal: true})
}

func TestMatchingCurrentArtistApplyCannotOverwriteNewerResultPostgreSQL(t *testing.T) {
	runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{wireOnly: true, supersededApply: true})
}

func TestMatchingIndependentPendingAnalysisPublicationPostgreSQL(t *testing.T) {
	runCurrentArtistAcquisition(t, currentArtistAcquisitionScenario{wireOnly: true, independentAnalysis: true})
}

func runCurrentArtistAcquisition(t *testing.T, options currentArtistAcquisitionScenario) {
	t.Parallel()
	wireOnly, notFit, emptyCatalog, independentAnalysis := options.wireOnly, options.notFit, options.emptyCatalog, options.independentAnalysis
	var fixture analysisDispatchFixture
	if independentAnalysis || options.autoPublish {
		audio, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
		if err != nil {
			t.Fatal(err)
		}
		fixture = newAnalysisDispatchFixtureWithMetadataBytes(t, audio)
	} else {
		fixture = newAnalysisDispatchFixtureWithMetadata(t)
	}
	fixture.useArtistRouteMetadata()
	database := fixture.database
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const artistID = "33333333-3333-4333-8333-333333333333"
	const editionMBID = "00000001-4444-4444-8444-000000000001"
	const browseEdition = "00000002-4444-4444-8444-000000000002"
	const recordingID = "66666666-6666-4666-8666-666666666666"
	const secondRecordingID = "66666666-6666-4666-8666-666666666667"
	const unselectedRecordingID = "66666666-6666-4666-8666-666666666668"
	const unselectedEdition = "0000000b-4444-4444-8444-00000000000b"
	wantRecordingIDs := []string{recordingID}
	if !wireOnly {
		wantRecordingIDs = append(wantRecordingIDs, secondRecordingID)
	}
	var requestMu sync.Mutex
	var artistSearches int
	const catalogSize = 11
	var browseOffsets []int
	var artistSearchEmpty atomic.Bool
	var providerRequests atomic.Int64
	// Reuse one successful retry to exercise a fully covered browse without another database.
	fullBrowse := options.headerRetry == "cached"
	probe := options.headerRetry == "retried_child"
	var browseFailures, probeRequests atomic.Int64
	var firstRecordingUnavailable atomic.Bool
	firstRecordingUnavailable.Store(options.recoveredRecording || options.recordingOutage)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/ws/2/recording" && r.URL.Query().Get("release") == browseEdition:
			if fullBrowse {
				_, _ = fmt.Fprintf(w, `{"recording-count":2,"recording-offset":0,"recordings":[
					{"id":%q,"title":"Fixture Track","length":null,"genres":[],"isrcs":[],"relations":[],"artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}]},
					{"id":%q,"title":"Unrelated Track","length":null,"genres":[],"isrcs":[],"relations":[],"artist-credit":[]}]}`, recordingID, artistID, secondRecordingID)
				return
			}
			// A partial page must leave both exact lookup obligations intact.
			_, _ = fmt.Fprint(w, `{"recording-count":2,"recording-offset":0,"recordings":[]}`)
		case strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/recording/"+recordingID:
			probeRequests.Add(1)
			if firstRecordingUnavailable.Load() {
				http.Error(w, "provider diagnostic should not be shown", http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Fixture Track","releases":[],"artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}]}`, recordingID, artistID)
		case strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/recording/"+secondRecordingID && !wireOnly:
			_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Unrelated Track","releases":[],"artist-credit":[]}`, secondRecordingID)
		case strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/artist/"+artistID:
			name := "Fixture Artist"
			if notFit {
				name = "Completely Different Performer"
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"name":%q,"sort-name":%q,"genres":[]}`, artistID, name, name)
		case strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/artist" && r.URL.Query().Get("query") == `(artist:"Fixture Artist" OR artist:"fixture artist")`:
			requestMu.Lock()
			artistSearches++
			requestMu.Unlock()
			if artistSearchEmpty.Load() {
				_, _ = w.Write([]byte(`{"count":0,"offset":0,"created":"2026-01-02T00:00:00Z","artists":[]}`))
				return
			}
			name := "Fixture Artist"
			if !notFit {
				name = "Contradictory Search Name"
			}
			_, _ = fmt.Fprintf(w, `{"count":1,"offset":0,"created":"2026-01-01T00:00:00Z","artists":[{"id":%q,"name":%q,"disambiguation":"fixture","unknown_artist_field":"preserve-artist-search"}]}`, artistID, name)
		case strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/release" && r.URL.Query().Get("artist") == artistID:
			offset := 0
			if _, err := fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &offset); err != nil {
				t.Errorf("parse artist browse offset %q: %v", r.URL.Query().Get("offset"), err)
			}
			limit := 0
			if _, err := fmt.Sscanf(r.URL.Query().Get("limit"), "%d", &limit); err != nil {
				t.Errorf("parse artist browse limit %q: %v", r.URL.Query().Get("limit"), err)
			}
			requestMu.Lock()
			browseOffsets = append(browseOffsets, offset)
			requestMu.Unlock()
			if limit != 100 || offset != 0 {
				t.Errorf("artist browse requested offset=%d limit=%d; want offset 0 with limit 100", offset, limit)
			}
			if emptyCatalog {
				_, _ = fmt.Fprintf(w, `{"release-count":0,"release-offset":%d,"releases":[]}`, offset)
				return
			}
			var releases strings.Builder
			for index := 1; index <= catalogSize; index++ {
				if index > 1 {
					releases.WriteByte(',')
				}
				releaseID := fmt.Sprintf("%08x-4444-4444-8444-%012x", index, index)
				fmt.Fprintf(&releases, `{"id":%q,"title":"Fixture Release %03d","date":"2001","disambiguation":"sparse catalog entry","unknown_release_field":"preserve-release-%03d"}`, releaseID, index, index)
			}
			_, _ = fmt.Fprintf(w, `{"release-count":%d,"release-offset":%d,"releases":[%s],"unknown_browse_field":"preserve-artist-release-browse-%d"}`, catalogSize, offset, releases.String(), offset)
		case strings.HasPrefix(strings.TrimSuffix(r.URL.Path, "/"), "/ws/2/release/"):
			releaseID := strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/"), "/ws/2/release/")
			if releaseID != editionMBID {
				const unrelatedArtistID = "77777777-7777-4777-8777-777777777777"
				if releaseID == browseEdition && !wireOnly {
					_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Unrelated Release","artist-credit":[{"name":"Unrelated Artist","artist":{"id":%q,"name":"Unrelated Artist"}}],"media":[{"position":1,"track-count":2,"track-offset":0,"tracks":[{"id":"55555555-5555-4555-8555-555555555556","number":"1","position":1,"title":"Alternate Track","recording":{"id":%q,"title":"Alternate Track"}},{"id":"55555555-5555-4555-8555-555555555557","number":"2","position":2,"title":"Unrelated Track","recording":{"id":%q,"title":"Unrelated Track"}}]}]}`, releaseID, unrelatedArtistID, recordingID, secondRecordingID)
					return
				}
				if releaseID == unselectedEdition {
					_, _ = fmt.Fprintf(w, `{"id":%q,"title":"ZZZZZZ","artist-credit":[{"name":"QQQQ","artist":{"id":"88888888-8888-4888-8888-888888888888","name":"QQQQ"}}],"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"55555555-5555-4555-8555-555555555558","number":"1","position":1,"title":"Unselected Track","recording":{"id":%q,"title":"Unselected Track"}}]}]}`, releaseID, unselectedRecordingID)
					return
				}
				_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Unrelated Release","artist-credit":[{"name":"Unrelated Artist","artist":{"id":%q,"name":"Unrelated Artist"}}],"media":[]}`, releaseID, unrelatedArtistID)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"title":"Fixture Album","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist"}}],"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"55555555-5555-4555-8555-555555555555","number":"1","position":1,"title":"Fixture Track","recording":{"id":"66666666-6666-4666-8666-666666666666","title":"Fixture Track","artist-credit":[{"name":"Fixture Artist","artist":{"id":%q,"name":"Fixture Artist","genres":[]}}]}}]}]}`, releaseID, artistID, artistID)
		default:
			t.Errorf("unexpected MusicBrainz request: %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer server.Close()

	repository := persistence.NewSetupManagerRepository(database)
	registry := settings.New(persistence.NewSettingsRepository(database), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatalf("save MusicBrainz test endpoint: %v", err)
	}
	cache := persistence.NewProviderCacheRepository(database)
	httpClient := &http.Client{Timeout: 5 * time.Second}
	var outageAttempts atomic.Int64
	if probe || options.recordingOutage {
		httpClient.Transport = testArchiveTransport(func(r *http.Request) (*http.Response, error) {
			if options.recordingOutage && strings.TrimSuffix(r.URL.Path, "/") == "/ws/2/recording/"+recordingID && outageAttempts.Add(1) < 3 {
				return nil, syscall.ECONNRESET
			}
			if probe && r.URL.Path == "/ws/2/recording" && r.URL.Query().Get("release") == browseEdition {
				browseFailures.Add(1)
				return nil, syscall.ECONNRESET
			}
			return http.DefaultTransport.RoundTrip(r)
		})
	}
	factory := service.NewProviderFactory(registry, nil, nil, httpClient, nil)
	fetch := service.NewProviderFetchService(registry, factory, cache)
	operations := service.NewOperations(repository)
	providerWorker := NewProviderFetchWorker(fetch, operations)
	applyWorker := NewMatchingApplyWorker(repository, operations)
	grouping := persistence.NewIncomingGroupingRepository(database)
	groups := service.NewIncomingGroups(grouping)
	inserter := &incomingMatchingReconcileInserterSlot{}
	platform := tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}
	publications := service.NewLibraryPublications(repository, registry, inserter, platform)
	client, listenerPool, err := PrepareWithWorkers(ctx, fixture.databaseURL, database.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &MatchingEvaluationWorker{})
		river.AddWorker(workers, &CurrentArtistCalculationWorker{})
		river.AddWorker(workers, applyWorker)
		river.AddWorker(workers, providerWorker)
		river.AddWorker(workers, NewProviderArtistCardWorker(fetch))
		river.AddWorker(workers, &PublicationAutoAlbumWorker{})
		river.AddWorker(workers, NewAutomaticAlbumPositionWorker(publications, repository, groups))
		river.AddWorker(workers, &AutomaticAlbumFirstCoverWorker{})
		river.AddWorker(workers, &LibraryEditionArtworkWorker{})
		river.AddWorker(workers, &LibraryArtistPhotoWorker{})
		river.AddWorker(workers, &PublicationAssetWorker{})
		river.AddWorker(workers, &PublicationWorker{})
		river.AddWorker(workers, &matchingReconciliationRegistrationWorker{})
	})
	if err != nil {
		t.Fatalf("prepare River with matching and provider workers: %v", err)
	}
	t.Cleanup(listenerPool.Close)
	inserter.inserter = client
	operations = service.NewOperationsWithRiver(repository, client)
	repository.SetRiverInserter(client)
	providerWorker.operations = operations
	applyWorker.operations = operations

	// Use source-analysis output to form the real staged group, as production
	// matching does; no hand-written source rows or provider graph fixtures.
	analysis := fixture.startWithMetadata(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *analysis.RiverJobID)
	var remainder, localEdition uuid.UUID
	wantMembers := 1
	if independentAnalysis {
		// The lower-priority edition can place both files, MusicBrainz only one.
		remainder = addLocalFallbackRemainder(t, ctx, fixture, "2")
		wantMembers = 2
		localEdition = createMatchingLocalEdition(t, ctx, database, "Local Album",
			&service.LocalProviderEdition{CatalogNumber: "LOCAL-ONLY-17"}, "Fixture Tracks", "ZZZZ").ID
	} else if options.lateLocal {
		localEdition = createMatchingLocalEdition(t, ctx, database, "Local Album", nil, "Fixture Tracks").ID
	}
	// Stop the analysis fixture's River client so it cannot claim the provider
	// and matching deliveries driven manually below. The helper is idempotent,
	// so the fixture can still stop the client and close the pool in cleanup.
	stopRiverClient(t, fixture.client)
	prepareMatchingPublicationAdmissionFixture(t, ctx, fixture)
	if err := groups.Refresh(ctx); err != nil {
		t.Fatalf("refresh groups from analyzed source: %v", err)
	}
	groupSnapshot, err := groups.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(groupSnapshot.Groups) != 1 || len(groupSnapshot.Groups[0].Members) != wantMembers {
		t.Fatalf("staged groups = %+v; want one ready group with %d members", groupSnapshot.Groups, wantMembers)
	}
	group := groupSnapshot.Groups[0]
	corrected := wireOnly && options.lateLocal
	if corrected {
		// Freeze the post-return state before admission. Composition stays
		// manual while the next automatic search owns revision two.
		if _, err := database.ExecContext(ctx, `UPDATE incoming_group SET manual=true WHERE id=?`, group.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.ExecContext(ctx, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision)
			VALUES (?,'automatic',2) ON CONFLICT (group_id) DO UPDATE SET mode='automatic',revision=2`, group.ID); err != nil {
			t.Fatal(err)
		}
	}
	var assertPendingAnalysis func()
	if independentAnalysis {
		assertPendingAnalysis = prepareIndependentPendingAnalysis(t, ctx, fixture)
		assertPendingAnalysis()
	}
	if independentAnalysis || options.autoPublish {
		if err := fixture.settings.Set(ctx, settings.PublicationAutoCompleteAlbumsKey, "true"); err != nil {
			t.Fatal(err)
		}
	}
	var groupingEpoch int64
	if err := database.NewRaw(`SELECT revision FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &groupingEpoch); err != nil {
		t.Fatal(err)
	}

	// The reconciliation event is dispatched and claimed through its real
	// persistence fences before automatic admission.
	fetch = fetch.WithDurableOperations(repository, client)
	providerWorker.fetch = fetch
	inventory := persistence.NewSourceInventoryRepository(database)
	var event persistence.IncomingMatchingReconcileEvent
	if err := database.NewSelect().Model(&event).Where("reason = ?", "analysis_success").Order("created_at ASC").Order("id ASC").Limit(1).Scan(ctx); err != nil {
		t.Fatalf("read source-analysis reconciliation event: %v", err)
	}
	if err := inventory.DispatchPendingMatchingReconciliations(ctx, client); err != nil {
		t.Fatalf("dispatch source-analysis reconciliation event: %v", err)
	}
	eventPtr, err := inventory.GetIncomingMatchingReconciliationEvent(ctx, event.ID)
	if err != nil || eventPtr == nil || eventPtr.RegisteredJobID == nil {
		t.Fatalf("read dispatched reconciliation event: event=%+v err=%v", eventPtr, err)
	}
	event = *eventPtr
	eventEpoch, claimed, err := inventory.ClaimIncomingMatchingReconciliationDelivery(ctx, event.ID, *event.RegisteredJobID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim source-analysis reconciliation event: claimed=%v err=%v", claimed, err)
	}

	artistSearch, err := fetch.PrepareOperation(ctx, "artist_search", `(artist:"Fixture Artist" OR artist:"fixture artist")`, 0, 1, false)
	if err != nil {
		t.Fatalf("prepare initial artist search: %v", err)
	}
	queryDescriptor := append(json.RawMessage(nil), artistSearch.InputSnapshot...)
	parentID := uuid.New()
	parent := &persistence.Operation{ID: parentID, Kind: (service.MatchingEvaluationOperationArgs{}).Kind(), State: "queued", Stage: "waiting_provider", Attempt: 1}
	providerID, sourceID := *artistSearch.ProviderID, *artistSearch.ProviderSourceID
	artistSearch.ProviderID = &providerID
	artistSearch.ProviderSourceID = &sourceID
	request := persistence.AutomaticArtistMatchingAdmission{
		Parent: parent, ParentArgs: persistence.MatchingEvaluationWakeArgs{OperationID: parentID},
		Provider: persistence.MatchingProviderRequest{Operation: artistSearch, Args: service.ProviderFetchOperationArgs{OperationID: artistSearch.ID}},
		GroupID:  group.ID, ExpectedGroupRevision: group.Revision, GroupingEpoch: groupingEpoch,
		ArtistQueryPlanVersion: 1, QueryDescriptor: queryDescriptor,
		EventID: event.ID, EventRiverJobID: *event.RegisteredJobID, EventRiverAttempt: 1, EventDeliveryEpoch: eventEpoch,
	}
	// As in reconciliation, bind admission to the coalesced request. The
	// delivery may arrive while this same generation still awaits its ack.
	if err := database.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, group.ID).Scan(ctx, &request.RequestGeneration); err != nil {
		t.Fatal(err)
	}
	if probe {
		// Start at a reserved periodic delivery, then use real admission and
		// River recovery to check both browse jobs on the same ACKed run.
		if err := inventory.AcknowledgeCurrentRequest(ctx, group.ID, request.RequestGeneration); err != nil {
			t.Fatal(err)
		}
		request.ScheduledSearchID = uuid.New()
		if _, err := database.ExecContext(ctx, `UPDATE catalog_search_schedule
			SET first_seen_at=now()-interval '31 days', delivery_id=?, retry_after=now()+interval '15 minutes',
				generation=?, source_id=?, configuration_identity=?
			WHERE group_id=? AND code='musicbrainz'`, request.ScheduledSearchID, request.RequestGeneration,
			sourceID, artistSearch.ProviderConfigurationIdentity, group.ID); err != nil {
			t.Fatal(err)
		}
	}
	admitted, err := repository.AdmitAutomaticArtistMatchingRun(ctx, client, request)
	if err != nil {
		t.Fatalf("admit automatic version-2 matching run: %v", err)
	}
	if admitted.AlreadyAdmitted || admitted.Operation == nil || admitted.Operation.RiverJobID == nil || artistSearch.RiverJobID == nil {
		t.Fatalf("automatic matching admission did not persist initial deliveries: %+v", admitted)
	}
	replayed, err := repository.AdmitAutomaticArtistMatchingRun(ctx, client, request)
	if err != nil || !replayed.AlreadyAdmitted || replayed.OriginalRunID != admitted.OriginalRunID {
		t.Fatalf("same-version admission replay = %+v, err=%v", replayed, err)
	}
	parentID = admitted.OriginalRunID
	// Rebuild the worker dependencies from durable state at the point where
	// this delivery resumes. Admission of the same MB run must be idempotent.
	resumeCatalogs := func() {
		t.Helper()
		store := persistence.NewIncomingGroupingRepository(database)
		candidates := persistence.NewIncomingMatchCandidateRepository(database).WithRiverInserter(client).
			WithAutomaticAlbumPublicationScorer(service.ScorePublicationMatchingLayoutCapture)
		calculator := service.NewMatchingLocalCatalogSnapshotService(localcatalog.Catalog{
			Repository: persistence.NewMatchingLocalCatalogRepository(database),
		})
		reconcile := service.NewIncomingMatchingReconciliation(service.NewIncomingGroups(store), store, fetch,
			repository, client, persistence.NewSourceInventoryRepository(database)).WithLocalFallback(candidates, calculator)
		if err := reconcile.ReconcileCurrent(ctx, service.IncomingMatchingReconcileDelivery{
			EventID: event.ID, RiverJobID: *event.RegisteredJobID, RiverAttempt: 1, Epoch: eventEpoch,
		}); err != nil {
			t.Fatalf("resume catalog search: %v", err)
		}
	}
	if independentAnalysis {
		resumeCatalogs()
		var waiting bool
		if err := database.NewRaw(`SELECT catalog_apply_receipt IS NULL AND current_run_id=?
			AND jsonb_array_length(local_catalog_result#>'{evidence,evaluation_decision,assignments}')=2
			AND NOT EXISTS (SELECT FROM matching_apply_request)
			FROM incoming_matching_generation WHERE group_id=?`, parentID, group.ID).Scan(ctx, &waiting); err != nil || !waiting {
			t.Fatalf("complete Local result must await MusicBrainz: %v", err)
		}
	}
	var admittedMode string
	if err := database.NewRaw(`SELECT COALESCE(output->>'canonical_mode','') FROM matching_acquisition_phase WHERE run_id=? AND revision=0`, parentID).Scan(ctx, &admittedMode); err != nil || admittedMode != "canonical_artist_v1" {
		t.Fatalf("production admitted canonical mode = %q, err=%v", admittedMode, err)
	}
	var persistedParentInput struct {
		SchemaVersion int `json:"schema_version"`
		Plan          struct {
			SchemaVersion int    `json:"schema_version"`
			Intent        string `json:"intent"`
			Mode          string `json:"mode"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(admitted.Operation.InputSnapshot, &persistedParentInput); err != nil || persistedParentInput.SchemaVersion != 1 ||
		persistedParentInput.Plan.SchemaVersion != 4 || persistedParentInput.Plan.Intent != "automatic_artist_acquisition" || persistedParentInput.Plan.Mode != "automatic" {
		t.Fatalf("admitted parent routing snapshot=%s err=%v; want repository-generated plan-4 envelope", admitted.Operation.InputSnapshot, err)
	}
	var admissionCaptureDigest []byte
	if err := database.NewRaw(`SELECT target_capture_digest FROM matching_run_target WHERE run_id=?`, parentID).Scan(ctx, &admissionCaptureDigest); err != nil || len(admissionCaptureDigest) == 0 {
		t.Fatalf("read admitted target capture digest: digest=%x err=%v", admissionCaptureDigest, err)
	}
	if _, err := database.NewRaw(`UPDATE incoming_grouping_state SET revision=revision+1,needs_refresh=false WHERE singleton=true`).Exec(ctx); err != nil {
		t.Fatalf("advance unrelated grouping epoch after admission: %v", err)
	}

	evaluator := service.NewMatchingEvaluationService(groups, grouping, cache,
		persistence.NewIncomingMatchCandidateRepository(database), registry)
	newAcquisition := func() *service.MatchingAcquisitionService {
		return service.NewMatchingAcquisitionService(repository, fetch, client)
	}
	matchingWorker := NewMatchingEvaluationWorker(repository, evaluator, operations).WithAcquisition(newAcquisition())

	workDelivery := func(worker *MatchingEvaluationWorker, jobID int64, queue string) error {
		t.Helper()
		job, err := client.JobGet(ctx, jobID)
		if err != nil || job.Queue != queue {
			t.Fatalf("matching River job = %+v, %v; want queue %q", job, err, queue)
		}
		attempt := job.Attempt + 1
		setMatchingRiverJobRunning(t, ctx, database, jobID)
		workCtx := ctx
		if options.recordingOutage || queue == persistence.MusicBrainzFetchQueue {
			stamp := deliverydiagnostic.ExecutionStamp{JobID: jobID, Attempt: attempt}
			if err := database.NewRaw(`UPDATE river_job SET attempt=?,attempted_at=now() WHERE id=? RETURNING attempted_at`, attempt, jobID).Scan(ctx, &stamp.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			workCtx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
			job.Attempt, job.AttemptedAt = attempt, &stamp.AttemptedAt
			workCtx, err = WithMusicBrainzDelivery(workCtx, database, client, job)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			attempt = 1
		}
		return worker.Work(workCtx, &river.Job[service.MatchingEvaluationOperationArgs]{
			JobRow: &rivertype.JobRow{ID: jobID, Attempt: attempt, Queue: queue},
			Args:   service.MatchingEvaluationOperationArgs{OperationID: parentID},
		})
	}
	runDeliveryOn := func(jobID int64, queue string) {
		t.Helper()
		if err := workDelivery(matchingWorker, jobID, queue); err != nil {
			t.Fatalf("run matching delivery %d: %v", jobID, err)
		}
	}
	runMatchingDelivery := func(jobID int64) {
		t.Helper()
		runDeliveryOn(jobID, persistence.MatchingLocalQueue)
	}
	runProviderDeliveryWith := func(worker *ProviderFetchWorker, operationID uuid.UUID, expectedStages ...string) *persistence.Operation {
		t.Helper()
		expectedStage := "provider_response_saved"
		if len(expectedStages) == 1 {
			expectedStage = expectedStages[0]
		}
		operation, err := repository.GetOperation(ctx, operationID)
		if err != nil {
			t.Fatal(err)
		}
		if operation.RiverJobID == nil {
			t.Fatalf("provider operation %s has no River delivery", operationID)
		}
		id := *operation.RiverJobID
		for dispatch := 1; ; dispatch++ {
			job := &river.Job[service.ProviderFetchOperationArgs]{
				JobRow: &rivertype.JobRow{ID: id, MaxAttempts: 3},
				Args:   service.ProviderFetchOperationArgs{OperationID: operationID},
			}
			workCtx := ctx
			if dispatch == 3 {
				// Reject settlement after the 503 is durable. Rescue must use the
				// same three sends under a different physical River attempt.
				if _, err := database.ExecContext(ctx, `ALTER TABLE operation_delivery_diagnostic
					ADD CONSTRAINT reject_outage CHECK (NOT terminal_failure) NOT VALID`); err != nil {
					t.Fatal(err)
				}
				if err := runProviderDelivery(t, ctx, database, client, worker, job); err == nil || outageAttempts.Load() != 3 {
					t.Fatalf("expected failed settlement after three sends: %v", err)
				}
				if _, err := database.ExecContext(ctx, `ALTER TABLE operation_delivery_diagnostic DROP CONSTRAINT reject_outage`); err != nil {
					t.Fatal(err)
				}
				workCtx = deliverydiagnostic.WithExecutionStamp(ctx, deliverydiagnostic.ExecutionStamp{
					JobID: id, Attempt: 2, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
				})
			}
			err := runProviderDelivery(t, workCtx, database, client, worker, job)
			if dispatch == 3 || !options.recordingOutage || expectedStage != persistence.MusicBrainzUnavailableStage {
				if err != nil {
					t.Fatalf("run provider delivery %s: %v", operationID, err)
				}
				break
			}
			if !errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
				t.Fatalf("expected transport retry %d: %v", dispatch, err)
			}
			if err := database.NewRaw(`SELECT river_job_id FROM operation WHERE id=? AND river_job_id<>?`, operationID, id).Scan(ctx, &id); err != nil {
				t.Fatal(err)
			}
			makeProviderDeliveryDue(t, ctx, database, id)
		}
		completed, err := repository.GetOperation(ctx, operationID)
		if err != nil {
			t.Fatal(err)
		}
		wantState := "succeeded"
		if expectedStage == persistence.MusicBrainzUnavailableStage {
			wantState = "failed"
		}
		if completed.State != wantState || completed.Stage != expectedStage {
			var diagnostic string
			if completed.SafeError != nil {
				diagnostic = *completed.SafeError
			}
			t.Fatalf("provider operation %s kind=%s state/stage=%s/%s safe_error=%q; want %s/%s", operationID, completed.Kind, completed.State, completed.Stage, diagnostic, wantState, expectedStage)
		}
		return completed
	}
	runProviderDelivery := func(operationID uuid.UUID, expectedStages ...string) *persistence.Operation {
		t.Helper()
		return runProviderDeliveryWith(providerWorker, operationID, expectedStages...)
	}
	nextWake := func() int64 {
		t.Helper()
		var jobID int64
		if err := database.NewRaw(`SELECT river_job_id FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL ORDER BY river_job_id DESC LIMIT 1`, parentID).Scan(ctx, &jobID); err != nil {
			t.Fatalf("read pending matching wake: %v", err)
		}
		return jobID
	}
	assertParentWaiting := func(stage string) {
		t.Helper()
		operation, err := repository.GetOperation(ctx, parentID)
		if err != nil {
			t.Fatal(err)
		}
		if operation.State == "succeeded" || operation.State == "failed" || operation.Stage != stage {
			safeError := ""
			if operation.SafeError != nil {
				safeError = *operation.SafeError
			}
			t.Fatalf("parent state/stage=%s/%s safe_error=%q; want nonterminal stage %s", operation.State, operation.Stage, safeError, stage)
		}
	}

	// The first matching delivery consumes its already-pending provider wake and
	// must not begin acquisition before the artist search has been accepted.
	runMatchingDelivery(*admitted.Operation.RiverJobID)
	assertParentWaiting("waiting_provider")
	var initialConsumed bool
	if err := database.NewRaw(`SELECT consumed_at IS NOT NULL FROM matching_delivery WHERE run_id=? AND river_job_id=?`, parentID, *admitted.Operation.RiverJobID).Scan(ctx, &initialConsumed); err != nil || !initialConsumed {
		t.Fatalf("initial pending delivery consumed=%t err=%v; want consumed", initialConsumed, err)
	}
	runProviderDelivery(artistSearch.ID)
	runMatchingDelivery(nextWake())
	assertParentWaiting("waiting_provider")

	acquisitionSnapshot, exists, err := repository.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || acquisitionSnapshot.Phase != persistence.MatchingAcquisitionArtistCardLookup {
		t.Fatalf("after search phase=%q exists=%t err=%v; want artist card", acquisitionSnapshot.Phase, exists, err)
	}
	var artistLookupID uuid.UUID
	if err := database.NewRaw(`SELECT operation.id FROM matching_provider_dependency dependency JOIN operation ON operation.id=dependency.request_id WHERE dependency.parent_run_id=? AND operation.kind='provider_artist_lookup'`, parentID).Scan(ctx, &artistLookupID); err != nil {
		t.Fatalf("read direct artist card: %v", err)
	}
	runProviderDelivery(artistLookupID)
	runMatchingDelivery(nextWake())
	acquisitionSnapshot, exists, err = repository.GetMatchingAcquisition(ctx, parentID)
	if notFit {
		if err != nil || !exists || acquisitionSnapshot.Phase != "waiting_policy" {
			t.Fatalf("not-fit phase=%q exists=%t err=%v", acquisitionSnapshot.Phase, exists, err)
		}
		var disposition struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(acquisitionSnapshot.Output, &disposition); err != nil || disposition.Reason != "artist_not_fit" {
			t.Fatalf("not-fit disposition=%s err=%v", acquisitionSnapshot.Output, err)
		}
		receipt, err := repository.GetMatchingArtistResponse(ctx, parentID, artistLookupID)
		if err != nil || receipt == nil || receipt.Kind != "provider_artist_lookup" ||
			receipt.CacheKey != "artist-lookup:"+artistID || receipt.Canonical == nil ||
			len(receipt.Canonical.Entities) != 1 || len(receipt.Canonical.Discographies) != 0 {
			t.Fatalf("owned artist card receipt=%+v err=%v", receipt, err)
		}
		var card struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(receipt.Payload, &card); err != nil || card.ID != artistID || card.Name != "Completely Different Performer" {
			t.Fatalf("owned artist card=%s err=%v", receipt.Payload, err)
		}
		searchReceipt, err := repository.GetMatchingArtistResponse(ctx, parentID, artistSearch.ID)
		var search struct {
			Artists []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"artists"`
		}
		if err != nil || searchReceipt == nil {
			t.Fatalf("owned search receipt=%+v err=%v", searchReceipt, err)
		}
		if err := json.Unmarshal(searchReceipt.Payload, &search); err != nil || len(search.Artists) != 1 ||
			search.Artists[0].ID != artistID || search.Artists[0].Name != "Fixture Artist" {
			t.Fatalf("owned artist search=%s err=%v", searchReceipt.Payload, err)
		}
		ref := receipt.Canonical.Entities[0]
		if ref.Kind != "artist" || ref.MBID != artistID || ref.Absent || ref.ContentRevision <= 0 {
			t.Fatalf("invalid owned artist ref: %+v", ref)
		}
		current, err := cache.ReadCanonicalMatchingData(ctx, receipt.Canonical.Scope,
			[]persistence.MatchingCanonicalKey{{Kind: "artist", MBID: artistID}}, nil)
		if err != nil || len(current.Dependencies.Entities) != 1 || current.Dependencies.Entities[0] != ref {
			t.Fatalf("current artist ref differs from owned receipt: current=%+v receipt=%+v err=%v", current.Dependencies, ref, err)
		}
		var saved struct {
			Dependencies json.RawMessage `bun:"canonical_dependencies"`
			Evidence     json.RawMessage `bun:"evaluation_evidence"`
		}
		if err := database.NewRaw(`SELECT canonical_dependencies,evaluation_evidence FROM incoming_match_evaluation
			WHERE group_id=? AND target_run_id=?`, group.ID, parentID).Scan(ctx, &saved); err != nil {
			t.Fatalf("read not-fit review: %v", err)
		}
		var deps persistence.MatchingCanonicalDependencies
		var review struct {
			Card struct {
				RequestID uuid.UUID `json:"request_id"`
				CacheKey  string    `json:"cache_key"`
			} `json:"accepted_artist_card"`
		}
		if err := json.Unmarshal(saved.Dependencies, &deps); err != nil || !reflect.DeepEqual(deps, *receipt.Canonical) {
			t.Fatalf("review dependencies=%s receipt=%+v err=%v", saved.Dependencies, receipt.Canonical, err)
		}
		if err := json.Unmarshal(saved.Evidence, &review); err != nil || review.Card.RequestID != artistLookupID || review.Card.CacheKey != receipt.CacheKey {
			t.Fatalf("review artist card evidence=%s err=%v", saved.Evidence, err)
		}
		completed, err := repository.GetOperation(ctx, parentID)
		if err != nil || completed.State != "succeeded" || completed.Stage != "manual_review" {
			t.Fatalf("not-fit operation=%+v err=%v", completed, err)
		}
		var otherWork, applies, otherRuns int
		if err := database.NewRaw(`SELECT
			(SELECT count(*) FROM matching_provider_dependency d JOIN operation o ON o.id=d.request_id
			 WHERE d.parent_run_id=? AND o.kind NOT IN ('provider_artist_search','provider_artist_lookup')),
			(SELECT count(*) FROM matching_apply_request WHERE parent_run_id=?),
			(SELECT count(*) FROM matching_run_target WHERE group_id=? AND run_id<>?)`, parentID, parentID, group.ID, parentID).Scan(ctx, &otherWork, &applies, &otherRuns); err != nil || otherWork != 0 || applies != 0 || otherRuns != 0 || providerRequests.Load() != 2 {
			t.Fatalf("unexpected downstream work: dependencies=%d apply=%d other runs=%d HTTP=%d err=%v", otherWork, applies, otherRuns, providerRequests.Load(), err)
		}
		return
	}
	if err != nil || !exists || acquisitionSnapshot.Phase != persistence.MatchingAcquisitionArtistCatalogPage {
		t.Fatalf("after artist settlement acquisition phase=%q exists=%t err=%v; want artist catalog page", acquisitionSnapshot.Phase, exists, err)
	}
	// Read the compound browse child from its persisted acquisition input, not from
	// assumptions about generated IDs or in-memory service state.
	var firstBrowseID uuid.UUID
	if err := database.NewRaw(`SELECT id FROM operation WHERE kind='provider_artist_release_browse' AND id IN (SELECT request_id FROM matching_provider_dependency WHERE parent_run_id=?) ORDER BY created_at LIMIT 1`, parentID).Scan(ctx, &firstBrowseID); err != nil {
		t.Fatalf("read first browse operation: %v", err)
	}
	runProviderDelivery(firstBrowseID)
	// Both HTTP pages are fetched within this one delivery. Restart the matching
	// worker before consuming its persisted receipt.
	matchingWorker = NewMatchingEvaluationWorker(repository, evaluator, operations).
		WithAcquisition(newAcquisition())
	runMatchingDelivery(nextWake())
	if emptyCatalog {
		snapshot, exists, err := repository.GetMatchingAcquisition(ctx, parentID)
		var disposition struct {
			Reason string `json:"reason"`
		}
		if err != nil || !exists || snapshot.Phase != "waiting_policy" ||
			json.Unmarshal(snapshot.Output, &disposition) != nil || disposition.Reason != "catalog_no_results" {
			t.Fatalf("empty catalog disposition=%s phase=%q exists=%t err=%v", snapshot.Output, snapshot.Phase, exists, err)
		}
		completed, err := repository.GetOperation(ctx, parentID)
		if err != nil || completed.State != "succeeded" || completed.Stage != "manual_review" {
			t.Fatalf("empty catalog operation=%+v err=%v", completed, err)
		}
		var artistLookupID uuid.UUID
		if err := database.NewRaw(`SELECT operation.id FROM matching_provider_dependency dependency
			JOIN operation ON operation.id=dependency.request_id
			WHERE dependency.parent_run_id=? AND operation.kind='provider_artist_lookup'`, parentID).Scan(ctx, &artistLookupID); err != nil {
			t.Fatal(err)
		}
		card, err := repository.GetMatchingArtistResponse(ctx, parentID, artistLookupID)
		if err != nil || card == nil || card.Canonical == nil || len(card.Canonical.Entities) != 1 {
			t.Fatalf("empty catalog owned artist card=%+v err=%v", card, err)
		}
		var artistCard struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(card.Payload, &artistCard); err != nil || artistCard.ID != artistID || artistCard.Name != "Fixture Artist" {
			t.Fatalf("fitting artist card=%s err=%v", card.Payload, err)
		}
		artistRef := card.Canonical.Entities[0]
		if artistRef.Kind != "artist" || artistRef.MBID != artistID || artistRef.Absent || artistRef.ContentRevision <= 0 {
			t.Fatalf("empty catalog artist ref=%+v", artistRef)
		}
		catalog, err := repository.GetMatchingArtistResponse(ctx, parentID, firstBrowseID)
		if err != nil || catalog == nil || catalog.Kind != "provider_artist_release_browse" || catalog.CacheKey != "artist-discography:"+artistID {
			t.Fatalf("empty catalog owned receipt=%+v err=%v", catalog, err)
		}
		var membership persistence.ArtistDiscographySnapshot
		if err := json.Unmarshal(catalog.Payload, &membership); err != nil || membership.Key.ArtistMBID != artistID ||
			membership.Key.ProviderSourceID != sourceID || membership.Key.ConfigurationIdentity != card.Canonical.Scope.ConfigurationIdentity ||
			membership.ContentRevision <= 0 || membership.LastVerifiedAt.IsZero() || membership.ReleaseKeys == nil ||
			len(membership.ReleaseKeys) != 0 || membership.ReleaseHints == nil || len(membership.ReleaseHints) != 0 {
			t.Fatalf("empty catalog membership=%+v payload=%s err=%v", membership, catalog.Payload, err)
		}
		current, err := cache.ReadCanonicalMatchingData(ctx, card.Canonical.Scope,
			[]persistence.MatchingCanonicalKey{{Kind: "artist", MBID: artistID}}, []string{artistID})
		expected := persistence.MatchingCanonicalDependencies{
			SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: card.Canonical.Scope,
			Entities:      []persistence.MatchingCanonicalEntityRef{artistRef},
			Discographies: []persistence.MatchingCanonicalDiscographyRef{{ArtistMBID: artistID, ContentRevision: membership.ContentRevision}},
		}
		if err != nil || !reflect.DeepEqual(current.Dependencies, expected) || len(current.Discographies) != 1 ||
			len(current.Discographies[0].ReleaseKeys) != 0 || current.Discographies[0].LastVerifiedAt.IsZero() {
			t.Fatalf("current empty catalog=%+v expected=%+v err=%v", current, expected, err)
		}
		var raw []byte
		if err := database.NewRaw(`SELECT canonical_dependencies FROM incoming_match_evaluation
			WHERE group_id=? AND target_run_id=?`, group.ID, parentID).Scan(ctx, &raw); err != nil {
			t.Fatalf("read empty catalog review: %v", err)
		}
		var saved persistence.MatchingCanonicalDependencies
		if err := json.Unmarshal(raw, &saved); err != nil || !reflect.DeepEqual(saved, expected) {
			t.Fatalf("empty catalog review dependencies=%s expected=%+v err=%v", raw, expected, err)
		}
		var otherWork, applies, otherRuns int
		if err := database.NewRaw(`SELECT
			(SELECT count(*) FROM matching_provider_dependency d JOIN operation o ON o.id=d.request_id
			 WHERE d.parent_run_id=? AND o.kind NOT IN ('provider_artist_search','provider_artist_lookup','provider_artist_release_browse')),
			(SELECT count(*) FROM matching_apply_request WHERE parent_run_id=?),
			(SELECT count(*) FROM matching_run_target WHERE group_id=? AND run_id<>?)`, parentID, parentID, group.ID, parentID).Scan(ctx, &otherWork, &applies, &otherRuns); err != nil || otherWork != 0 || applies != 0 || otherRuns != 0 || providerRequests.Load() != 3 {
			t.Fatalf("unexpected empty catalog downstream work: dependencies=%d apply=%d other runs=%d HTTP=%d err=%v", otherWork, applies, otherRuns, providerRequests.Load(), err)
		}
		return
	}
	acquisitionSnapshot, exists, err = repository.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || acquisitionSnapshot.Phase != "artist_release_headers" {
		t.Fatalf("after browse phase=%q exists=%t err=%v; want artist_release_headers", acquisitionSnapshot.Phase, exists, err)
	}
	var wave struct {
		Lookups []struct {
			ReleaseID string    `json:"release_id"`
			RequestID uuid.UUID `json:"request_id"`
		} `json:"lookups"`
	}
	if err := json.Unmarshal(acquisitionSnapshot.Output, &wave); err != nil || len(wave.Lookups) != catalogSize {
		t.Fatalf("header wave=%s err=%v; want 11 missing headers", acquisitionSnapshot.Output, err)
	}
	for index, lookup := range wave.Lookups {
		if options.headerRetry != "" && index == len(wave.Lookups)-1 {
			continue
		}
		runProviderDelivery(lookup.RequestID)
		receipt, err := repository.GetMatchingArtistResponse(ctx, parentID, lookup.RequestID)
		if err != nil || receipt == nil || receipt.Role != "canonical_header" || len(receipt.Payload) != 0 || receipt.Projection != nil || receipt.Canonical == nil || len(receipt.Canonical.Entities) != 1 || receipt.Canonical.Entities[0].MBID != lookup.ReleaseID {
			t.Fatalf("header receipt for %s=%+v err=%v; want compact canonical receipt", lookup.ReleaseID, receipt, err)
		}
		runMatchingDelivery(nextWake())
	}
	expectedHydrationRevision := acquisitionSnapshot.Revision + 1
	if options.headerRetry != "" {
		last := wave.Lookups[len(wave.Lookups)-1]
		failHeader := func(id uuid.UUID, outage bool) {
			t.Helper()
			op, err := repository.GetOperation(ctx, id)
			if err != nil || op.RiverJobID == nil {
				t.Fatalf("read header operation %s: %v", id, err)
			}
			epoch, claimed, err := repository.ClaimProviderOperationDelivery(ctx, id, op.Attempt, *op.RiverJobID)
			if err != nil || !claimed {
				t.Fatalf("claim header operation %s: claimed=%t err=%v", id, claimed, err)
			}
			// A malformed response can be retried on the same generation. An
			// outage instead requests Local fallback and supersedes that retry.
			stage, message, reason := "provider_fetch_failed", "Invalid response.", "invalid_response"
			if outage {
				stage, message, reason = persistence.MusicBrainzUnavailableStage, "Provider is unavailable.", "provider_unavailable"
			}
			if err := operations.FailForProviderDelivery(ctx, op, epoch, stage, message, deliverydiagnostic.NewOutcome(reason, 0)); err != nil {
				t.Fatal(err)
			}
		}
		failHeader(last.RequestID, false)
		failedJobID := nextWake()
		runMatchingDelivery(failedJobID)
		failed, err := repository.GetOperation(ctx, parentID)
		if err != nil || failed.State != "failed" || failed.SafeError == nil {
			t.Fatalf("original parent did not fail: %+v, %v", failed, err)
		}
		if _, err := database.NewRaw(`UPDATE river_job SET state='completed', finalized_at=now() WHERE id=?`, failedJobID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if options.headerRetry == "cached" {
			independent, err := fetch.StartProviderOperation(ctx, "release_lookup", last.ReleaseID, 0, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			runProviderDelivery(independent.ID)
		}
		if options.headerRetry == "retried_child" {
			// A user may retry the original provider operation independently.
			// Its success refills the cache but cannot alter the failed dependency.
			child, err := operations.Retry(ctx, last.RequestID)
			if err != nil || child.ID != last.RequestID || child.State != "queued" {
				t.Fatalf("provider retry was not accepted: %+v, %v", child, err)
			}
			runProviderDelivery(child.ID)
			sticky, _, err := repository.GetMatchingAcquisition(ctx, parentID)
			if err != nil || sticky.FailedProviderRequestID == nil || *sticky.FailedProviderRequestID != last.RequestID {
				t.Fatalf("independent retry did not retain the old dependency as failed: %+v, %v", sticky, err)
			}
		}
		retried, err := operations.Retry(ctx, parentID)
		if err != nil || retried.ID != parentID || retried.State != "queued" || retried.Attempt != failed.Attempt+1 || retried.SafeError != nil {
			t.Fatalf("matching retry was not accepted: %+v, %v", retried, err)
		}
		retryWave, exists, err := repository.GetMatchingAcquisition(ctx, parentID)
		if err != nil || !exists || retryWave.FailedProviderRequestID != nil || retryWave.Revision != acquisitionSnapshot.Revision+1 {
			t.Fatalf("retry wave retains an active failure: %+v, %v", retryWave, err)
		}
		replacement := wave
		replacement.Lookups = nil
		if err := json.Unmarshal(retryWave.Output, &replacement); err != nil || len(replacement.Lookups) != len(wave.Lookups) {
			t.Fatalf("invalid retry wave: %s (%v)", retryWave.Output, err)
		}
		for i, prior := range wave.Lookups[:len(wave.Lookups)-1] {
			if replacement.Lookups[i] != prior {
				t.Fatalf("retry changed successful lookup: prior=%+v replacement=%+v", prior, replacement.Lookups[i])
			}
		}
		retryLookup := replacement.Lookups[len(replacement.Lookups)-1]
		if retryLookup.ReleaseID != last.ReleaseID || retryLookup.RequestID == last.RequestID || retryLookup.RequestID == uuid.Nil {
			t.Fatalf("retry did not replace just the failed exact lookup: prior=%+v replacement=%+v", last, retryLookup)
		}
		runMatchingDelivery(*retried.RiverJobID)
		assertParentWaiting("waiting_provider")
		startRequests := providerRequests.Load()
		switch options.headerRetry {
		case "exhausted":
			failHeader(retryLookup.RequestID, true)
		case "cached", "retried_child":
			runProviderDelivery(retryLookup.RequestID, "provider_cache_reused")
			if got := providerRequests.Load() - startRequests; got != 0 {
				t.Fatalf("cached retry issued %d HTTP requests", got)
			}
		case "fetched":
			runProviderDelivery(retryLookup.RequestID)
			if got := providerRequests.Load() - startRequests; got != 1 {
				t.Fatalf("uncached retry issued %d HTTP requests; want exactly one", got)
			}
		}
		runMatchingDelivery(nextWake())
		var oldFailure bool
		if err := database.NewRaw(`SELECT terminal_outcome='failed' AND parent_failure_at=? FROM matching_provider_dependency
			WHERE parent_run_id=? AND request_id=?`, failed.FinishedAt, parentID, last.RequestID).Scan(ctx, &oldFailure); err != nil || !oldFailure {
			t.Fatalf("original failure evidence changed: preserved=%t err=%v", oldFailure, err)
		}
		if options.headerRetry == "exhausted" {
			latest, _, err := repository.GetMatchingAcquisition(ctx, parentID)
			if err != nil || latest.FailedProviderRequestID == nil || *latest.FailedProviderRequestID != retryLookup.RequestID {
				t.Fatalf("exhausted retry did not select the replacement failure: %+v, %v", latest, err)
			}
			var active int
			if err := database.NewRaw(`SELECT count(*) FROM matching_provider_dependency dep JOIN operation op ON op.id=dep.parent_run_id
				WHERE op.id=? AND op.state='failed' AND dep.parent_failure_at=op.finished_at
				AND dep.terminal_outcome='failed'`, parentID).Scan(ctx, &active); err != nil || active != 1 {
				t.Fatalf("exhausted retry did not retain one active attributed failure: count=%d err=%v", active, err)
			}
			pending, err := inventory.ReadPendingCurrentRequests(ctx)
			if err != nil || len(pending) != 1 || pending[0].GroupID != group.ID || pending[0].RequestedGeneration != request.RequestGeneration+1 {
				t.Fatalf("expected one new request after outage: %+v, %v", pending, err)
			}
			var wake bool
			if err := database.NewRaw(`SELECT EXISTS(SELECT 1 FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending')`).Scan(ctx, &wake); err != nil || !wake {
				t.Fatalf("missing current reconciliation event after outage: %v", err)
			}
			outage, err := persistence.NewIncomingMatchCandidateRepository(database).CurrentMatchingMusicBrainzOutageFallback(ctx, group.ID, pending[0].RequestedGeneration)
			if err != nil || outage != parentID {
				t.Fatalf("outage after retry did not request Local fallback: %v, %v", outage, err)
			}
			return
		}
		expectedHydrationRevision = retryWave.Revision + 1
	}
	var browseChildren int
	if err := database.NewRaw(`SELECT count(*) FROM operation WHERE kind='provider_artist_release_browse' AND id IN (SELECT request_id FROM matching_provider_dependency WHERE parent_run_id=?)`, parentID).Scan(ctx, &browseChildren); err != nil || browseChildren != 1 {
		t.Fatalf("browse children=%d err=%v; want one compound child", browseChildren, err)
	}

	acquisitionSnapshot, exists, err = repository.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || acquisitionSnapshot.Phase != persistence.MatchingAcquisitionReleaseHydration {
		operation, operationErr := repository.GetOperation(ctx, parentID)
		var latestWake int64
		var safeError string
		if operation.SafeError != nil {
			safeError = *operation.SafeError
		}
		_ = database.NewRaw(`SELECT river_job_id FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL ORDER BY river_job_id DESC LIMIT 1`, parentID).Scan(ctx, &latestWake)
		t.Fatalf("after ranking acquisition phase=%q exists=%t err=%v operation=%+v safeError=%q operationErr=%v latestWake=%d", acquisitionSnapshot.Phase, exists, err, operation, safeError, operationErr, latestWake)
	}
	if acquisitionSnapshot.Revision != expectedHydrationRevision {
		t.Fatalf("hydration revision=%d, want %d immediately after the active header wave", acquisitionSnapshot.Revision, expectedHydrationRevision)
	}
	var rankedHydration struct {
		ReleaseIDs []string `json:"ranked_release_ids"`
	}
	if err := json.Unmarshal(acquisitionSnapshot.Input, &rankedHydration); err != nil {
		t.Fatal(err)
	}
	if len(rankedHydration.ReleaseIDs) != 10 {
		t.Fatalf("ranked hydration input=%s err=%v; want ten selected catalog releases", acquisitionSnapshot.Input, err)
	}
	releaseKeys := make([]string, catalogSize)
	for index := range releaseKeys {
		releaseKeys[index] = fmt.Sprintf("%08x-4444-4444-8444-%012x", index+1, index+1)
	}
	if !slices.Contains(rankedHydration.ReleaseIDs, editionMBID) {
		t.Fatalf("ranked shortlist %v does not contain matching edition", rankedHydration.ReleaseIDs)
	}
	if slices.Contains(rankedHydration.ReleaseIDs, unselectedEdition) {
		t.Fatalf("ranked shortlist %v includes intentionally excluded fixture edition", rankedHydration.ReleaseIDs)
	}
	for _, id := range rankedHydration.ReleaseIDs {
		if !slices.Contains(releaseKeys, id) {
			t.Fatalf("ranked release %s is not in the artist catalog", id)
		}
	}
	var capturedRunGroupingEpoch int64
	if err := database.NewRaw(`SELECT grouping_epoch FROM matching_run WHERE id=?`, parentID).Scan(ctx, &capturedRunGroupingEpoch); err != nil || capturedRunGroupingEpoch != groupingEpoch {
		t.Fatalf("version-2 run grouping epoch=%d err=%v; want admission epoch %d", capturedRunGroupingEpoch, err, groupingEpoch)
	}
	requestMu.Lock()
	gotArtistSearches := artistSearches
	gotBrowseOffsets := append([]int(nil), browseOffsets...)
	requestMu.Unlock()
	if gotArtistSearches != 1 || !slices.Equal(gotBrowseOffsets, []int{0}) {
		t.Fatalf("HTTP requests artist searches=%d browse offsets=%v; want one search and page [0]", gotArtistSearches, gotBrowseOffsets)
	}
	sharedArtistResponse, err := fetch.CachedResponse(ctx, *artistSearch.ProviderCacheKey)
	if err != nil || sharedArtistResponse != nil {
		t.Fatalf("shared artist search response=%+v err=%v; want miss", sharedArtistResponse, err)
	}
	artistResponse, err := repository.GetMatchingArtistResponse(ctx, parentID, artistSearch.ID)
	if err != nil || artistResponse == nil || artistResponse.Kind != "provider_artist_search" || artistResponse.CacheKey != *artistSearch.ProviderCacheKey || !bytes.Contains(artistResponse.Payload, []byte("preserve-artist-search")) {
		t.Fatalf("accepted artist response=%+v err=%v; want retained raw response", artistResponse, err)
	}
	foreignResponse, err := repository.GetMatchingArtistResponse(ctx, uuid.New(), artistSearch.ID)
	if err != nil || foreignResponse != nil {
		t.Fatalf("foreign run artist response=%+v err=%v; want miss", foreignResponse, err)
	}
	firstBrowse, err := repository.GetOperation(ctx, firstBrowseID)
	if err != nil || firstBrowse.ProviderCacheKey == nil {
		t.Fatalf("read first browse cache identity: operation=%+v err=%v", firstBrowse, err)
	}
	configuration, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	firstResponse, err := repository.GetMatchingArtistResponse(ctx, parentID, firstBrowseID)
	if err != nil || firstResponse == nil || firstResponse.CacheKey != *firstBrowse.ProviderCacheKey {
		t.Fatalf("accepted browse receipt=%+v err=%v", firstResponse, err)
	}
	var receipt persistence.ArtistDiscographySnapshot
	key := persistence.ArtistDiscographyKey{ProviderSourceID: sourceID, ConfigurationIdentity: configuration.Identity, ArtistMBID: artistID}
	snapshot, err := cache.ReadArtistDiscography(ctx, key)
	if err != nil || snapshot == nil {
		t.Fatalf("read artist catalog snapshot=%+v err=%v", snapshot, err)
	}
	if err := json.Unmarshal(firstResponse.Payload, &receipt); err != nil || receipt.Key != key ||
		receipt.ContentRevision != snapshot.ContentRevision || !receipt.LastVerifiedAt.Equal(snapshot.LastVerifiedAt) ||
		!slices.Equal(receipt.ReleaseKeys, releaseKeys) || !slices.Equal(receipt.ReleaseKeys, snapshot.ReleaseKeys) ||
		!reflect.DeepEqual(receipt.ReleaseHints, snapshot.ReleaseHints) {
		t.Fatalf("browse receipt=%+v snapshot=%+v err=%v; want exact 11-release snapshot", receipt, snapshot, err)
	}
	sharedBrowseResponse, err := fetch.CachedResponse(ctx, *firstBrowse.ProviderCacheKey)
	if err != nil || sharedBrowseResponse != nil {
		t.Fatalf("shared browse response=%+v err=%v; want miss", sharedBrowseResponse, err)
	}
	graph, err := cache.GetMusicBrainzMatchingSnapshot(ctx, server.URL+"/ws/2", configuration.Identity, releaseKeys, nil)
	if err != nil || len(graph.Releases) != catalogSize {
		t.Fatalf("accepted sparse provider graph releases=%d err=%v; want 11 persisted releases", len(graph.Releases), err)
	}

	// Fetch each ranked lookup using the real provider worker. Every settlement
	// wakes the matching worker; the final wake starts recording hydration for
	// the selected set.
	var lookupIDs []uuid.UUID
	if err := database.NewRaw(`SELECT operation.id FROM matching_provider_dependency dependency JOIN operation ON operation.id=dependency.request_id WHERE dependency.parent_run_id=? AND operation.kind='provider_release_lookup' ORDER BY operation.id`, parentID).Scan(ctx, &lookupIDs); err != nil {
		t.Fatalf("read ranked release lookup operations: %v", err)
	}
	var output struct {
		Lookups []struct {
			RequestID uuid.UUID `json:"request_id"`
		} `json:"lookups"`
	}
	if err := json.Unmarshal(acquisitionSnapshot.Output, &output); err != nil {
		t.Fatal(err)
	}
	lookupIDs = nil
	for _, lookup := range output.Lookups {
		lookupIDs = append(lookupIDs, lookup.RequestID)
	}
	if len(lookupIDs) != len(rankedHydration.ReleaseIDs) {
		t.Fatalf("ranked release lookup count=%d; want %d", len(lookupIDs), len(rankedHydration.ReleaseIDs))
	}
	// Exercise both warm and first-time recording availability in the same
	// deterministic workflow. A warm card must not create a provider child.
	if wireOnly {
		if _, err := fetch.LookupRecording(ctx, recordingID); err != nil {
			t.Fatalf("seed warm recording card: %v", err)
		}
	}
	requestsBeforeHydration := providerRequests.Load()
	for _, lookupID := range lookupIDs {
		runProviderDelivery(lookupID, "provider_cache_reused")
		receipt, err := repository.GetMatchingArtistResponse(ctx, parentID, lookupID)
		if err != nil || receipt == nil || receipt.Role != "" || len(receipt.Payload) == 0 || receipt.Projection == nil ||
			receipt.Projection.ReleaseProjectionVersion != 1 || receipt.Projection.CanonicalDependencies == nil ||
			len(receipt.Projection.CanonicalDependencies.Entities) != 1 || receipt.Projection.CanonicalDependencies.Entities[0].Kind != "release" {
			t.Fatalf("selected receipt=%+v err=%v; want owned release projection without recording revision", receipt, err)
		}
		runMatchingDelivery(nextWake())
	}
	if providerRequests.Load() != requestsBeforeHydration {
		t.Fatalf("selected release hydration made %d HTTP requests; want none", providerRequests.Load()-requestsBeforeHydration)
	}
	var browseAdmission time.Time
	if !wireOnly {
		assertBrowsePriority := func(id int64) {
			t.Helper()
			want := 1
			if request.ScheduledSearchID != uuid.Nil {
				want = 4
			}
			var priority int
			if err := database.NewRaw(`SELECT priority FROM river_job WHERE id=? AND queue=?`, id, persistence.MusicBrainzFetchQueue).Scan(ctx, &priority); err != nil || priority != want {
				t.Fatalf("recording browse job %d priority=%d want %d: %v", id, priority, want, err)
			}
		}
		jobID := nextWake()
		assertBrowsePriority(jobID)
		if err := database.NewRaw(`SELECT registered_at FROM matching_delivery WHERE run_id=? AND river_job_id=?`, parentID, jobID).Scan(ctx, &browseAdmission); err != nil {
			t.Fatal(err)
		}
		if !options.recoveredRecording && !options.recordingOutage && !fullBrowse {
			// A late release wake and recovery of a lost browse job must both
			// preserve the original recording budget.
			extra, err := client.Insert(ctx, persistence.MatchingEvaluationWakeArgs{OperationID: parentID}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.ExecContext(ctx, `INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt)
				SELECT id,?,attempt FROM operation WHERE id=?`, extra.Job.ID, parentID); err != nil {
				t.Fatal(err)
			}
			runMatchingDelivery(extra.Job.ID)
			if probe {
				// Roll back the handoff after D commits, then lose the claimed browse job.
				fail := &failOnceHandoffInserter{RiverInserter: client}
				worker := NewMatchingEvaluationWorker(repository, evaluator, operations).
					WithAcquisition(service.NewMatchingAcquisitionService(repository, fetch, fail))
				for dispatch := int64(1); dispatch <= 3; dispatch++ {
					err := workDelivery(worker, jobID, persistence.MusicBrainzFetchQueue)
					if !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || browseFailures.Load() != dispatch || probeRequests.Load() != 0 {
						t.Fatalf("browse dispatch %d: failures=%d probe=%d err=%v", dispatch, browseFailures.Load(), probeRequests.Load(), err)
					}
					if err := database.NewRaw(`SELECT (metadata->>'mb_successor')::bigint FROM river_job WHERE id=? AND state='completed'`, jobID).Scan(ctx, &jobID); err != nil {
						t.Fatal(err)
					}
					makeProviderDeliveryDue(t, ctx, database, jobID)
				}
				if _, err := database.ExecContext(ctx, `ALTER TABLE matching_delivery ADD CONSTRAINT reject_probe
					CHECK (NOT recording_probe_accepted) NOT VALID`); err != nil {
					t.Fatal(err)
				}
				if err := workDelivery(worker, jobID, persistence.MusicBrainzFetchQueue); err == nil || fail.calls.Load() != 0 || probeRequests.Load() != 1 {
					t.Fatalf("expected rollback after completed probe: %v", err)
				}
				if _, err := database.ExecContext(ctx, `ALTER TABLE matching_delivery DROP CONSTRAINT reject_probe`); err != nil {
					t.Fatal(err)
				}
				err := workDelivery(worker, jobID, persistence.MusicBrainzFetchQueue)
				if err == nil || fail.calls.Load() != 1 || browseFailures.Load() != 3 || probeRequests.Load() != 1 {
					t.Fatalf("before loss: B failures=%d D=%d inserts=%d err=%v", browseFailures.Load(), probeRequests.Load(), fail.calls.Load(), err)
				}
				wantRecordingIDs = wantRecordingIDs[1:]
			}
			if _, err := database.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, jobID); err != nil {
				t.Fatal(err)
			}
			if err := repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, jobID); err != nil {
				t.Fatal(err)
			}
			replacement := nextWake()
			assertBrowsePriority(replacement)
			if probe {
				var id string
				err := database.NewRaw(`SELECT prior.recording_probe_mbid::text FROM matching_delivery prior
					JOIN matching_delivery current_delivery USING (run_id,operation_attempt)
					WHERE prior.run_id=? AND prior.river_job_id=? AND prior.consumed_at IS NOT NULL AND prior.recording_probe_accepted
					AND current_delivery.river_job_id=? AND current_delivery.consumed_at IS NULL`,
					parentID, jobID, replacement).Scan(ctx, &id)
				if err != nil || id != recordingID {
					t.Fatalf("recovered browse lost probe for same run and attempt: id=%q err=%v", id, err)
				}
			}
			jobID = replacement
		}
		runDeliveryOn(jobID, persistence.MusicBrainzFetchQueue)
		if got := providerRequests.Load() - requestsBeforeHydration; got != 1 {
			t.Fatalf("recording GETs reaching server=%d, want 1", got)
		}
	}
	recordingPhase, exists, err := repository.GetMatchingAcquisition(ctx, parentID)
	if err != nil || !exists || recordingPhase.Phase != persistence.MatchingAcquisitionArtistRecordingHydration {
		t.Fatalf("after selected lookups phase=%s exists=%t err=%v", recordingPhase.Phase, exists, err)
	}
	var manifest persistence.MatchingArtistHydrationOutput
	if err := json.Unmarshal(recordingPhase.Output, &manifest); err != nil || manifest.RecordingLookups == nil {
		t.Fatalf("invalid recording continuation: %s (%v)", recordingPhase.Output, err)
	}
	wait, err := repository.GetMatchingRecordingHydrationWait(ctx, parentID)
	if err != nil || wait.Pending != (!wireOnly && !fullBrowse) || wait.Failed || wait.Expired {
		t.Fatalf("initial recording wait=%+v err=%v (warm=%t)", wait, err, wireOnly)
	}
	if wireOnly {
		if len(*manifest.RecordingLookups) != 0 || manifest.RecordingHydrationDeadline != nil {
			t.Fatalf("warm card admitted provider children: %s", recordingPhase.Output)
		}
	} else if fullBrowse {
		if len(*manifest.RecordingLookups) != 0 {
			t.Fatalf("complete browse left direct lookups: %s", recordingPhase.Output)
		}
		// Before claim, both durable pointers must already own the ready wake.
		readyWake := func() int64 {
			t.Helper()
			id := nextWake()
			var deadline time.Time
			err := database.NewRaw(`SELECT (phase.output->>'recording_hydration_deadline')::timestamptz
				FROM matching_run run JOIN operation op ON op.id=run.operation_id
				JOIN matching_acquisition a ON a.run_id=run.id
				JOIN matching_acquisition_phase phase ON phase.run_id=a.run_id AND phase.revision=a.revision
				WHERE run.id=? AND run.current_river_job_id=? AND op.river_job_id=? AND run.active_river_job_id IS NULL`,
				parentID, id, id).Scan(ctx, &deadline)
			if err != nil || !deadline.Equal(browseAdmission.Add(30*time.Minute)) {
				t.Fatalf("ready wake %d ownership or deadline: deadline=%v admission=%v err=%v", id, deadline, browseAdmission, err)
			}
			return id
		}
		lost := readyWake()
		if _, err := database.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, lost); err != nil {
			t.Fatal(err)
		}
		if err := repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, lost); err != nil {
			t.Fatal(err)
		}
		if readyWake() == lost {
			t.Fatalf("lost ready wake %d was not replaced", lost)
		}
	} else {
		if len(*manifest.RecordingLookups) != len(wantRecordingIDs) || manifest.RecordingHydrationDeadline == nil {
			t.Fatalf("expected exactly the unique selected recording lookups: %s", recordingPhase.Output)
		}
		if !manifest.RecordingHydrationDeadline.Equal(browseAdmission.Add(30 * time.Minute)) {
			t.Fatalf("direct remainder got a new deadline: %s", recordingPhase.Output)
		}
		if probe {
			t.Logf("after recovery: browse failures=%d probe GET=%d remaining=%d deadline from admission=%s",
				browseFailures.Load(), probeRequests.Load(), len(*manifest.RecordingLookups), manifest.RecordingHydrationDeadline.Sub(browseAdmission))
		}
		var requests, uniqueKeys, deliveries int
		if err := database.NewRaw(`SELECT count(*),count(DISTINCT d.cache_key),count(DISTINCT o.river_job_id)
			FROM matching_provider_dependency d JOIN operation o ON o.id=d.request_id
			WHERE d.parent_run_id=? AND o.kind='provider_recording_lookup'`, parentID).
			Scan(ctx, &requests, &uniqueKeys, &deliveries); err != nil ||
			requests != len(wantRecordingIDs) || uniqueKeys != requests || deliveries != requests {
			t.Fatalf("recording requests=%d keys=%d jobs=%d err=%v", requests, uniqueKeys, deliveries, err)
		}
		var deadlineWake time.Time
		if err := database.NewRaw(`SELECT river_job.scheduled_at FROM matching_delivery
			JOIN river_job ON river_job.id=matching_delivery.river_job_id
			WHERE matching_delivery.run_id=? AND matching_delivery.consumed_at IS NULL AND river_job.state='scheduled'`,
			parentID).Scan(ctx, &deadlineWake); err != nil || deadlineWake.Sub(*manifest.RecordingHydrationDeadline).Abs() > time.Microsecond {
			t.Fatalf("durable timeout wake=%v manifest deadline=%v err=%v", deadlineWake, manifest.RecordingHydrationDeadline, err)
		}
		if options.recordingOutage {
			n := request.RequestGeneration
			if err := inventory.AcknowledgeCurrentRequest(ctx, group.ID, n); err != nil {
				t.Fatal(err)
			}
			var acknowledged bool
			if err := database.NewRaw(`SELECT requested_generation=? AND reconciled_generation=? AND catalog_apply_receipt IS NULL
				FROM incoming_matching_generation WHERE group_id=?`, n, n, group.ID).Scan(ctx, &acknowledged); err != nil || !acknowledged {
				t.Fatalf("expected ACK %d without a catalog apply: %v", n, err)
			}
			runProviderDelivery((*manifest.RecordingLookups)[1].RequestID)
			runMatchingDelivery(nextWake())
			assertParentWaiting("waiting_provider")
			failed := runProviderDelivery((*manifest.RecordingLookups)[0].RequestID, persistence.MusicBrainzUnavailableStage)
			var proven bool
			if err := database.NewRaw(`SELECT diag.musicbrainz_attempts=3 AND diag.river_attempt=2 AND d.river_attempt=1
				FROM operation_delivery_diagnostic diag JOIN provider_musicbrainz_delivery d ON d.job_id=diag.river_job_id
				WHERE diag.operation_id=? AND d.state='failed' AND d.status=503`, failed.ID).Scan(ctx, &proven); err != nil ||
				!proven || outageAttempts.Load() != 3 || probeRequests.Load() != 1 {
				t.Fatalf("expected two resets then 503, attempts=%d HTTP responses=%d proof=%v err=%v", outageAttempts.Load(), probeRequests.Load(), proven, err)
			}
			runMatchingDelivery(nextWake())
			pending, err := inventory.ReadPendingCurrentRequests(ctx)
			if err != nil || len(pending) != 1 || pending[0].GroupID != group.ID ||
				pending[0].ReconciledGeneration != n || pending[0].RequestedGeneration != n+1 {
				t.Fatalf("expected one request after ACK %d: %+v, %v", n, pending, err)
			}
			outage, err := persistence.NewIncomingMatchCandidateRepository(database).CurrentMatchingMusicBrainzOutageFallback(ctx, group.ID, n+1)
			if err != nil || outage != parentID {
				t.Fatalf("required recording outage owner=%s, want %s: %v", outage, parentID, err)
			}
			return
		}
		if options.recoveredRecording {
			runProviderDelivery((*manifest.RecordingLookups)[0].RequestID, persistence.MusicBrainzUnavailableStage)
		}
		for i, lookup := range *manifest.RecordingLookups {
			if lookup.RecordingID != wantRecordingIDs[i] {
				t.Fatalf("expected recording lookup for %s, got %s", wantRecordingIDs[i], lookup.RecordingID)
			}
			if i == 0 && options.recoveredRecording {
				firstRecordingUnavailable.Store(false)
				replacement, err := fetch.StartProviderOperation(ctx, "recording_lookup", lookup.RecordingID, 0, 0, true)
				if err != nil {
					t.Fatalf("start independent recording lookup: %v", err)
				}
				// A second service has no in-memory cooldown from the first
				// request. Both services persist to the same exact scope.
				alternateFactory := service.NewProviderFactory(registry, nil, nil, server.Client(), nil)
				alternateFetch := service.NewProviderFetchService(registry, alternateFactory, cache).WithDurableOperations(repository, client)
				runProviderDeliveryWith(NewProviderFetchWorker(alternateFetch, operations), replacement.ID)
				assertRequiredRecordingCacheProof(t, ctx, database, repository, cache, sourceID, configuration.Identity, lookup, parentID, true)
				key := "recording-lookup:" + lookup.RecordingID
				if _, err := database.NewRaw(`UPDATE provider_response_cache SET fetched_at=?
					WHERE provider_source_id=? AND cache_key=?`, manifest.RecordingHydrationDeadline.Add(time.Second), sourceID, key).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				late, err := repository.GetMatchingRecordingHydrationWait(ctx, parentID)
				if err != nil || !late.Expired || late.RecordingID != lookup.RecordingID {
					t.Fatalf("late exact recording card passed deadline: wait=%+v err=%v", late, err)
				}
			} else if i == 0 {
				// Another caller can fill a card after admission. The owned
				// delivery should settle by reusing that valid direct card.
				if _, err := fetch.LookupRecording(ctx, lookup.RecordingID); err != nil {
					t.Fatalf("fill a queued recording card: %v", err)
				}
				assertRequiredRecordingCacheProof(t, ctx, database, repository, cache, sourceID, configuration.Identity, lookup, parentID, false)
				runProviderDelivery(lookup.RequestID, "provider_cache_reused")
			} else if !options.recoveredRecording {
				// The first card's wake parked the selected current route.
				// An unrelated request now supplies the final exact card;
				// its own original dependency is deliberately left queued.
				alternateFactory := service.NewProviderFactory(registry, nil, nil, server.Client(), nil)
				alternateFetch := service.NewProviderFetchService(registry, alternateFactory, cache).WithDurableOperations(repository, client)
				replacement, err := alternateFetch.StartProviderOperation(ctx, "recording_lookup", lookup.RecordingID, 0, 0, true)
				if err != nil {
					t.Fatalf("start independent final recording lookup: %v", err)
				}
				runProviderDeliveryWith(NewProviderFetchWorker(alternateFetch, operations), replacement.ID)
			} else {
				runProviderDelivery(lookup.RequestID)
			}
			if i < len(wantRecordingIDs)-1 && !options.recoveredRecording {
				runMatchingDelivery(nextWake())
				assertParentWaiting("waiting_provider")
			}
		}
		if options.recoveredRecording {
			wait, err := repository.GetMatchingRecordingHydrationWait(ctx, parentID)
			if err != nil || !wait.Expired {
				t.Fatalf("historical recording wave was not expired: wait=%+v err=%v", wait, err)
			}
		}
	}
	runMatchingDelivery(nextWake())
	parentAfterHydration, err := repository.GetOperation(ctx, parentID)
	if err != nil || parentAfterHydration.State != "queued" || parentAfterHydration.Stage != "evaluation_queued" || parentAfterHydration.RiverJobID == nil {
		t.Fatalf("hydration did not queue current calculation: operation=%+v err=%v", parentAfterHydration, err)
	}
	evaluationJobID := *parentAfterHydration.RiverJobID
	currentJob, err := client.JobGet(ctx, evaluationJobID)
	if err != nil || currentJob.Kind != (persistence.CurrentArtistCalculationJobArgs{}).Kind() {
		t.Fatalf("canonical acquisition did not enqueue distinct current computation: job=%+v err=%v", currentJob, err)
	}
	setMatchingRiverJobRunning(t, ctx, database, evaluationJobID)
	currentWorker := NewCurrentArtistCalculationWorker(repository, client, operations)
	if err := currentWorker.Work(ctx, &river.Job[persistence.CurrentArtistCalculationJobArgs]{
		JobRow: &rivertype.JobRow{ID: evaluationJobID, Attempt: 1},
		Args:   persistence.CurrentArtistCalculationJobArgs{OperationID: parentID},
	}); err != nil {
		t.Fatal(err)
	}
	results := persistence.NewIncomingMatchCandidateRepository(database)
	header, _, err := results.Get(ctx, group.ID)
	if err != nil || header == nil || header.TargetRunID != parentID || header.ResultKind != persistence.MatchingArtistCurrentResultKind ||
		header.CurrentArtistInput == nil || !slices.Equal(header.CurrentArtistInput.ReleaseIDs, rankedHydration.ReleaseIDs) {
		t.Fatalf("canonical acquisition did not publish its current result: header=%+v err=%v", header, err)
	}
	beforeApplyRequests := providerRequests.Load()
	if probe && (browseFailures.Load() != 3 || probeRequests.Load() != 1 || beforeApplyRequests != requestsBeforeHydration+2) {
		t.Fatalf("through calculation: B failures=%d probe D=%d total D=%d", browseFailures.Load(), probeRequests.Load(), beforeApplyRequests-requestsBeforeHydration)
	}
	if fullBrowse && beforeApplyRequests != requestsBeforeHydration+1 {
		t.Fatalf("complete browse through recovered calculation made %d HTTP requests, want one", beforeApplyRequests-requestsBeforeHydration)
	}
	if wireOnly {
		result, err := database.NewRaw(`UPDATE provider_response_cache SET revision='wire-only-test-revision'
			WHERE provider_source_id=? AND cache_key=?`, sourceID, "release-lookup:"+editionMBID).Exec(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("change lookup wire revision: count=%d err=%v", n, err)
		}
		current, _, err := results.Get(ctx, group.ID)
		if err != nil || current == nil || current.EvaluationRevision != header.EvaluationRevision ||
			!reflect.DeepEqual(current.CurrentArtistInput, header.CurrentArtistInput) {
			t.Fatalf("wire-only revision changed current result: header=%+v err=%v", current, err)
		}
		releaseID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+editionMBID))
		preview, err := results.PreviewMatchingManual(ctx, group.ID, header.EvaluationRevision, releaseID, nil)
		if err != nil || preview.ProviderReleaseID != releaseID || preview.PreviewDigest == "" {
			t.Fatalf("preview after wire-only refresh: preview=%+v err=%v", preview, err)
		}
	}
	var apply struct {
		ID      uuid.UUID
		JobID   int64 `bun:"river_job_id"`
		Attempt int
	}
	if err := database.NewRaw(`SELECT op.id,op.river_job_id,op.attempt
		FROM matching_apply_request request JOIN operation op ON op.id=request.apply_operation_id
		WHERE request.parent_run_id=? AND request.group_id=? AND request.schema_version=?`,
		parentID, group.ID, persistence.CurrentArtistApplySchemaVersion).Scan(ctx, &apply); err != nil {
		t.Fatalf("read durable current artist automatic apply: %v", err)
	}
	var scoped bool
	if err := database.NewRaw(`SELECT kind=? AND queue=? AND args=jsonb_build_object('operation_id',?::text)
		FROM river_job WHERE id=?`, persistence.MatchingApplyOperationKind, persistence.MatchingLocalQueue, apply.ID.String(), apply.JobID).
		Scan(ctx, &scoped); err != nil || !scoped {
		t.Fatalf("apply delivery does not name only its operation: scoped=%v err=%v", scoped, err)
	}
	if options.supersededApply {
		if _, err := database.NewRaw(`UPDATE incoming_match_evaluation SET evaluation_revision='newer-current-result',
			calc_order=nextval('incoming_match_calculation_start_seq') WHERE group_id=?`, group.ID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setMatchingRiverJobRunning(t, ctx, database, apply.JobID)
	if err := applyWorker.Work(ctx, &river.Job[persistence.MatchingApplyOperationArgs]{
		JobRow: &rivertype.JobRow{ID: apply.JobID, Attempt: apply.Attempt},
		Args:   persistence.MatchingApplyOperationArgs{OperationID: apply.ID},
	}); err != nil {
		t.Fatalf("run current artist automatic apply worker: %v", err)
	}
	wantOutcome := "applied"
	if options.supersededApply {
		wantOutcome = "stale"
	}
	var outcome string
	if err := database.NewRaw(`SELECT outcome FROM matching_apply_receipt WHERE apply_operation_id=? AND group_id=?`,
		apply.ID, group.ID).Scan(ctx, &outcome); err != nil || outcome != wantOutcome {
		t.Fatalf("current artist automatic apply receipt=%q err=%v; want %s", outcome, err, wantOutcome)
	}
	// A replacement grant or River job can leave both counts unchanged.
	publicationState := func() string {
		t.Helper()
		want := 0
		if options.autoPublish {
			want = 1
		}
		kind := (persistence.PublicationAutoAlbumArgs{}).Kind()
		var albums, wakes, operations int
		var state string
		if err := database.NewRaw(`SELECT
			(SELECT count(*) FROM publication_automatic_album),
			(SELECT count(*) FROM river_job WHERE kind=?),
			(SELECT count(*) FROM operation WHERE kind=?),
			COALESCE((SELECT jsonb_build_array(a,j)::text FROM publication_automatic_album a
				JOIN scan_pipeline_album p USING (apply_operation_id)
				JOIN river_job j ON j.id=p.job_id
				WHERE a.apply_operation_id=? AND j.kind=? AND j.queue=?
				AND j.args=jsonb_build_object('apply_operation_id',a.apply_operation_id,'delivery',a.album_delivery)
				AND jsonb_array_length(a.scope)=1 AND a.scope->0->'work_ids'=jsonb_build_array(?::uuid)), '')`,
			kind, (publication.TrackArgs{}).Kind(), apply.ID, kind, persistence.PublicationAutoAlbumQueue, fixture.work.ID).
			Scan(ctx, &albums, &wakes, &operations, &state); err != nil || albums != want || wakes != want ||
			operations != 0 || options.autoPublish && state == "" {
			t.Fatalf("first publication after apply %s: albums=%d wakes=%d operations=%d state=%s err=%v", apply.ID, albums, wakes, operations, state, err)
		}
		return state
	}
	var originalPublication string
	if options.lateLocal {
		originalPublication = publicationState()
		if corrected {
			checkLateLocalAuthority(t, ctx, database, group.ID, parentID)
		}
		pending, err := inventory.ReadPendingCurrentRequests(ctx)
		if err != nil || len(pending) != 1 || pending[0].GroupID != group.ID || !pending[0].ResumeLocal {
			t.Fatalf("missing Local continuation after MB apply: %+v, %v", pending, err)
		}
		resumeCatalogs()
		if got := publicationState(); got != originalPublication {
			t.Fatalf("late Local changed first publication: %s → %s", originalPublication, got)
		}
	}
	if providerRequests.Load() != beforeApplyRequests {
		t.Fatalf("manual preview or automatic apply fetched from the provider: %d → %d", beforeApplyRequests, providerRequests.Load())
	}
	if options.supersededApply {
		current, _, err := results.Get(ctx, group.ID)
		if err != nil || current == nil || current.EvaluationRevision != "newer-current-result" {
			t.Fatalf("obsolete apply changed the newer result: header=%+v err=%v", current, err)
		}
		var links int
		if err := database.NewRaw(`SELECT count(*) FROM track_source`).Scan(ctx, &links); err != nil || links != 0 {
			t.Fatalf("obsolete apply materialized %d track sources: %v", links, err)
		}
	}
	publishMB := func() uuid.UUID {
		t.Helper()
		delivery := scheduledAutomaticAlbumDelivery(t, ctx, database, apply.ID)
		album, err := repository.ReadPublicationAutoAlbumDelivery(ctx, apply.ID, delivery)
		if err != nil || album == nil {
			t.Fatalf("read automatic album after current artist apply: %+v, %v", album, err)
		}
		if len(album.Scope) != 1 || !slices.Equal(album.Scope[0].WorkIDs, []uuid.UUID{fixture.work.ID}) {
			t.Fatalf("automatic album scope does not name only the analyzed source: %+v", album.Scope)
		}
		verifyAutomaticMatchedAlbumWaitsForSavedCover(t, ctx, fixture, repository, client, *album, editionMBID)
		installIndependentFirstPublication(t, ctx, fixture, client, album.Scope[0].PositionID)
		return album.Scope[0].PositionID
	}
	if independentAnalysis {
		assertPendingAnalysis()
		assertOptionalReleaseEnrichmentPending(t, ctx, database, sourceID, editionMBID)
		publishMB()
		assertPendingAnalysis()
		assertOptionalReleaseEnrichmentPending(t, ctx, database, sourceID, editionMBID)
	}
	if localEdition != uuid.Nil {
		restart := persistence.NewIncomingMatchCandidateRepository(database).WithRiverInserter(client)
		if err := restart.ResolveCatalogSelection(ctx, group.ID, request.RequestGeneration); err != nil {
			t.Fatalf("replay completed catalog selection: %v", err)
		}
		if options.lateLocal && publicationState() != originalPublication {
			t.Fatalf("catalog replay changed first publication for %s", apply.ID)
		}
		var preserved bool
		err := database.NewRaw(`SELECT EXISTS (SELECT FROM incoming_matching_generation g
			JOIN incoming_match_evaluation e ON e.group_id=g.group_id AND e.target_run_id=g.current_run_id
			WHERE g.group_id=? AND g.current_run_id=? AND g.requested_generation=? AND g.reconciled_generation=g.requested_generation
			AND g.catalog_apply_receipt->>'code'='musicbrainz'
			AND g.catalog_apply_receipt->>'generation'=g.requested_generation::text
			AND EXISTS (SELECT FROM metadata_edition d JOIN release_track r ON r.release_id=d.release_id
				JOIN provider_local_release b ON b.local_release_id=d.release_id AND b.provider_id<>d.provider_id
				JOIN provider_local_track t ON t.local_track_id=r.track_id AND t.provider_id=b.provider_id
					AND t.binding_release_id=b.provider_release_id
				WHERE d.release_id=(g.catalog_apply_receipt->>'local_release_id')::uuid AND d.position_id IS NULL
				AND d.provider_release_id=(g.catalog_apply_receipt->>'provider_release_id')::uuid AND NOT d.pinned
				AND d.admitted=? AND b.method='automatic' AND t.method='automatic'
				AND b.provider_release_id=(g.local_catalog_result#>>'{evidence,evaluation_decision,selected_release,provider_release_id}')::uuid
				AND r.id=(g.catalog_apply_receipt->'positions'->(e.evaluation_evidence#>>'{evaluation_decision,assignments,0,file_member_id}')->>'position_id')::uuid)
			AND g.local_catalog_result->>'generation'=g.requested_generation::text
			AND g.local_catalog_result#>>'{evidence,evaluation_decision,outcome}'='unique'
			AND g.local_catalog_result#>>'{evidence,evaluation_decision,selected_release,provider_release_id}'=?
			AND jsonb_array_length(g.local_catalog_result#>'{evidence,evaluation_decision,assignments}')=?
			AND e.evaluation_revision=? AND jsonb_array_length(e.evaluation_evidence#>'{evaluation_decision,assignments}')=1)
			AND (SELECT count(*)=1 AND bool_and(apply_operation_id=?) FROM matching_apply_request)
			AND (SELECT count(*)=1 FROM track_source)`,
			group.ID, parentID, request.RequestGeneration, independentAnalysis, localEdition.String(), wantMembers, header.EvaluationRevision, apply.ID).Scan(ctx, &preserved)
		if err != nil || !preserved {
			t.Fatalf("catalog replay lost evidence or changed the MB assignment: %v", err)
		}
	}
	if independentAnalysis {
		activity, err := persistence.ReadIncomingMembershipActivity(ctx, database, group.ID)
		if err != nil || !activity.ReviewOnly || len(activity.ActiveLocations) != 1 || activity.ActiveLocations[0].WorkID != remainder {
			t.Fatalf("expected only the bonus track for review: %+v, %v", activity, err)
		}
	}
	var publishedPosition uuid.UUID
	if options.autoPublish {
		publishedPosition = publishMB()
	}
	if independentAnalysis || options.autoPublish {
		var solePublication bool
		if err := database.NewRaw(`SELECT EXISTS (SELECT FROM automatic_publication_outcome a
			JOIN publication_result_receipt r ON r.operation_id=a.publication_operation_id
				AND r.position_id=a.position_id AND r.output_epoch=a.output_epoch
			JOIN track_publication p ON p.position_id=r.position_id AND p.epoch=r.output_epoch AND p.generation=r.generation
			JOIN metadata_edition_track m ON m.position_id=p.position_id
				AND (p.metadata_provider_id,p.metadata_release_id,p.metadata_track_id)=(m.provider_id,m.provider_release_id,m.provider_track_id)
			WHERE a.apply_operation_id=? AND a.state='admitted')
			AND NOT EXISTS (SELECT FROM publication_automatic_album)
			AND (SELECT count(*)=1 FROM publication_result_receipt)
			AND (SELECT count(*)=1 FROM operation WHERE kind=?)
			AND (SELECT count(*)=1 FROM track_publication)`, apply.ID, (publication.TrackArgs{}).Kind()).Scan(ctx, &solePublication); err != nil || !solePublication {
			t.Fatalf("expected a single MB publication after replay: %v", err)
		}
		if err := repository.SetCatalogPolicy(ctx, "local", 5, true); err != nil {
			t.Fatal(err)
		}
		// The manual release_mbid clear requires a proven output. The late
		// release and track links alone cannot resolve the Local artist credits.
		blocked, err := repository.PreviewCatalogPriorities(ctx)
		if err != nil || len(blocked.Albums) != 1 || blocked.Albums[0].Reason != "fixed" ||
			blocked.Albums[0].Current == nil || blocked.Albums[0].Current.Code != "musicbrainz" ||
			blocked.Albums[0].Proposed != nil || blocked.Albums[0].PinnedPositions != 0 {
			t.Fatalf("unbound Local artist allowed a switch: %+v, %v", blocked, err)
		}
		// Supply only the known artist identity shared by both Local credits.
		linked, err := database.NewRaw(testpostgres.BindingSQL("artist", `
			SELECT c.provider_id,c.artist_id,a.artist_id,'manual',NULL
			FROM provider_release_artist_credit c JOIN release_artist a ON a.release_id=? AND a.position=0
			JOIN local_release l ON l.id=a.release_id
			WHERE c.release_id=? AND c.present
			AND l.metadata#>>'{local_metadata,desired,release_mbid,authority}'='manual'
			AND l.metadata#>>'{local_metadata,desired,release_mbid,state}'='explicit_empty'`),
			blocked.Albums[0].ReleaseID, localEdition).Exec(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := linked.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("linked %d Local artists, want one: %v", n, err)
		}
		preview, err := repository.PreviewCatalogPriorities(ctx)
		if err != nil || len(preview.Albums) != 1 || preview.Albums[0].Current == nil || preview.Albums[0].Current.Code != "musicbrainz" ||
			preview.Albums[0].Proposed == nil || preview.Albums[0].Proposed.ProviderReleaseID != localEdition ||
			preview.Albums[0].Coverage == nil || *preview.Albums[0].Coverage != (persistence.CatalogPriorityCoverage{Covered: 1, Total: 1}) ||
			preview.Albums[0].Reason != "change" || providerRequests.Load() != beforeApplyRequests {
			t.Fatalf("preview must reuse the linked Local edition: %+v, %v", preview, err)
		}
		if options.autoPublish {
			var current string
			var requested int64
			if err := database.NewRaw(`SELECT to_jsonb(p)::text, COALESCE(q.requested_generation,0)
				FROM track_publication p LEFT JOIN publication_reconciliation_request q
				ON q.position_id=p.position_id AND q.output_epoch=p.epoch WHERE p.position_id=?`,
				publishedPosition).Scan(ctx, &current, &requested); err != nil {
				t.Fatal(err)
			}
			// Local changes can share one pending current wake across groups before River dispatch.
			searchWork := func() string {
				t.Helper()
				var snapshot string
				if err := database.NewRaw(`SELECT jsonb_build_array(
					(SELECT jsonb_build_array(requested_generation,pending_local_editions)
						FROM incoming_matching_generation WHERE group_id=?),
					(SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'),
					(SELECT jsonb_agg(s ORDER BY s.group_id,s.release_id,s.code)
						FROM catalog_search_schedule s WHERE s.group_id=? OR s.release_id=?),
					(SELECT jsonb_agg(id ORDER BY id) FROM river_job WHERE kind IN (?,?,?,?,?)))::text`,
					group.ID, group.ID, preview.Albums[0].ReleaseID, (persistence.PublishedSearchArgs{}).Kind(),
					persistence.IncomingMatchingReconcileJobKind, (persistence.MatchingEvaluationWakeArgs{}).Kind(),
					(persistence.CurrentArtistCalculationJobArgs{}).Kind(), (service.ProviderFetchOperationArgs{}).Kind()).Scan(ctx, &snapshot); err != nil {
					t.Fatal(err)
				}
				return snapshot
			}
			beforeConfirm := searchWork()
			if result, err := repository.ConfirmCatalogPriorities(ctx, uuid.New(), preview.Token); err != nil || result.Applied != 1 {
				t.Fatalf("confirm late Local edition: %+v, %v", result, err)
			}
			var pending bool
			if err := database.NewRaw(`SELECT EXISTS (SELECT FROM publication_reconciliation_request q
				JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id)
				JOIN track_publication p ON p.position_id=q.position_id AND p.epoch=q.output_epoch
				JOIN metadata_edition e ON e.release_id=? AND e.position_id IS NULL
				JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=p.position_id
				WHERE p.metadata_release_id<>e.provider_release_id AND e.admitted AND NOT e.pinned AND e.provider_release_id=?
				AND p.position_id=? AND to_jsonb(p)=?::jsonb AND q.requested_generation>?
				AND q.requested_generation>q.reconciled_generation AND d.generation=q.requested_generation
				AND d.scope='local_album_review' AND d.provider_delta IS NULL)`,
				preview.Albums[0].ReleaseID, localEdition, publishedPosition, current, requested).Scan(ctx, &pending); err != nil || !pending {
				t.Fatalf("expected new Local review with unchanged MB CURRENT: %v", err)
			}
			first, err := repository.ReadLibraryFirstPublicationContext(ctx, preview.Albums[0].ReleaseID, publishedPosition)
			if err != nil || first == nil || first.MetadataReleaseID != localEdition {
				t.Fatalf("expected selected Local edition %s: %v", localEdition, err)
			}
			runtime, err := registry.ReadPublicationPlanningSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			input, desired, err := persistence.LocalReviewTagInput(first, runtime.PublicationPathTemplate)
			if err != nil || len(input.Patch) == 0 || !slices.Equal(desired["ALBUM"], []string{"Local Album"}) {
				t.Fatalf("expected Local review to change the MB album: %v, %v", desired["ALBUM"], err)
			}
			if after := searchWork(); after != beforeConfirm {
				t.Fatalf("priority confirmation changed search work: %s → %s", beforeConfirm, after)
			}
			if got := providerRequests.Load(); got != beforeApplyRequests {
				t.Fatalf("priority confirmation fetched from the provider: %d → %d", beforeApplyRequests, got)
			}
			return
		}
		if err := repository.SetCatalogPolicy(ctx, "local", 20, true); err != nil {
			t.Fatal(err)
		}
		t.Run("published edition restart between positions", func(t *testing.T) {
			checkPublishedEditionRestart(t, ctx, fixture, client, key, editionMBID, recordingID)
		})
		assertPendingAnalysis()
	}
}

// The winner has hidden the files. Exercise the same frozen target used by
// late Local, then roll back both authority changes before the real delivery.
func checkLateLocalAuthority(t *testing.T, ctx context.Context, db *bun.DB, group, run uuid.UUID) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var raw string
	if err := tx.NewRaw(`SELECT (a.intent->'layout_target')::text
		FROM matching_acquisition a JOIN matching_run_target t ON t.run_id=a.run_id
		JOIN incoming_group g ON g.id=t.group_id
		WHERE a.run_id=? AND g.id=? AND g.manual AND t.authority_revision=2`, run, group).Scan(ctx, &raw); err != nil {
		t.Fatal(err)
	}
	if _, err := persistence.RecheckMatchingLayoutTargetTx(ctx, tx, group, json.RawMessage(raw)); err != nil {
		t.Fatalf("admitted Local target: %v", err)
	}
	for _, mode := range []string{"manual", "automatic"} {
		if _, err := tx.ExecContext(ctx, `UPDATE incoming_group_matching_authority
			SET mode=?,revision=revision+1 WHERE group_id=?`, mode, group); err != nil {
			t.Fatal(err)
		}
		if _, err := persistence.RecheckMatchingLayoutTargetTx(ctx, tx, group, json.RawMessage(raw)); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("late Local after authority changed to %s: %v", mode, err)
		}
	}
}

func assertRequiredRecordingCacheProof(t *testing.T, ctx context.Context, db *bun.DB, repository *persistence.SetupManagerRepository,
	cache *persistence.ProviderCacheRepository, sourceID uuid.UUID, identity string, lookup persistence.MatchingRecordingLookup,
	parentID uuid.UUID, failed bool,
) {
	t.Helper()
	key := "recording-lookup:" + lookup.RecordingID
	original, err := cache.GetCurrentCachedResponse(ctx, sourceID, key, identity)
	if err != nil || original == nil {
		t.Fatalf("read direct card for cache proof: %v", err)
	}
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: sourceID, ConfigurationIdentity: identity}
	for _, invalid := range []struct {
		name, identity, payload string
	}{
		{name: "prior configuration", identity: identity + "-previous", payload: string(original.Payload)},
		{name: "different valid observation", identity: identity, payload: fmt.Sprintf(`{"id":%q,"title":"Other Observation","artist-credit":[],"releases":[]}`, lookup.RecordingID)},
	} {
		if _, err := db.NewRaw(`UPDATE provider_response_cache SET accepted_configuration_identity=?,payload=?::jsonb
			WHERE provider_source_id=? AND cache_key=?`, invalid.identity, invalid.payload, sourceID, key).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		_, missing, err := repository.ReadMatchingRequiredRecordingCards(ctx, scope, []string{lookup.RecordingID})
		if err != nil || !slices.Equal(missing, []string{lookup.RecordingID}) {
			t.Fatalf("%s was accepted as a matching card: missing=%v err=%v", invalid.name, missing, err)
		}
		wait, err := repository.GetMatchingRecordingHydrationWait(ctx, parentID)
		if err != nil || wait.Failed != failed || !wait.Pending || (failed && wait.RecordingID != lookup.RecordingID) {
			t.Fatalf("%s passed recording wait: wait=%+v err=%v", invalid.name, wait, err)
		}
		if !failed {
			reusable, err := cache.CanReuseRecordingLookupForMatching(ctx, lookup.RequestID, original, lookup.RecordingID, identity)
			if err != nil || reusable {
				t.Fatalf("%s was reusable for the recording delivery: reusable=%t err=%v", invalid.name, reusable, err)
			}
		}
	}
	if _, err := db.NewRaw(`UPDATE provider_response_cache SET accepted_configuration_identity=?,payload=?::jsonb
		WHERE provider_source_id=? AND cache_key=?`, identity, string(original.Payload), sourceID, key).Exec(ctx); err != nil {
		t.Fatal(err)
	}
}

type testArchiveTransport func(*http.Request) (*http.Response, error)

func (transport testArchiveTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func verifyAutomaticMatchedAlbumWaitsForSavedCover(
	t *testing.T, ctx context.Context, fixture analysisDispatchFixture, repository *persistence.SetupManagerRepository,
	client persistence.RiverInserter, album persistence.PublicationAutoAlbumRequest, editionMBID string,
) {
	t.Helper()
	db := fixture.database
	library := persistence.NewLibraryRepository(db).WithAutomaticFirstCoverWakes(client)
	metadata := service.NewLibraryMetadataService(library)
	current, err := metadata.Read(ctx, librarymetadata.ScopeRelease, album.ReleaseID, album.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	// Clearing the output tag must not remove the exact provider binding from
	// the cover gate.
	if _, err := metadata.Update(ctx, librarymetadata.ScopeRelease, album.ReleaseID, album.ReleaseID, current.Revision,
		map[string]json.RawMessage{"release_mbid": json.RawMessage(`{"state":"explicit_empty"}`)}); err != nil {
		t.Fatalf("clear the output MBID without changing the provider binding: %v", err)
	}
	archive, front, archiveUnavailable, requests := independentFrontArchive(t, editionMBID)
	derivatives := service.NewPublicationCoverDerivatives(library)
	artwork := service.NewProviderArtwork(library, archive, service.NewReleaseArtworkScheduler(library, client)).
		WithPublicationCoverDerivatives(derivatives)
	platform := tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}
	publications := service.NewLibraryPublications(repository, fixture.registry, client, platform).
		WithPublicationArtwork(artwork).WithPublicationCoverDerivatives(derivatives).WithPublicationCommands(matchingRecheckHashCommands{})
	albumWorker := NewPublicationAutoAlbumWorker(repository, publications)
	coverWorker := NewAutomaticAlbumFirstCoverWorker(publications, repository, client)
	if err := fixture.settings.Set(ctx, settings.LRCLIBEnabledKey, "false"); err != nil {
		t.Fatal(err)
	}

	deliverAlbum := func(delivery uuid.UUID) {
		t.Helper()
		if err := albumWorker.Work(ctx, &river.Job[persistence.PublicationAutoAlbumArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1},
			Args:   persistence.PublicationAutoAlbumArgs{ApplyOperationID: album.ApplyOperationID, Delivery: delivery},
		}); err != nil {
			t.Fatalf("deliver automatic album %s: %v", delivery, err)
		}
	}
	assertPublicationJobs := func(assets, installs int) {
		t.Helper()
		var gotAssets, gotInstalls int
		err := db.NewRaw(`SELECT count(*) FILTER (WHERE kind=?),count(*) FILTER (WHERE kind=?)
			FROM river_job`, (publication.AssetsArgs{}).Kind(), (publication.TrackArgs{}).Kind()).
			Scan(ctx, &gotAssets, &gotInstalls)
		if err != nil || gotAssets != assets || gotInstalls != installs {
			t.Fatalf("publication jobs assets/install = %d/%d (%v); want %d/%d", gotAssets, gotInstalls, err, assets, installs)
		}
	}

	deliverAlbum(album.Delivery)
	assertPublicationJobs(0, 0)
	if *requests != 0 {
		t.Fatalf("album admission contacted Cover Art Archive %d times", *requests)
	}
	if len(album.Scope) != 1 {
		t.Fatalf("expected one album position, got %d", len(album.Scope))
	}
	coverArgs := persistence.AutomaticAlbumFirstCoverArgs{
		ApplyOperationID: album.ApplyOperationID, Delivery: album.Delivery, ReleaseID: album.ReleaseID,
		EditionID: uuid.MustParse(editionMBID), PositionID: album.Scope[0].PositionID,
	}
	var execution persistence.AutomaticAlbumJobExecution
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
		WHERE kind=? AND args->>'apply_operation_id'=? AND args->>'edition_id'=? RETURNING id,attempt,attempted_at`,
		coverArgs.Kind(), album.ApplyOperationID.String(), editionMBID).Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	coverJob := &river.Job[persistence.AutomaticAlbumFirstCoverArgs]{
		JobRow: &rivertype.JobRow{ID: execution.ID, Attempt: execution.Attempt, AttemptedAt: execution.AttemptedAt, MaxAttempts: 5}, Args: coverArgs,
	}
	if err := coverWorker.Work(ctx, coverJob); err == nil {
		t.Fatal("temporary Cover Art Archive failure was treated as readiness")
	}
	deliverAlbum(album.Delivery)
	assertPublicationJobs(0, 0)
	*archiveUnavailable = false
	if err := coverWorker.Work(ctx, coverJob); err != nil {
		t.Fatalf("prepare exact front and wake album: %v", err)
	}
	assertIndependentFront(t, ctx, library, album.ReleaseID, editionMBID, front)
	deliverAlbum(album.Delivery)
	positionArgs := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: album.ApplyOperationID, Delivery: album.Delivery, PositionID: album.Scope[0].PositionID}
	var positionJobID int64
	if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?
		AND args->>'delivery'=? AND args->>'position_id'=?`, positionArgs.Kind(),
		positionArgs.ApplyOperationID.String(), positionArgs.Delivery.String(), positionArgs.PositionID.String()).Scan(ctx, &positionJobID); err != nil {
		t.Fatalf("read exact ready position: %v", err)
	}
	setMatchingRiverJobRunning(t, ctx, db, positionJobID)
	var positionAttemptedAt *time.Time
	if err := db.NewRaw(`SELECT attempted_at FROM river_job WHERE id=?`, positionJobID).Scan(ctx, &positionAttemptedAt); err != nil {
		t.Fatal(err)
	}
	if err := NewAutomaticAlbumPositionWorker(publications, repository, nil).Work(ctx, &river.Job[persistence.AutomaticAlbumPositionArgs]{
		JobRow: &rivertype.JobRow{ID: positionJobID, Attempt: 1, AttemptedAt: positionAttemptedAt}, Args: positionArgs,
	}); err != nil {
		t.Fatalf("admit ready automatic album position: %v", err)
	}
	assertPublicationJobs(0, 1)
	outcomes, err := repository.ListRecentAutomaticPublicationOutcomes(ctx)
	if err != nil || len(outcomes) != 1 || outcomes[0].State != "admitted" ||
		outcomes[0].PositionID != positionArgs.PositionID || outcomes[0].PublicationOperationID == nil {
		t.Fatalf("first publication admission outcome: %+v, %v", outcomes, err)
	}
	var published bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM track_publication WHERE position_id=?)`, positionArgs.PositionID).Scan(ctx, &published); err != nil || published {
		t.Fatalf("admission was reported before a file existed: track_publication=%t error=%v", published, err)
	}
	var coverReceipts int
	if err := db.NewRaw(`SELECT count(*) FROM publication_attempt_cover_input
		WHERE position_id=? AND release_id=? AND state='value' AND image_bytes=?`,
		album.Scope[0].PositionID, album.ReleaseID, front).Scan(ctx, &coverReceipts); err != nil || coverReceipts != 1 {
		t.Fatalf("publication did not freeze exact edition cover: count=%d err=%v", coverReceipts, err)
	}
}

// matchingReconciliationRegistrationWorker lets the integration fixture insert
// the durable outbox job; the test explicitly drives the claimed admission path.
type matchingReconciliationRegistrationWorker struct {
	river.WorkerDefaults[persistence.IncomingMatchingReconcileJobArgs]
}

func (*matchingReconciliationRegistrationWorker) Work(context.Context, *river.Job[persistence.IncomingMatchingReconcileJobArgs]) error {
	return nil
}
