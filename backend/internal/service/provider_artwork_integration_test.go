//go:build integration

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// TestProviderArtworkGalleryResumesVerifiedOriginalWithPostgreSQL exercises the
// real Cover Art Archive client against a scripted transport and the real cache
// repository. The front is downloaded first, so the gallery listing must reuse
// its verified bytes, retain them across a failed attempt and a service
// restart, and transfer only the missing original on resume.
func TestProviderArtworkGalleryResumesVerifiedOriginalWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repository := persistence.NewLibraryRepository(db)
	mbid := uuid.NewString()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)

	frontPNG := providerArtworkPNG(t, color.RGBA{R: 255, A: 255})
	backPNG := providerArtworkPNG(t, color.RGBA{G: 255, A: 255})
	transport := newProviderArtworkIntegrationTransport(t, mbid,
		`{"images":[{"id":1001,"front":true,"types":["Front"]},{"id":2002,"back":true,"types":["Back"]}]}`)
	transport.addArchive("1001", frontPNG, false)
	transport.addArchive("2002", backPNG, true) // first archive.org response is a 404
	transport.frontImageID = "1001"

	first := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := first.EnsureFront(ctx, mbid); err != nil {
		t.Fatalf("ensure front: %v", err)
	}
	front, err := repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || !front.Found || !bytes.Equal(front.Data, frontPNG) || front.ImageID == nil || *front.ImageID != "1001" {
		t.Fatalf("front after download = %#v, %v", front, err)
	}
	// The front redirect names the exact numeric original. It must be stored
	// once in the image cache as an unlisted row until the gallery lists it.
	frontOriginal, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "1001")
	if err != nil || frontOriginal.Listed || !frontOriginal.Cached || !bytes.Equal(frontOriginal.Data, frontPNG) {
		t.Fatalf("front original before gallery listing = %#v, %v", frontOriginal, err)
	}
	if got := transport.countURL(transport.archiveURL("1001")); got != 1 {
		t.Fatalf("archive.org front transfers = %d, want 1", got)
	}

	if err := first.EnsureGallery(ctx, mbid); err == nil {
		t.Fatal("gallery with a redirected 404 returned no error")
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil {
		t.Fatal(err)
	}
	if state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete {
		t.Fatal("failed gallery was marked complete")
	}
	if len(state.Images) != 2 {
		t.Fatalf("gallery listing after failure = %#v", state.Images)
	}
	if !state.Images[0].Cached || state.Images[1].Cached {
		t.Fatalf("gallery cache after failure = %#v", state.Images)
	}
	if got := transport.countURL(transport.imageURL("1001")); got != 0 {
		t.Fatalf("numeric request for already verified original = %d, want 0", got)
	}
	if got := transport.countURL(transport.imageURL("2002")); got != 1 {
		t.Fatalf("numeric requests for missing original = %d, want 1", got)
	}
	if got := transport.countURL(transport.archiveURL("2002")); got != 1 {
		t.Fatalf("archive.org transfers for missing original = %d, want 1", got)
	}

	assertProviderArtworkRead(t, ctx, first, mbid, "", frontPNG)
	assertProviderArtworkRead(t, ctx, first, mbid, "1001", frontPNG)

	archiveOneBefore := transport.countURL(transport.archiveURL("1001"))
	numericOneBefore := transport.countURL(transport.imageURL("1001"))
	archiveTwoBefore := transport.countURL(transport.archiveURL("2002"))
	listBefore := transport.countURL(transport.listingURL())
	frontBefore := transport.countURL(transport.frontURL())

	// Recreate the service on the same database. The new instance has no
	// in-memory cache and must resume from durable rows only.
	restarted := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := restarted.EnsureFront(ctx, mbid); err != nil {
		t.Fatalf("resume front after service restart: %v", err)
	}
	if got := transport.countURL(transport.frontURL()); got != frontBefore {
		t.Fatalf("front endpoint requests changed from %d to %d", frontBefore, got)
	}
	if err := restarted.EnsureGallery(ctx, mbid); err != nil {
		t.Fatalf("resume gallery after service restart: %v", err)
	}
	if got := transport.countURL(transport.archiveURL("1001")); got != archiveOneBefore {
		t.Fatalf("archive.org transfers for retained original changed from %d to %d", archiveOneBefore, got)
	}
	if got := transport.countURL(transport.imageURL("1001")); got != numericOneBefore {
		t.Fatalf("numeric requests for retained original changed from %d to %d", numericOneBefore, got)
	}
	if got := transport.countURL(transport.archiveURL("2002")); got != archiveTwoBefore+1 {
		t.Fatalf("archive.org transfers for resumed original = %d, want %d", got, archiveTwoBefore+1)
	}
	if got := transport.countURL(transport.listingURL()); got != listBefore+1 {
		t.Fatalf("gallery listings after resume = %d, want %d", got, listBefore+1)
	}

	state, err = repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete {
		t.Fatalf("gallery status after resume = %q, %v", state.GalleryStatus, err)
	}
	retained, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "1001")
	if err != nil || !retained.Listed || !retained.Cached || !bytes.Equal(retained.Data, frontPNG) {
		t.Fatalf("retained original after resume = %#v, %v", retained, err)
	}
	transferred, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "2002")
	if err != nil || !transferred.Listed || !transferred.Cached || !bytes.Equal(transferred.Data, backPNG) {
		t.Fatalf("resumed original after resume = %#v, %v", transferred, err)
	}

	assertProviderArtworkRead(t, ctx, restarted, mbid, "", frontPNG)
	assertProviderArtworkRead(t, ctx, restarted, mbid, "1001", frontPNG)
	assertProviderArtworkRead(t, ctx, restarted, mbid, "2002", backPNG)
	images, err := restarted.ListImages(ctx, mbid)
	if err != nil || len(images) != 2 || images[0].ID != "1001" || images[1].ID != "2002" {
		t.Fatalf("complete gallery listing = %#v, %v", images, err)
	}
}

