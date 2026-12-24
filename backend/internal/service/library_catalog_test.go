package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestNormalizeLibraryCatalogQuery(t *testing.T) {
	if got, want := normalizeLibraryCatalogQuery("\u00a0Ａ\u2003 B\u2009Ｃ \u00a0"), "a b c"; got != want {
		t.Fatalf("normalizeLibraryCatalogQuery() = %q, want %q", got, want)
	}
}

type libraryCatalogRepositoryFixture struct {
	artists   persistence.LibraryCatalogArtistPage
	releases  persistence.LibraryCatalogReleasePage
	positions persistence.LibraryCatalogPositionPage
	artist    *persistence.LibraryCatalogArtist
	audio     []persistence.LibraryCatalogAudioCandidate
	err       error
	request   persistence.LibraryCatalogRequest
}

func (repository *libraryCatalogRepositoryFixture) ReadLibraryArtists(_ context.Context, request persistence.LibraryCatalogRequest) (persistence.LibraryCatalogArtistPage, error) {
	repository.request = request
	return repository.artists, repository.err
}
func (repository *libraryCatalogRepositoryFixture) ReadLibraryReleases(_ context.Context, request persistence.LibraryCatalogRequest) (persistence.LibraryCatalogReleasePage, error) {
	repository.request = request
	return repository.releases, repository.err
}
func (repository *libraryCatalogRepositoryFixture) ReadLibraryPositions(_ context.Context, request persistence.LibraryCatalogRequest) (persistence.LibraryCatalogPositionPage, error) {
	repository.request = request
	return repository.positions, repository.err
}
func (repository *libraryCatalogRepositoryFixture) ReadLibraryArtist(context.Context, uuid.UUID) (*persistence.LibraryCatalogArtist, error) {
	return repository.artist, repository.err
}
func (repository *libraryCatalogRepositoryFixture) ReadLibraryAudioCandidates(_ context.Context, request persistence.LibraryCatalogRequest) ([]persistence.LibraryCatalogAudioCandidate, error) {
	repository.request = request
	return repository.audio, repository.err
}
func (repository *libraryCatalogRepositoryFixture) ReadLibraryReleaseGroupEditions(context.Context, uuid.UUID, int, int) (persistence.LibraryReleaseGroupEditions, error) {
	return persistence.LibraryReleaseGroupEditions{}, repository.err
}
func (repository *libraryCatalogRepositoryFixture) ReadLibraryReleaseGroupEditionTracks(context.Context, uuid.UUID, string) (persistence.LibraryReleaseGroupEditionTracks, error) {
	return persistence.LibraryReleaseGroupEditionTracks{}, repository.err
}

func (repository *libraryCatalogRepositoryFixture) ResolveLibrarySelection(context.Context, persistence.LibrarySelectionRequest) (persistence.LibrarySelectionResolution, error) {
	return persistence.LibrarySelectionResolution{}, repository.err
}

func TestValidateLibraryCatalogFilterRequiresLimit(t *testing.T) {
	filter := LibraryCatalogFilter{Publication: "all"}
	if err := validateLibraryCatalogFilter(&filter); err == nil {
		t.Fatal("expected missing limit to be rejected")
	}
}

func TestValidateLibraryCatalogAvailability(t *testing.T) {
	filter := LibraryCatalogFilter{Limit: 1}
	if err := validateLibraryCatalogFilter(&filter); err != nil || filter.Availability != "all" {
		t.Fatalf("default availability = %q, err %v", filter.Availability, err)
	}
	for _, value := range []string{"all", "available", "missing"} {
		filter := LibraryCatalogFilter{Limit: 1, Availability: value}
		if err := validateLibraryCatalogFilter(&filter); err != nil {
			t.Errorf("availability %q rejected: %v", value, err)
		}
	}
	for _, value := range []string{"bogus", "AVAILABLE"} {
		filter := LibraryCatalogFilter{Limit: 1, Availability: value}
		if err := validateLibraryCatalogFilter(&filter); err == nil {
			t.Errorf("availability %q accepted", value)
		}
	}
}

