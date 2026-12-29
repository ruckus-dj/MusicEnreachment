package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type metadataSourceFake struct {
	CatalogSettingsRepository
	token   string
	calls   int
	intent  persistence.MetadataSourceIntent
	trackID uuid.UUID
	allow   bool
	busy    bool
	receipt persistence.MetadataSourceConfirmation
}

func (f *metadataSourceFake) ReadMetadataSource(context.Context, uuid.UUID) (persistence.MetadataSource, error) {
	return persistence.MetadataSource{Token: strings.Repeat("b", 64)}, nil
}

func (f *metadataSourceFake) PreviewMetadataSource(_ context.Context, intent persistence.MetadataSourceIntent) (persistence.MetadataSourcePreview, error) {
	f.calls++
	f.intent = intent
	key := &persistence.MetadataSourceKey{Provider: "musicbrainz", ProviderReleaseID: intent.ProviderReleaseID, ProviderTrackID: f.trackID}
	return persistence.MetadataSourcePreview{
		Token: f.token, Intent: intent, ActiveReview: true, RequiresFullProjection: true,
		Selection: persistence.MetadataSourceChange{
			PositionID: intent.PositionID,
			After:      persistence.MetadataSourceState{Effective: key, Saved: key, Pinned: true},
		},
	}, nil
}

func (f *metadataSourceFake) PrepareMetadataSourceLyrics(_ context.Context, intent persistence.MetadataSourceIntent, token string, retry bool) (int, error) {
	if intent != f.intent || token != f.token || !retry {
		return 0, persistence.ErrPublicationAdmissionConflict
	}
	return 1, nil
}

func (f *metadataSourceFake) ConfirmMetadataSource(_ context.Context, id uuid.UUID, intent persistence.MetadataSourceIntent, token string, allow bool) (persistence.MetadataSourceConfirmation, error) {
	f.calls++
	f.intent, f.allow = intent, allow
	if token != f.token || !allow {
		return persistence.MetadataSourceConfirmation{}, persistence.ErrPublicationAdmissionConflict
	}
	if f.busy {
		return persistence.MetadataSourceConfirmation{}, persistence.ErrCatalogPriorityBusy
	}
	f.receipt = persistence.MetadataSourceConfirmation{ReleaseID: intent.ReleaseID, RequestID: id, Token: token}
	return f.receipt, nil
}

func (f *metadataSourceFake) ReadMetadataSourceReceipt(_ context.Context, release, request uuid.UUID) (persistence.MetadataSourceConfirmation, error) {
	if f.receipt.ReleaseID != release || f.receipt.RequestID != request {
		return persistence.MetadataSourceConfirmation{}, sql.ErrNoRows
	}
	return f.receipt, nil
}

func (f *metadataSourceFake) ConfirmAlbumReview(_ context.Context, release uuid.UUID, token string, edition uuid.UUID) error {
	f.calls++
	if edition != uuid.Nil || token != f.token || release != f.receipt.ReleaseID {
		return persistence.ErrPublicationAdmissionConflict
	}
	return nil
}

