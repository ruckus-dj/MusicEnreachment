package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type manualPickerProviderFixture struct {
	kind, query   string
	offset, limit int
}

func (provider *manualPickerProviderFixture) CachedResponse(context.Context, string) (*persistence.ProviderCachedResponse, error) {
	return nil, errors.New("unexpected cache read")
}

func (provider *manualPickerProviderFixture) PrepareOperation(_ context.Context, kind, query string, offset, limit int, refresh bool) (*persistence.Operation, error) {
	provider.kind, provider.query, provider.offset, provider.limit = kind, query, offset, limit
	return prepareMusicBrainzOperation(persistence.AutomaticFallbackProviderSource{}, kind, query, offset, limit, refresh)
}

type manualPickerRepositoryFixture struct {
	input persistence.ManualPickerSearchAdmission
	page  *persistence.ManualPickerSearchResult
}

func (repository *manualPickerRepositoryFixture) AdmitManualPickerSearch(_ context.Context, _ persistence.RiverInserter, input persistence.ManualPickerSearchAdmission) (*persistence.Operation, error) {
	repository.input = input
	return input.Operation, nil
}

func (repository *manualPickerRepositoryFixture) GetManualPickerSearchResult(context.Context, uuid.UUID, uuid.UUID) (*persistence.ManualPickerSearchResult, error) {
	return repository.page, nil
}

type manualPickerRiverFixture struct{}

func (manualPickerRiverFixture) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, nil
}