func seedAppleFrontForCAARefresh(t *testing.T, db *bun.DB, provider *ProviderArtwork, mbid string) {
	t.Helper()
	ctx := t.Context()
	if err := persistence.NewLibraryRepository(db).SaveAppleMusicReleaseFront(ctx, mbid,
		"https://music.apple.com/us/album/42", providerArtworkPNG(t, color.White), "image/png"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('media_provider_policy','{"covers":["caa","apple_music"]}')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	provider.policy = &imagePolicyFixture{policy: domain.MediaPolicy{Covers: []string{"caa", "apple_music"}}}
}

// TestProviderArtworkRestoredFrontReusesGalleryOriginalWithPostgreSQL covers the
// reverse order: the exact front endpoint fails first, the numeric gallery
// original is downloaded later, and a restored front request proves identity
// from the canonical redirect without fetching archive.org again.
func TestProviderArtworkRestoredFrontReusesGalleryOriginalWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repository := persistence.NewLibraryRepository(db)
	mbid := uuid.NewString()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)

	originalPNG := providerArtworkPNG(t, color.RGBA{B: 255, A: 255})
	transport := newProviderArtworkIntegrationTransport(t, mbid,
		`{"images":[{"id":1001,"front":true,"types":["Front"]}]}`)
	transport.addArchive("1001", originalPNG, true) // the first front attempt gets a redirected 404
	transport.frontImageID = "1001"

	first := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := first.EnsureFront(ctx, mbid); err == nil {
		t.Fatal("redirected 404 front returned no error")
	}
	front, err := repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Checked || front.Found {
		t.Fatalf("front after temporary failure = %#v, %v", front, err)
	}
	if got := transport.countURL(transport.archiveURL("1001")); got != 1 {
		t.Fatalf("archive.org front attempts = %d, want 1", got)
	}

	// A checkpoint for another MIME is not authority granted by either the
	// PNG gallery download or the later cache link.
	if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
		ImageID: "1001", MIME: "image/jpeg", ETag: `"jpeg"`, TotalSizeBytes: 100, Data: []byte{0xff, 0xd8, 0xff},
	}); err != nil {
		t.Fatal(err)
	}
	before, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "1001", "image/jpeg")
	if err != nil || !found {
		t.Fatalf("seeded checkpoint found=%v, error=%v", found, err)
	}

	if err := first.EnsureGallery(ctx, mbid); err != nil {
		t.Fatalf("gallery after front failure: %v", err)
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete {
		t.Fatalf("gallery after numeric download = %q, %v", state.GalleryStatus, err)
	}
	cached, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "1001")
	if err != nil || !cached.Cached || !bytes.Equal(cached.Data, originalPNG) {
		t.Fatalf("numeric original = %#v, %v", cached, err)
	}
	archiveBefore := transport.countURL(transport.archiveURL("1001"))
	frontBefore := transport.countURL(transport.frontURL())

	restarted := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	for _, mode := range []domain.CatalogMode{domain.Default, domain.ForceRefresh} {
		run := restarted.EnsureFront
		if mode == domain.ForceRefresh {
			seedAppleFrontForCAARefresh(t, db, restarted, mbid)
			run = restarted.RefreshFront
		}
		if err := run(ctx, mbid); err != nil {
			t.Fatalf("reuse cached original in mode %v: %v", mode, err)
		}
		front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
		if err != nil || !front.Found || !bytes.Equal(front.Data, originalPNG) || front.ImageID == nil || *front.ImageID != "1001" {
			t.Fatalf("restored front in mode %v = %#v, %v", mode, front, err)
		}
	}
	if got := transport.countURL(transport.archiveURL("1001")); got != archiveBefore {
		t.Fatalf("restored front fetched archive.org body: transfers %d -> %d", archiveBefore, got)
	}
	if got := transport.countURL(transport.frontURL()); got != frontBefore+2 {
		t.Fatalf("front endpoint requests after restore and refresh = %d, want %d", got, frontBefore+2)
	}
	after, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "1001", "image/jpeg")
	if err != nil || !found || after.Generation != before.Generation {
		t.Fatalf("cache reuse changed the checkpoint: found=%v error=%v", found, err)
	}

	var releaseFrontData []byte
	if err := db.NewRaw(`SELECT front_data FROM cover_art_archive_release WHERE release_mbid=?`, mbid).Scan(ctx, &releaseFrontData); err != nil {
		t.Fatalf("read release front bytes: %v", err)
	}
	if releaseFrontData != nil {
		t.Fatal("restored front copied bytes instead of linking the cached original")
	}
	var imageRows int
	if err := db.NewRaw(`SELECT count(*) FROM cover_art_archive_image WHERE release_mbid=?`, mbid).Scan(ctx, &imageRows); err != nil {
		t.Fatalf("count cached image rows: %v", err)
	}
	if imageRows != 1 {
		t.Fatalf("cached image rows after front restore = %d, want 1", imageRows)
	}

	assertProviderArtworkRead(t, ctx, restarted, mbid, "", originalPNG)
	assertProviderArtworkRead(t, ctx, restarted, mbid, "1001", originalPNG)
}