func TestMetadataSourceHTTP(t *testing.T) {
	fake := &metadataSourceFake{token: strings.Repeat("a", 64), trackID: uuid.New()}
	handler := catalogSettingsHandler(t, fake)
	release, position, edition, id := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	base := "/library/releases/" + release.String()
	source := base + "/metadata-source"
	snapshot := strings.Repeat("b", 64)
	get := libraryPublicationRequest(t, handler, http.MethodGet, source, "")
	if get.Code != 200 || get.Header().Get("Cache-Control") != "no-store" || !strings.Contains(get.Body.String(), snapshot) {
		t.Fatalf("GET: %d %s", get.Code, get.Body)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		got := libraryPublicationRequest(t, handler, method, base+"/metadata-edition", "")
		if got.Code != 405 && got.Code != 404 {
			t.Fatalf("%s still routed: %d", method, got.Code)
		}
	}
	provider := `,"provider_release_id":"` + edition.String() + `"`
	track := `,"position_id":"` + position.String() + `"`
	pin := `{"scope":"position","action":"pin"` + track + provider
	unpin := `{"scope":"album","action":"unpin"`
	token := `"token":"` + fake.token + `"`
	confirm := `,"request_id":"` + id.String() + `",` + token
	for endpoint, bodies := range map[string][]string{
		source + "/preview": {
			`{}`, `{"action":"unpin"}`, `{"scope":"album"}`, `{"scope":"other","action":"unpin"}`,
			`{"scope":"album","action":"other"}`, `{"scope":"position","action":"unpin"}`,
			`{"scope":"album","action":"pin"}`, unpin + provider + "}", unpin + track + "}",
			strings.Replace(pin, position.String(), uuid.Nil.String(), 1) + "}",
			strings.Replace(pin, edition.String(), uuid.Nil.String(), 1) + "}",
			unpin + `,"position_id":null}`, pin + confirm + "}", pin + `,"allow_full_projection":true}`,
		},
		source + "/prepare-lyrics": {pin + "}", pin + confirm + "}", unpin + track + "," + token + "}"},
		source + "/confirm": {
			pin + "}", pin + "," + token + "}", unpin + track + confirm + "}",
			pin + strings.Replace(confirm, fake.token, "bad", 1) + "}",
			pin + strings.Replace(confirm, id.String(), uuid.Nil.String(), 1) + "}",
		},
		base + "/matching-review": {"{" + token + provider + "}"},
	} {
		for _, body := range bodies {
			got := libraryPublicationRequest(t, handler, http.MethodPost, endpoint, body)
			if (got.Code != 400 && got.Code != 422) || fake.calls != 0 {
				t.Fatalf("%s %s: %d calls=%d", endpoint, body, got.Code, fake.calls)
			}
		}
	}
	want := persistence.MetadataSourceIntent{ReleaseID: release, PositionID: position, ProviderReleaseID: edition}
	preview := libraryPublicationRequest(t, handler, http.MethodPost, source+"/preview", pin+"}")
	if preview.Code != 200 || preview.Header().Get("Cache-Control") != "no-store" || fake.intent != want ||
		!strings.Contains(preview.Body.String(), fake.token) || !strings.Contains(preview.Body.String(), `"active_review":true`) {
		t.Fatalf("preview: %d %s", preview.Code, preview.Body)
	}
	var body struct {
		Selection struct {
			Before map[string]json.RawMessage `json:"before"`
			After  map[string]json.RawMessage `json:"after"`
		} `json:"selection"`
	}
	if err := json.Unmarshal(preview.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"effective", "saved"} {
		if raw := body.Selection.Before[name]; string(raw) != "null" {
			t.Errorf("before.%s must be present and null, got %q", name, raw)
		}
		var key persistence.MetadataSourceKey
		if err := json.Unmarshal(body.Selection.After[name], &key); err != nil ||
			key.Provider != "musicbrainz" || key.ProviderReleaseID != edition || key.ProviderTrackID != fake.trackID {
			t.Errorf("after.%s: %+v, %v", name, key, err)
		}
	}
	for body, code := range map[string]int{
		pin + "," + token + "}":                           409,
		pin + "," + token + `,"retry":true}`:              202,
		pin + `,"token":"` + snapshot + `","retry":true}`: 409,
	} {
		got := libraryPublicationRequest(t, handler, http.MethodPost, source+"/prepare-lyrics", body)
		if got.Code != code || got.Header().Get("Cache-Control") != "no-store" || code == 202 && !strings.Contains(got.Body.String(), `"queued":1`) {
			t.Fatalf("prepare lyrics: %d %s", got.Code, got.Body)
		}
	}
	stale := libraryPublicationRequest(t, handler, http.MethodPost, source+"/confirm",
		unpin+strings.Replace(confirm, fake.token, snapshot, 1)+`,"allow_full_projection":true}`)
	if stale.Code != 409 || fake.intent != (persistence.MetadataSourceIntent{ReleaseID: release}) {
		t.Fatalf("stale album unpin: %d %+v", stale.Code, fake)
	}
	denied := libraryPublicationRequest(t, handler, http.MethodPost, source+"/confirm", pin+confirm+"}")
	if denied.Code != 409 || fake.allow {
		t.Fatalf("implicit consent: %d", denied.Code)
	}
	saved := libraryPublicationRequest(t, handler, http.MethodPost, source+"/confirm", pin+confirm+`,"allow_full_projection":true}`)
	if saved.Code != 200 || saved.Header().Get("Cache-Control") != "no-store" || fake.calls != 4 || fake.intent != want || !fake.allow {
		t.Fatalf("position pin: %d %+v", saved.Code, fake)
	}
	path := source + "/receipts/" + id.String()
	receipt := libraryPublicationRequest(t, handler, http.MethodGet, path, "")
	if receipt.Code != 200 || receipt.Header().Get("Cache-Control") != "no-store" || receipt.Body.String() != saved.Body.String() {
		t.Fatalf("receipt: %d %s", receipt.Code, receipt.Body)
	}
	other := libraryPublicationRequest(t, handler, http.MethodGet, strings.Replace(path, release.String(), uuid.NewString(), 1), "")
	if other.Code != 404 || other.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("foreign receipt: %d", other.Code)
	}
	review := libraryPublicationRequest(t, handler, http.MethodPost, base+"/matching-review", "{"+token+"}")
	if review.Code != 204 || fake.calls != 5 {
		t.Fatalf("review: %d %+v", review.Code, fake)
	}
	fake.busy = true
	another := uuid.NewString()
	busyBody := pin + strings.Replace(confirm, id.String(), another, 1) + `,"allow_full_projection":true}`
	busy := libraryPublicationRequest(t, handler, http.MethodPost, source+"/confirm", busyBody)
	if busy.Code != 503 || !strings.Contains(busy.Body.String(), `"detail":"metadata source is busy"`) || fake.receipt.RequestID != id {
		t.Fatalf("busy confirm: %d %s", busy.Code, busy.Body)
	}
}