func TestLibraryCatalogMapsPersistenceRowsToCleanServiceDTOs(t *testing.T) {
	dbOnly := 19
	artistID := uuid.New()
	artist := persistence.LibraryCatalogArtist{ID: artistID, Name: "Artist", Genres: []string{"ambient"}, GenresJSON: `[{"name":"secret"}]`, Total: 97, ProviderLinks: []persistence.LibraryCatalogProviderLink{{ProviderCode: "mb", ProviderKey: "key", Method: "linked"}}}
	repository := &libraryCatalogRepositoryFixture{artists: persistence.LibraryCatalogArtistPage{Items: []persistence.LibraryCatalogArtist{artist}, Total: 2, Summary: persistence.LibraryCatalogSummary{ArtistCount: 1}}}
	page, err := NewLibraryCatalog(repository).Artists(context.Background(), LibraryCatalogFilter{Limit: 10, Query: "Ａ\u2003B"})
	if err != nil {
		t.Fatal(err)
	}
	if repository.request.Query != "a b" {
		t.Fatalf("normalized query = %q", repository.request.Query)
	}
	if len(page.Items) != 1 || page.Items[0].Genres[0] != "ambient" || page.Items[0].ProviderLinks[0].ProviderKey != "key" {
		t.Fatalf("unexpected mapped page: %#v", page)
	}
	encoded, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"genres_json", "total\":97", "secret"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("service DTO leaked %q: %s", forbidden, encoded)
		}
	}

	release := persistence.LibraryCatalogRelease{
		ID: uuid.New(), Title: "Album", Metadata: []byte(`{"private":"metadata"}`), Total: 91,
		PositionCountDB: 8, PublishedPositionCountDB: 3, AvailablePositionCountDB: 5,
		Counts:  persistence.LibraryCatalogReleaseCounts{PositionCount: 8, PublishedPositionCount: 3, AvailablePositionCount: 5, ProviderPositionCount: &dbOnly},
		Edition: persistence.LibraryCatalogEdition{Labels: nil, CatalogNumbers: nil, SecondaryTypes: nil},
	}
	repository.releases = persistence.LibraryCatalogReleasePage{Items: []persistence.LibraryCatalogReleaseItem{{Kind: "library_release", LibraryRelease: &release}}}
	releasePage, err := NewLibraryCatalog(repository).Releases(context.Background(), LibraryCatalogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if releasePage.Items[0].Kind != "library_release" || releasePage.Items[0].LibraryRelease == nil || releasePage.Items[0].LibraryRelease.Counts.PositionCount != 8 || releasePage.Items[0].LibraryRelease.Counts.ProviderPositionCount != &dbOnly {
		t.Fatalf("repo release item not retained: %#v", releasePage.Items[0])
	}
	encoded, err = json.Marshal(releasePage)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "private\":\"metadata") || strings.Contains(string(encoded), "position_count_db") {
		t.Fatalf("service DTO leaked persistence fields: %s", encoded)
	}

	position := persistence.LibraryCatalogPosition{
		ID: uuid.New(), LocalTrackID: uuid.New(), ReleaseID: release.ID, ReleaseTitle: release.Title, Title: "Track",
		RecordingProviderLinks: []persistence.LibraryCatalogProviderLink{{ProviderCode: "musicbrainz", ProviderKey: "recording-key", Method: "manual"}},
	}
	repository.positions = persistence.LibraryCatalogPositionPage{Items: []persistence.LibraryCatalogPosition{position}}
	positionPage, err := NewLibraryCatalog(repository).Positions(context.Background(), LibraryCatalogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(positionPage.Items) != 1 || len(positionPage.Items[0].RecordingProviderLinks) != 1 || positionPage.Items[0].RecordingProviderLinks[0].ProviderKey != "recording-key" {
		t.Fatalf("position recording provider links = %#v", positionPage.Items)
	}
}

func TestLibraryCatalogPositionsUseSharedStoredSelectedSourceAudio(t *testing.T) {
	audio := json.RawMessage(`{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","sample_rate":"48000","bits_per_raw_sample":"24","bit_rate":"2304000"}]}`)
	ambiguous := json.RawMessage(`{"format":{"format_name":"matroska"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac"},{"index":1,"codec_type":"audio","codec_name":"aac"}]}`)
	malformed := json.RawMessage(`{`)
	withAudio := persistence.LibraryCatalogPosition{
		ID: uuid.New(), LocalTrackID: uuid.New(), ReleaseID: uuid.New(), ReleaseTitle: "Album", Title: "Track",
		SelectedSourceLocations: []persistence.LibrarySourceLocationDetail{{Observation: audio}},
	}
	withoutObservation := persistence.LibraryCatalogPosition{
		ID: uuid.New(), LocalTrackID: uuid.New(), ReleaseID: withAudio.ReleaseID, ReleaseTitle: "Album", Title: "No Observation",
		SelectedSourceLocations: []persistence.LibrarySourceLocationDetail{{RootID: uuid.New()}},
	}
	ambiguousPosition := persistence.LibraryCatalogPosition{
		ID: uuid.New(), LocalTrackID: uuid.New(), ReleaseID: withAudio.ReleaseID, ReleaseTitle: "Album", Title: "Ambiguous",
		SelectedSourceLocations: []persistence.LibrarySourceLocationDetail{{Observation: ambiguous}},
	}
	malformedPosition := persistence.LibraryCatalogPosition{
		ID: uuid.New(), LocalTrackID: uuid.New(), ReleaseID: withAudio.ReleaseID, ReleaseTitle: "Album", Title: "Malformed",
		SelectedSourceLocations: []persistence.LibrarySourceLocationDetail{{Observation: malformed}},
	}
	repository := &libraryCatalogRepositoryFixture{positions: persistence.LibraryCatalogPositionPage{Items: []persistence.LibraryCatalogPosition{withAudio, withoutObservation, ambiguousPosition, malformedPosition}}}
	page, err := NewLibraryCatalog(repository).Positions(context.Background(), LibraryCatalogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("positions = %d, want 4", len(page.Items))
	}
	stored := page.Items[0].SourceAudio
	if stored == nil || stored.BitsPerSample == nil || *stored.BitsPerSample != 24 || stored.SampleRateHz == nil || *stored.SampleRateHz != 48000 || stored.BitRate == nil || *stored.BitRate != 2304000 {
		t.Fatalf("stored selected source audio = %+v", stored)
	}
	for _, item := range page.Items[1:] {
		if item.SourceAudio != nil {
			t.Errorf("position %q source audio = %+v, want nil", item.Title, item.SourceAudio)
		}
	}
}

