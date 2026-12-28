package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestRecordingProbeAllowed(t *testing.T) {
	for _, code := range []string{"network_failure", "http_status", "cancelled", "http_deadline", "admission_deadline", ""} {
		for _, status := range []int{0, 400, 401, 403, 404, 408, 429, 500, 501, 502, 503, 504} {
			want := code == "network_failure" && status == 0
			switch status {
			case 500, 502, 503, 504:
				want = code == "http_status"
			}
			if recordingProbeAllowed(code, status) != want {
				t.Fatalf("probe eligibility for %q HTTP %d: want %t", code, status, want)
			}
		}
	}
}

func TestExecuteCatalogEntityRejectsInvalidBeforeDependencies(t *testing.T) {
	valid := persistence.MusicBrainzCatalogEntityArgs{
		SourceID: uuid.New(), ConfigurationIdentity: "identity", EntityKind: "release",
		MBID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	}
	for _, tc := range []struct {
		name string
		edit func(*persistence.MusicBrainzCatalogEntityArgs)
	}{
		{name: "source", edit: func(a *persistence.MusicBrainzCatalogEntityArgs) { a.SourceID = uuid.Nil }},
		{name: "identity", edit: func(a *persistence.MusicBrainzCatalogEntityArgs) { a.ConfigurationIdentity = "" }},
		{name: "kind", edit: func(a *persistence.MusicBrainzCatalogEntityArgs) { a.EntityKind = "artist" }},
		{name: "mbid", edit: func(a *persistence.MusicBrainzCatalogEntityArgs) { a.MBID = "bad" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := valid
			tc.edit(&args)
			err := (&ProviderFetchService{}).ExecuteCatalogEntity(context.Background(), args)
			if !errors.Is(err, ErrCatalogEntityInvalid) {
				t.Fatalf("error = %v", err)
			}
		})
	}

	// No database, settings or provider calls are possible in this fixture.
	ctx := t.Context()
	repo := &persistence.LibraryRepository{}
	fetch := &ProviderFetchService{}
	rematch := NewLibraryReleaseRematch(repo, fetch, &settings.Registry{})
	i := persistence.RecordingIdentityIntent{
		ReleaseID: uuid.New(), RecordingID: uuid.New(), Provider: "musicbrainz", CurrentID: uuid.New(), TargetID: uuid.New(),
	}
	old := persistence.LibraryMusicBrainzRematchIntent{
		Kind: "recording", LocalID: i.RecordingID, OldMBID: i.CurrentID, TargetMBID: i.TargetID,
	}
	if !validMusicBrainzEntityRematch("artist", old.LocalID, old.OldMBID, old.TargetMBID) {
		t.Fatal("artist rematch unavailable")
	}
	_, start := rematch.StartEntity(ctx, old.Kind, old.LocalID, old.OldMBID, old.TargetMBID)
	_, candidate := rematch.EntityCandidate(ctx, old)
	token := strings.Repeat("a", 64)
	for _, err := range []error{start, candidate, rematch.ConfirmEntity(ctx, old, token)} {
		if !errors.Is(err, ErrLibraryReleaseRematchInvalid) {
			t.Fatalf("legacy recording rematch: %v", err)
		}
	}
	if err := repo.ConfirmLibraryMusicBrainzRematch(ctx, old, token); !errors.Is(err, persistence.ErrLibraryReleaseRematchConflict) {
		t.Fatalf("direct recording rematch: %v", err)
	}
	for name, edit := range map[string]func(*persistence.RecordingIdentityIntent){
		"release":   func(v *persistence.RecordingIdentityIntent) { v.ReleaseID = uuid.Nil },
		"recording": func(v *persistence.RecordingIdentityIntent) { v.RecordingID = uuid.Nil },
		"current":   func(v *persistence.RecordingIdentityIntent) { v.CurrentID = uuid.Nil },
		"target":    func(v *persistence.RecordingIdentityIntent) { v.TargetID = uuid.Nil },
		"same":      func(v *persistence.RecordingIdentityIntent) { v.TargetID = v.CurrentID },
		"catalog":   func(v *persistence.RecordingIdentityIntent) { v.Provider = "other" },
	} {
		bad := i
		edit(&bad)
		_, lookup := rematch.StartRecordingIdentityLookup(ctx, bad)
		_, preview := rematch.PreviewRecordingIdentity(ctx, bad)
		_, confirm := rematch.ConfirmRecordingIdentity(ctx, persistence.RecordingIdentityConfirmation{
			RecordingIdentityIntent: bad, RequestID: uuid.New(), Token: token, AcceptManual: true,
		})
		for _, err := range []error{lookup, preview, confirm} {
			if !errors.Is(err, persistence.ErrRecordingIdentityInvalid) {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	local := i
	local.Provider = "local"
	if _, err := rematch.StartRecordingIdentityLookup(ctx, local); !errors.Is(err, persistence.ErrRecordingIdentityInvalid) {
		t.Fatalf("Local started a remote lookup: %v", err)
	}
	if _, err := rematch.ReadRecordingIdentityReceipt(ctx, uuid.Nil, uuid.New()); !errors.Is(err, persistence.ErrRecordingIdentityInvalid) {
		t.Fatalf("unscoped receipt: %v", err)
	}
	op, err := prepareMusicBrainzOperation(persistence.AutomaticFallbackProviderSource{}, "recording_lookup", i.TargetID.String(), 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var plain providerFetchIntent
	if json.Unmarshal(op.InputSnapshot, &plain) != nil || plain != (providerFetchIntent{SchemaVersion: 1, MBID: i.TargetID.String()}) {
		t.Fatalf("ordinary lookup acquired identity scope: %s", op.InputSnapshot)
	}
	raw, err := json.Marshal(providerFetchIntent{SchemaVersion: 1, MBID: plain.MBID, RecordingIdentity: &i})
	var wire struct {
		MBID     string                               `json:"mbid"`
		Identity *persistence.RecordingIdentityIntent `json:"recording_identity"`
	}
	if err != nil || json.Unmarshal(raw, &wire) != nil || wire.Identity == nil || *wire.Identity != i ||
		wire.MBID != plain.MBID || strings.Contains(string(raw), "rematch_candidate") {
		t.Fatalf("recording lookup intent: %s (%v)", raw, err)
	}
}