func TestManualPickerSearchStartPreservesLiteralQueryAndPage(t *testing.T) {
	provider := &manualPickerProviderFixture{}
	repository := &manualPickerRepositoryFixture{}
	service := NewManualPickerSearchService(repository, provider, manualPickerRiverFixture{})
	groupID, requestID := uuid.New(), uuid.New()
	query := `  artist:"North & South"  `
	got, err := service.Start(context.Background(), groupID, requestID, "group-revision", "artist_search", query, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got != repository.input.Operation || provider.query != `artist:"North & South"` || provider.offset != 0 || provider.limit != 2 {
		t.Fatalf("prepared search = %+v query=%q page=%d/%d", got, provider.query, provider.offset, provider.limit)
	}
	if repository.input.Query != provider.query || repository.input.Offset != 0 || repository.input.Limit != 2 || repository.input.GroupID != groupID || repository.input.RequestID != requestID {
		t.Fatalf("admission did not retain explicit request: %+v", repository.input)
	}
}

func TestManualPickerSearchStartCompilesReleaseSearchTermsForProvider(t *testing.T) {
	provider := &manualPickerProviderFixture{}
	repository := &manualPickerRepositoryFixture{}
	service := NewManualPickerSearchService(repository, provider, manualPickerRiverFixture{})
	got, err := service.Start(context.Background(), uuid.New(), uuid.New(), "group-revision", "release_search", "  anacondaz выходи за меня  ", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	const compiled = `(artist:"anacondaz" OR artistname:"anacondaz" OR release:"anacondaz") AND ` +
		`(artist:"выходи" OR artistname:"выходи" OR release:"выходи") AND ` +
		`(artist:"за" OR artistname:"за" OR release:"за") AND ` +
		`(artist:"меня" OR artistname:"меня" OR release:"меня")`
	if got == nil || got != repository.input.Operation || provider.kind != "release_search" || provider.query != compiled || provider.offset != 0 || provider.limit != 10 {
		t.Fatalf("prepared search = %+v kind=%q query=%q page=%d/%d", got, provider.kind, provider.query, provider.offset, provider.limit)
	}
	if repository.input.Query != "anacondaz выходи за меня" {
		t.Fatalf("admission did not preserve the human query: %q", repository.input.Query)
	}
	// A provider key derived from the unfielded human text would share no cache
	// entry with the compiled search.
	wantKey := "release-search:0:10:" + compiled
	if got.ProviderCacheKey == nil || *got.ProviderCacheKey != wantKey {
		t.Fatalf("provider cache key = %v, want %q", got.ProviderCacheKey, wantKey)
	}
}

func TestManualPickerSearchStartValidatesPageBeforeProvider(t *testing.T) {
	provider := &manualPickerProviderFixture{}
	service := NewManualPickerSearchService(&manualPickerRepositoryFixture{}, provider, manualPickerRiverFixture{})
	_, err := service.Start(context.Background(), uuid.New(), uuid.New(), "revision", "release_search", "query", -1, 2)
	if !errors.Is(err, ErrManualPickerSearchInvalid) || provider.kind != "" {
		t.Fatalf("invalid page error = %v, provider kind = %q", err, provider.kind)
	}
	match := NewLibraryReleaseRematch(&persistence.LibraryRepository{}, nil, nil)
	release := uuid.New()
	for _, page := range []CatalogMatchSearch{
		{Provider: "local", Query: "album", Offset: -1, Limit: 1},
		{Provider: "musicbrainz", Query: "album", Offset: 2147483648, Limit: 1},
		{Provider: "local", Query: "album", Limit: 0},
		{Provider: "musicbrainz", Query: "album", Limit: 101},
		{Provider: "local", Query: "  ", Limit: 1},
	} {
		if _, err := match.SearchCatalogMatch(t.Context(), release, page); !errors.Is(err, persistence.ErrCatalogMatchInvalid) {
			t.Fatalf("catalog page %+v: %v", page, err)
		}
	}
	for _, input := range []CatalogMatchLookup{
		{Provider: "local", Selected: pickerReleaseURL},
		{Provider: "local", Selected: pickerReleaseID, SearchOperationID: &release},
		{Provider: "musicbrainz", Selected: pickerReleaseID, SearchOperationID: new(uuid.UUID)},
	} {
		if _, err := match.LookupCatalogMatch(t.Context(), release, input); !errors.Is(err, persistence.ErrCatalogMatchInvalid) {
			t.Fatalf("catalog selection %+v: %v", input, err)
		}
	}
}

const pickerReleaseID = "11111111-1111-4111-8111-111111111111"
const pickerReleaseURL = "https://musicbrainz.org/release/" + pickerReleaseID

func TestManualPickerReleaseLink(t *testing.T) {
	provider := &manualPickerProviderFixture{}
	repository := &manualPickerRepositoryFixture{}
	service := NewManualPickerSearchService(repository, provider, manualPickerRiverFixture{})
	start := func(query string) (*persistence.Operation, error) {
		return service.Start(t.Context(), uuid.New(), uuid.New(), "revision", "release_search", query, 0, 10)
	}
	if _, err := start("https://other.invalid/release/" + pickerReleaseID); !errors.Is(err, ErrManualPickerSearchInvalid) || provider.kind != "" {
		t.Fatalf("foreign link: err=%v provider=%q", err, provider.kind)
	}
	op, err := start(pickerReleaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if provider.kind != "release_summary" || provider.query != pickerReleaseID || repository.input.Query != pickerReleaseURL {
		t.Fatalf("prepared %q %q for %q", provider.kind, provider.query, repository.input.Query)
	}
	if op == nil || op.Kind != "provider_release_search" || op.ProviderCacheKey == nil || *op.ProviderCacheKey != "release-search:edition:"+pickerReleaseID {
		t.Fatalf("unexpected summary operation: %+v", op)
	}
	var intent providerFetchIntent
	if err := json.Unmarshal(op.InputSnapshot, &intent); err != nil || intent.MBID != pickerReleaseID || intent.Query != "" || intent.Limit != 10 {
		t.Fatalf("summary intent: %s (%v)", op.InputSnapshot, err)
	}
}

func TestManualPickerReleasePayload(t *testing.T) {
	const releases = `"releases":[{"id":"` + pickerReleaseID + `","title":"Album","disambiguation":" CD ",
		"url":"https://other.invalid","release-group":{"title":"Album","disambiguation":"Group"},
		"media":[{"track-count":1,"tracks":[{"title":"Hidden"}]}]}]}`
	for _, tc := range []struct{ kind, pagination string }{
		{"release_search", `{"count":11,"offset":10,`},
		{"artist_release_browse", `{"release-count":11,"release-offset":10,`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			raw := tc.pagination + releases
			page := &persistence.ManualPickerSearchResult{Kind: tc.kind, Payload: []byte(raw), PayloadSHA256: "frozen"}
			service := NewManualPickerSearchService(&manualPickerRepositoryFixture{page: page}, nil, nil)
			got, err := service.Result(t.Context(), uuid.New(), uuid.New())
			if err != nil {
				t.Fatal(err)
			}
			result := got.Payload
			if result.Provider != "musicbrainz" || result.Count != 11 || result.Offset != 10 || result.Releases == nil || len(*result.Releases) != 1 {
				t.Fatalf("unexpected page: %+v", result)
			}
			item := (*result.Releases)[0]
			if item.ID != pickerReleaseID || item.URL != pickerReleaseURL || item.Title != "Album (CD)" || item.ReleaseGroup == nil || item.ReleaseGroup.Title != "Album" {
				t.Fatalf("unexpected release: %+v", item)
			}
			payload, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(payload, []byte(`"tracks"`)) || !bytes.Contains(payload, []byte(`"track-count":1`)) {
				t.Fatalf("expected only the track count: %s", payload)
			}
			if string(page.Payload) != raw || page.PayloadSHA256 != "frozen" || got.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256(payload)) {
				t.Fatal("frozen page changed or response digest mismatch")
			}
		})
	}
}

func TestManualPickerEmptyPage(t *testing.T) {
	page := &persistence.ManualPickerSearchResult{Kind: "release_search", Payload: json.RawMessage(`{"releases":[]}`)}
	service := NewManualPickerSearchService(&manualPickerRepositoryFixture{page: page}, nil, nil)
	got, err := service.Result(t.Context(), uuid.New(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(got.Payload)
	if err != nil || !bytes.Contains(payload, []byte(`"releases":[]`)) || got.Payload.Artists != nil {
		t.Fatalf("empty release page: %s (%v)", payload, err)
	}
}

func TestReleasePayloadLookup(t *testing.T) {
	raw := json.RawMessage(`{"title":"Album","disambiguation":"CD"}`)
	got, _ := releasePayload("release_lookup", raw)
	if string(got) != `{"disambiguation":"CD","title":"Album (CD)"}` {
		t.Fatalf("release lookup: %s", got)
	}
	if _, changed := releasePayload("release_lookup", got); changed {
		t.Fatal("repeated projection changed the title")
	}
	if _, changed := releasePayload("recording_lookup", raw); changed {
		t.Fatal("recording title changed")
	}
}
