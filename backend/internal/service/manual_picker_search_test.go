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

func TestManualPickerSearchStart(t *testing.T) {
	const compiled = `(artist:"anacondaz" OR artistname:"anacondaz" OR release:"anacondaz") AND ` +
		`(artist:"выходи" OR artistname:"выходи" OR release:"выходи") AND ` +
		`(artist:"за" OR artistname:"за" OR release:"за") AND ` +
		`(artist:"меня" OR artistname:"меня" OR release:"меня")`
	for _, test := range []struct {
		name, revision, kind        string
		query, admission            string
		providerKind, providerQuery string
		limit                       int
		cacheKey                    string
	}{
		{
			name: "PreservesLiteralQueryAndPage", revision: "group-revision", kind: "artist_search",
			query: `  artist:"North & South"  `, admission: `artist:"North & South"`,
			providerKind: "artist_search", providerQuery: `artist:"North & South"`, limit: 2,
		},
		{
			name: "CompilesReleaseSearchTermsForProvider", revision: "group-revision", kind: "release_search",
			query: "  anacondaz выходи за меня  ", admission: "anacondaz выходи за меня",
			providerKind: "release_search", providerQuery: compiled, limit: 10,
			cacheKey: "release-search:0:10:" + compiled,
		},
		{
			name: "ReleaseLink", revision: "revision", kind: "release_search",
			query: pickerReleaseURL, admission: pickerReleaseURL,
			providerKind: "release_summary", providerQuery: pickerReleaseID, limit: 10,
			cacheKey: "release-search:edition:" + pickerReleaseID,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &manualPickerProviderFixture{}
			repository := &manualPickerRepositoryFixture{}
			service := NewManualPickerSearchService(repository, provider, manualPickerRiverFixture{})
			if test.providerKind == "release_summary" {
				_, err := service.Start(t.Context(), uuid.New(), uuid.New(), test.revision, test.kind, "https://other.invalid/release/"+pickerReleaseID, 0, test.limit)
				if !errors.Is(err, ErrManualPickerSearchInvalid) || provider.kind != "" {
					t.Fatalf("foreign link: err=%v provider=%q", err, provider.kind)
				}
			}
			groupID, requestID := uuid.New(), uuid.New()
			got, err := service.Start(t.Context(), groupID, requestID, test.revision, test.kind, test.query, 0, test.limit)
			if err != nil {
				t.Fatal(err)
			}
			input := repository.input
			if got == nil || got != input.Operation || provider.kind != test.providerKind || provider.query != test.providerQuery || provider.offset != 0 || provider.limit != test.limit {
				t.Fatalf("prepared search = %+v provider=%+v", got, provider)
			}
			if input.Query != test.admission || input.Offset != 0 || input.Limit != test.limit || input.GroupID != groupID || input.RequestID != requestID {
				t.Fatalf("admission did not retain explicit request: %+v", input)
			}
			if test.cacheKey != "" && (got.ProviderCacheKey == nil || *got.ProviderCacheKey != test.cacheKey) {
				t.Fatalf("provider cache key = %v, want %q", got.ProviderCacheKey, test.cacheKey)
			}
			if test.providerKind == "release_summary" {
				if got.Kind != "provider_release_search" {
					t.Fatalf("unexpected summary operation: %+v", got)
				}
				var intent providerFetchIntent
				if err := json.Unmarshal(got.InputSnapshot, &intent); err != nil || intent.MBID != pickerReleaseID || intent.Query != "" || intent.Limit != 10 {
					t.Fatalf("summary intent: %s (%v)", got.InputSnapshot, err)
				}
			}
		})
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

func TestManualPickerSearchResult(t *testing.T) {
	const releases = `"releases":[{"id":"` + pickerReleaseID + `","title":"Album","disambiguation":" CD ",
		"url":"https://other.invalid","release-group":{"title":"Album","disambiguation":"Group"},
		"media":[{"track-count":1,"tracks":[{"title":"Hidden"}]}]}]}`
	for _, tc := range []struct {
		name, kind, raw     string
		count, offset, size int
	}{
		{"ReleasePayload/release_search", "release_search", `{"count":11,"offset":10,` + releases, 11, 10, 1},
		{"ReleasePayload/artist_release_browse", "artist_release_browse", `{"release-count":11,"release-offset":10,` + releases, 11, 10, 1},
		{"EmptyPage", "release_search", `{"releases":[]}`, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := &persistence.ManualPickerSearchResult{Kind: tc.kind, Payload: []byte(tc.raw), PayloadSHA256: "frozen"}
			service := NewManualPickerSearchService(&manualPickerRepositoryFixture{page: page}, nil, nil)
			got, err := service.Result(t.Context(), uuid.New(), uuid.New())
			if err != nil {
				t.Fatal(err)
			}
			result := got.Payload
			if result.Provider != "musicbrainz" || result.Count != tc.count || result.Offset != tc.offset || result.Releases == nil || len(*result.Releases) != tc.size {
				t.Fatalf("unexpected page: %+v", result)
			}
			payload, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if string(page.Payload) != tc.raw || page.PayloadSHA256 != "frozen" || got.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256(payload)) {
				t.Fatal("frozen page changed or response digest mismatch")
			}
			if tc.size == 0 {
				if !bytes.Contains(payload, []byte(`"releases":[]`)) || result.Artists != nil {
					t.Fatalf("empty release page: %s", payload)
				}
				return
			}
			item := (*result.Releases)[0]
			if item.ID != pickerReleaseID || item.URL != pickerReleaseURL || item.Title != "Album (CD)" || item.ReleaseGroup == nil || item.ReleaseGroup.Title != "Album" {
				t.Fatalf("unexpected release: %+v", item)
			}
			if bytes.Contains(payload, []byte(`"tracks"`)) || !bytes.Contains(payload, []byte(`"track-count":1`)) {
				t.Fatalf("expected only the track count: %s", payload)
			}
		})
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