func TestLibraryCatalogAvailabilityFiltersForwardObservedIDs(t *testing.T) {
	id := uuid.New()
	artistID := uuid.New()
	artist := &persistence.LibraryCatalogArtist{ID: artistID}
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "audio"), []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "audio"))
	if err != nil {
		t.Fatal(err)
	}
	variantID := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	releaseID := uuid.New()
	repository := &libraryCatalogRepositoryFixture{artist: artist, audio: []persistence.LibraryCatalogAudioCandidate{
		{PositionID: id, RootPath: root, RelativePath: "audio", Kind: "publication"},
		{PositionID: id, VariantID: &variantID, RootPath: root, RelativePath: "audio", Kind: "source", SizeBytes: info.Size(), MTime: info.ModTime()},
	}}
	catalog := NewLibraryCatalog(repository)
	// The general catalogue only needs position-level availability and keeps the
	// historical early stop without collecting source variant identities.
	_, err = catalog.Positions(context.Background(), LibraryCatalogFilter{Limit: 10, Availability: "available"})
	if err != nil {
		t.Fatal(err)
	}
	if repository.request.Availability != "available" || len(repository.request.AvailablePositionIDs) != 1 || repository.request.AvailablePositionIDs[0] != id {
		t.Fatalf("forwarded request = %#v", repository.request)
	}
	if repository.request.AvailableSourceVariantIDs != nil {
		t.Fatalf("general catalogue collected source variants = %#v", repository.request.AvailableSourceVariantIDs)
	}
	// Release-scoped position pages (artist expanded editions) expose the
	// optional confirmed source variant count.
	_, err = catalog.Positions(context.Background(), LibraryCatalogFilter{Limit: 10, Availability: "available", ReleaseID: &releaseID})
	if err != nil {
		t.Fatal(err)
	}
	if len(repository.request.AvailablePositionIDs) != 1 || repository.request.AvailablePositionIDs[0] != id {
		t.Fatalf("release-scoped forwarded request = %#v", repository.request)
	}
	if len(repository.request.AvailableSourceVariantIDs[id]) != 1 || !repository.request.AvailableSourceVariantIDs[id][variantID] {
		t.Fatalf("forwarded source variants = %#v", repository.request.AvailableSourceVariantIDs)
	}
	// Artist detail derives its availability count from the complete observed ID set
	// and keeps the historical position-level observer without variant collection.
	result, err := catalog.Artist(context.Background(), artistID)
	if err != nil {
		t.Fatal(err)
	}
	if result.AvailablePositionCount != 1 {
		t.Fatalf("available count = %d", result.AvailablePositionCount)
	}
	if repository.request.AvailableSourceVariantIDs != nil {
		t.Fatalf("artist detail collected source variants = %#v", repository.request.AvailableSourceVariantIDs)
	}
}

func TestLibraryCatalogUnavailableAndArtistNotFound(t *testing.T) {
	if _, err := (*LibraryCatalog)(nil).Artists(context.Background(), LibraryCatalogFilter{Limit: 1}); !IsLibraryCatalogUnavailable(err) {
		t.Fatalf("nil service error = %v", err)
	}
	if _, err := NewLibraryCatalog(nil).Releases(context.Background(), LibraryCatalogFilter{Limit: 1}); !IsLibraryCatalogUnavailable(err) {
		t.Fatalf("nil repository error = %v", err)
	}
	if _, err := NewLibraryCatalog(&libraryCatalogRepositoryFixture{}).Artist(context.Background(), uuid.New()); !IsLibraryArtistNotFound(err) {
		t.Fatalf("missing artist error = %v", err)
	}
	repository := &libraryCatalogRepositoryFixture{err: errors.New("db unavailable")}
	if _, err := NewLibraryCatalog(repository).Artists(context.Background(), LibraryCatalogFilter{Limit: 1}); !errors.Is(err, repository.err) {
		t.Fatalf("repository error = %v", err)
	}
}