func TestProviderArtworkCompletesEmptyGalleryWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	mbid := uuid.NewString()
	seedProviderArtworkIntegrationRelease(t, t.Context(), db, mbid)
	transport := newProviderArtworkIntegrationTransport(t, mbid, `{"images":[]}`)
	artwork := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := artwork.EnsureGallery(t.Context(), mbid); err != nil {
		t.Fatal(err)
	}
	state, err := repository.ReadCoverArtArchiveRelease(t.Context(), mbid)
	if err != nil || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete ||
		state.FrontStatus != persistence.CoverArtArchiveUnchecked || len(state.Images) != 0 {
		t.Fatalf("empty gallery state = %#v, %v", state, err)
	}
	if got := transport.countURL(transport.listingURL()); got != 1 {
		t.Fatalf("gallery listing requests = %d, want 1", got)
	}
}

func TestProviderArtworkKeepsUnprovenGalleryOriginalSeparateWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	releaseID := uuid.New()
	mbid := releaseID.String()
	seedProviderArtworkIntegrationRelease(t, t.Context(), db, mbid)
	const imageID = "1001"
	front := providerArtworkPNG(t, color.RGBA{R: 255, A: 255})
	numeric := providerArtworkPNG(t, color.RGBA{G: 255, A: 255})
	if err := repository.SaveCoverArtArchiveResume(t.Context(), mbid, persistence.CoverArtArchiveResume{
		ImageID: imageID, MIME: "image/png", ETag: `"canonical"`, TotalSizeBytes: int64(len(front)), Data: front[:24],
	}); err != nil {
		t.Fatal(err)
	}
	checkpoint, found, err := repository.ReadCoverArtArchiveResume(t.Context(), mbid, imageID, "image/png")
	if err != nil || !found {
		t.Fatalf("seeded canonical checkpoint found=%v, error=%v", found, err)
	}
	transport := newProviderArtworkIntegrationTransport(t, mbid, `{"images":[{"id":1001,"front":true}]}`)
	transport.addArchive(imageID, front, false)
	transport.frontImageID = imageID
	transport.numericDirect = map[string][]byte{imageID: numeric}
	artwork := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := artwork.EnsureGallery(t.Context(), mbid); err != nil {
		t.Fatal(err)
	}
	afterGallery, found, err := repository.ReadCoverArtArchiveResume(t.Context(), mbid, imageID, "image/png")
	if err != nil || !found || afterGallery.Generation != checkpoint.Generation {
		t.Fatalf("unproven gallery changed canonical checkpoint: found=%v error=%v", found, err)
	}
	if err := artwork.EnsureFront(t.Context(), mbid); err != nil {
		t.Fatal(err)
	}
	if got := transport.countURL(transport.archiveURL(imageID)); got != 1 {
		t.Fatalf("canonical front archive transfers = %d, want 1", got)
	}
	assertProviderArtworkRead(t, t.Context(), artwork, mbid, "", front)
	assertProviderArtworkRead(t, t.Context(), artwork, mbid, imageID, numeric)
	assertArtworkOriginalRequestBudget(t, t.Context(), db, releaseID, imageID, 2, "succeeded")
}

func assertProviderArtworkRead(t *testing.T, ctx context.Context, service *ProviderArtwork, mbid, imageID string, want []byte) {
	t.Helper()
	var got bytes.Buffer
	var result coverart.Result
	var err error
	if imageID == "" {
		result, err = service.DownloadFront(ctx, mbid, &got)
	} else {
		result, err = service.DownloadImage(ctx, mbid, imageID, &got)
	}
	if err != nil {
		t.Fatalf("read artwork image %q: %v", imageID, err)
	}
	if !result.Found || !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("read artwork image %q: found=%v bytes match=%v", imageID, result.Found, bytes.Equal(got.Bytes(), want))
	}
}

func seedProviderArtworkIntegrationRelease(t *testing.T, ctx context.Context, db *bun.DB, releaseMBID string) uuid.UUID {
	t.Helper()
	var providerID uuid.UUID
	providerReleaseID := uuid.New()
	localReleaseID := uuid.New()
	artistID := uuid.New()
	trackID := uuid.New()
	positionID := uuid.New()
	variantID := domain.MediaVariantID(sha256.Sum256([]byte(releaseMBID)))
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Parallel cases share only the provider. Each edition owns its release, tracks and request ledger.
		if err := tx.NewRaw(`INSERT INTO provider(id,code) VALUES (?, 'musicbrainz')
			ON CONFLICT (code) DO UPDATE SET code=EXCLUDED.code RETURNING id`, uuid.New()).Scan(ctx, &providerID); err != nil {
			return fmt.Errorf("insert provider: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Release')`,
			providerReleaseID, providerID, releaseMBID).Exec(ctx); err != nil {
			return fmt.Errorf("insert provider release: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?,'Release')`, localReleaseID).Exec(ctx); err != nil {
			return fmt.Errorf("insert local release: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, artistID).Exec(ctx); err != nil {
			return fmt.Errorf("insert local artist: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'Artist','')`,
			localReleaseID, artistID).Exec(ctx); err != nil {
			return fmt.Errorf("link release artist: %w", err)
		}
		if _, err := tx.NewRaw(testpostgres.ManualBindingSQL("release", 1),
			providerID, providerReleaseID, localReleaseID).Exec(ctx); err != nil {
			return fmt.Errorf("link provider release: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?,'Track')`, trackID).Exec(ctx); err != nil {
			return fmt.Errorf("insert local track: %w", err)
		}
		if _, err := tx.NewRaw(`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,medium,position,displayed_number) VALUES (?,?,?,0,0,'A1') RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`,
			positionID, localReleaseID, trackID).Exec(ctx); err != nil {
			return fmt.Errorf("insert release track: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,1,now(),'sha256')`, variantID).Exec(ctx); err != nil {
			return fmt.Errorf("insert media variant: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method) VALUES (?,?,?,false,true,'manual')`,
			uuid.New(), trackID, variantID).Exec(ctx); err != nil {
			return fmt.Errorf("insert track source: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed gallery-eligible release: %v", err)
	}
	eligible, err := persistence.NewLibraryRepository(db).CoverArtArchiveGalleryEligible(ctx, releaseMBID)
	if err != nil || !eligible {
		t.Fatalf("seeded release eligibility = %v, %v", eligible, err)
	}
	return localReleaseID
}

type providerArtworkIntegrationArchive struct {
	body      []byte
	failFirst bool
}

// providerArtworkIntegrationTransport answers the official HTTPS endpoints
// without network access and records every request, including redirect targets.
type providerArtworkIntegrationTransport struct {
	t             *testing.T
	mbid          string
	listing       string
	frontImageID  string
	numericDirect map[string][]byte

	mu          sync.Mutex
	requests    []string
	archive     map[string]providerArtworkIntegrationArchive
	archiveHits map[string]int
}

func newProviderArtworkIntegrationTransport(t *testing.T, mbid, listing string) *providerArtworkIntegrationTransport {
	t.Helper()
	return &providerArtworkIntegrationTransport{
		t: t, mbid: mbid, listing: listing,
		archive: map[string]providerArtworkIntegrationArchive{}, archiveHits: map[string]int{},
	}
}

func (transport *providerArtworkIntegrationTransport) addArchive(id string, body []byte, failFirst bool) {
	transport.archive[id] = providerArtworkIntegrationArchive{body: body, failFirst: failFirst}
}

func (transport *providerArtworkIntegrationTransport) listingURL() string {
	return "https://coverartarchive.org/release/" + transport.mbid
}

func (transport *providerArtworkIntegrationTransport) frontURL() string {
	return transport.listingURL() + "/front"
}

func (transport *providerArtworkIntegrationTransport) imageURL(id string) string {
	return transport.listingURL() + "/" + id
}

func (transport *providerArtworkIntegrationTransport) archiveURL(id string) string {
	return "https://archive.org/download/mbid-" + transport.mbid + "/mbid-" + transport.mbid + "-" + id + ".png"
}

func (transport *providerArtworkIntegrationTransport) countURL(target string) int {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	count := 0
	for _, request := range transport.requests {
		if request == target {
			count++
		}
	}
	return count
}

func (transport *providerArtworkIntegrationTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.mu.Lock()
	transport.requests = append(transport.requests, request.URL.String())
	transport.mu.Unlock()

	switch {
	case request.URL.Scheme == "https" && request.URL.Host == "coverartarchive.org" && request.URL.Path == "/release/"+transport.mbid:
		return providerArtworkIntegrationResponse(request, http.StatusOK, "application/json", []byte(transport.listing)), nil
	case request.URL.Scheme == "https" && request.URL.Host == "coverartarchive.org" && request.URL.Path == "/release/"+transport.mbid+"/front":
		if transport.frontImageID == "" {
			return providerArtworkIntegrationResponse(request, http.StatusNotFound, "text/plain", nil), nil
		}
		return providerArtworkIntegrationRedirect(request, transport.archiveURL(transport.frontImageID)), nil
	case request.URL.Scheme == "https" && request.URL.Host == "coverartarchive.org" && strings.HasPrefix(request.URL.Path, "/release/"+transport.mbid+"/"):
		id := strings.TrimPrefix(request.URL.Path, "/release/"+transport.mbid+"/")
		if id != "" && !strings.Contains(id, "/") {
			if data, ok := transport.numericDirect[id]; ok {
				return providerArtworkIntegrationResponse(request, http.StatusOK, "image/png", data), nil
			}
			return providerArtworkIntegrationRedirect(request, transport.archiveURL(id)), nil
		}
	case request.URL.Scheme == "https" && request.URL.Host == "archive.org":
		prefix := "/download/mbid-" + transport.mbid + "/mbid-" + transport.mbid + "-"
		name, ok := strings.CutPrefix(request.URL.EscapedPath(), prefix)
		if ok {
			id, extension, found := strings.Cut(name, ".")
			if found && extension == "png" {
				return transport.archiveResponse(request, id)
			}
		}
	}
	transport.t.Errorf("unexpected provider artwork request: %s", request.URL)
	return providerArtworkIntegrationResponse(request, http.StatusBadGateway, "text/plain", []byte("unexpected request")), nil
}

func (transport *providerArtworkIntegrationTransport) archiveResponse(request *http.Request, id string) (*http.Response, error) {
	transport.mu.Lock()
	archive, ok := transport.archive[id]
	transport.archiveHits[id]++
	hits := transport.archiveHits[id]
	transport.mu.Unlock()
	if !ok {
		transport.t.Errorf("archive.org request for unknown image %q", id)
		return providerArtworkIntegrationResponse(request, http.StatusNotFound, "text/plain", []byte("unknown image")), nil
	}
	if archive.failFirst && hits == 1 {
		return providerArtworkIntegrationResponse(request, http.StatusNotFound, "text/plain", []byte("temporary redirect target failure")), nil
	}
	return providerArtworkIntegrationResponse(request, http.StatusOK, "image/png", archive.body), nil
}

func providerArtworkIntegrationRedirect(request *http.Request, location string) *http.Response {
	response := providerArtworkIntegrationResponse(request, http.StatusTemporaryRedirect, "", nil)
	response.Header.Set("Location", location)
	return response
}

func providerArtworkIntegrationResponse(request *http.Request, status int, contentType string, body []byte) *http.Response {
	header := make(http.Header)
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       request,
	}
}
