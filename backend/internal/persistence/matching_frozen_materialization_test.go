package persistence

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestFrozenCreditDistinguishesArtistNameFromCredit(t *testing.T) {
	credits, present, err := decodeFrozenCredits(json.RawMessage(`[{"name":"Edition alias","joinphrase":" & ","artist":{"id":"artist-a","name":"Artist name"}}]`))
	if err != nil || !present || len(credits) != 1 {
		t.Fatalf("decode credits: %+v present=%v err=%v", credits, present, err)
	}
	applyFrozenArtistName(nil, &credits[0])
	if credits[0].ArtistName != "Artist name" || credits[0].Name != "Edition alias" || credits[0].JoinPhrase != " & " {
		t.Fatalf("contextual credit = %+v", credits[0])
	}
	applyFrozenArtistName(&MatchingProjectionEntity{
		Kind: "artist", ProviderKey: "artist-a", Name: "Direct card", Complete: true,
		Fields: json.RawMessage(`{}`), FieldEvidence: json.RawMessage(`{"name":{"authority":3,"fetch_order":1}}`),
	}, &credits[0])
	if credits[0].ArtistName != "Direct card" || credits[0].Name != "Edition alias" {
		t.Fatalf("direct card must not change credited label: %+v", credits[0])
	}
}

func TestAcceptedProjectionToMaterializationUsesSelectedReleaseOnly(t *testing.T) {
	releaseID := uuid.New()
	trackID := uuid.New()
	recordingKey := "recording-a"
	selected := frozenTestRelease(releaseID, "release-a", `{"title":"ignored","date":"2001","label-info":[{"label":{"name":"A"}},{"label":{"name":"A"}}],"artist-credit":[{"name":"Credit name","joinphrase":" & ","artist":{"id":"artist-a"}},{"name":"Again","joinphrase":" feat. ","artist":{"id":"artist-a"}}],"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"recording-a","title":"Track title","artist-credit":[{"name":"Guest","joinphrase":" + ","artist":{"id":"artist-a"}}]}]}`)
	selected.Tracks = []catalogdb.MatchingReleaseTrack{{ID: trackID, Medium: 0, Position: 0, RecordingProviderKey: recordingKey, RecordingTitle: "recording fallback"}}
	other := frozenTestRelease(uuid.New(), "release-b", `{"artist-credit":[{"name":"Wrong","artist":{"id":"artist-b"}}],"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"recording-a","title":"wrong track"}]}`)
	other.Tracks = []catalogdb.MatchingReleaseTrack{{Medium: 0, Position: 0, RecordingProviderKey: recordingKey, RecordingTitle: "wrong recording"}}
	snapshot := ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{selected, other}, ProjectionEntities: []MatchingProjectionEntity{
		{Kind: "recording", ProviderKey: recordingKey, Name: "recording source", Fields: json.RawMessage(`{"title":"recording fields title"}`), FieldEvidence: json.RawMessage(`{"title":{"authority":2,"fetch_order":8}}`)},
		{Kind: "artist", ProviderKey: "artist-a", Name: "Canonical artist", Complete: true, Fields: json.RawMessage(`{}`), FieldEvidence: json.RawMessage(`{"name":{"authority":2,"fetch_order":9}}`)},
	}}
	assignment := FrozenTrackAssignment{ProviderTrackID: trackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: recordingKey, Medium: 0, Position: 0}
	got, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{assignment})
	if err != nil {
		t.Fatal(err)
	}
	if got.Release.Title != "release name release-a" || got.Tracks[0].Title != "Track title" {
		t.Fatalf("unexpected titles: %#v", got)
	}
	if got.Tracks[0].TitleSource == nil || got.Tracks[0].TitleSource.EntityKind != "release" || got.Tracks[0].TitleSource.Authority != 2 || got.Tracks[0].TitleSource.FetchOrder != 2 {
		t.Fatalf("normalized track title provenance missing: %#v", got.Tracks[0].TitleSource)
	}
	if got.Release.Credits[0].Name != "Credit name" || got.Release.Credits[0].JoinPhrase != " & " || got.Release.Credits[1].Position != 1 || got.Release.Credits[1].ArtistProviderKey != "artist-a" {
		t.Fatalf("release credits lost raw ordering or repeated credited artists: %#v", got.Release.Credits)
	}
	if got.Release.Credits[0].ArtistName != "Canonical artist" || got.Release.Credits[0].ArtistNameSource == nil {
		t.Fatalf("artist entity evidence was not used: %#v", got.Release.Credits[0])
	}
	if got.Tracks[0].Credits[0].Name != "Guest" || got.Tracks[0].Credits[0].JoinPhrase != " + " {
		t.Fatalf("track credit not preserved: %#v", got.Tracks[0].Credits)
	}
	if got.Release.FieldSources["date"].Field != "date" || got.Release.FieldSources["label-info"].Field != "label-info" {
		t.Fatalf("raw accepted metadata field sources missing: %#v", got.Release.FieldSources)
	}
	if !strings.Contains(string(got.Release.Fields), `"label-info":[{"label":{"name":"A"}},{"label":{"name":"A"}}]`) {
		t.Fatalf("raw field arrays were not retained: %s", got.Release.Fields)
	}
	repeated, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{assignment})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, repeated) {
		t.Fatal("repeated conversion was not stable")
	}

	t.Run("fallback stage reuse", func(t *testing.T) {
		calls := 0
		counted := func(s ProviderMatchingSnapshot, key string, assignments []FrozenTrackAssignment, entities fallbackEntities) (FrozenMaterialization, error) {
			calls++
			return materializeAcceptedProjection(s, key, assignments, entities)
		}
		pass := newFallbackMaterializationPass(counted)
		first, err := pass.forStage(snapshot)(0)
		if err != nil || !reflect.DeepEqual(first, got) {
			t.Fatalf("first stage mismatch: %v", err)
		}
		mutate := func(m FrozenMaterialization) {
			m.Release.Fields[0] = '!'
			delete(m.Release.FieldSources, "date")
			m.Release.Credits[0].ArtistNameSource.FetchOrder++
			m.Tracks[0].TitleSource.FetchOrder++
			m.Tracks[0].Credits[0].Name = "changed"
		}
		mutate(first)
		narrow := snapshot
		narrow.Releases = []catalogdb.MatchingRelease{selected}
		narrow.Releases[0].Fields = slices.Clone(selected.Fields)
		narrow.ProjectionEntities = slices.Clone(snapshot.ProjectionEntities)
		for range 2 {
			m, err := pass.forStage(narrow)(0)
			if err != nil || calls != 1 || !reflect.DeepEqual(m, got) {
				t.Fatalf("shared edition mismatch: calls=%d err=%v", calls, err)
			}
			mutate(m)
		}
		// Publication must start from a fresh pass even for identical inputs.
		publish := newFallbackMaterializationPass(counted)
		if m, err := publish.forStage(narrow)(0); err != nil || calls != 2 || !reflect.DeepEqual(m, got) {
			t.Fatalf("publication did not rebuild: calls=%d err=%v", calls, err)
		}
		updated := narrow
		updated.ProjectionEntities = slices.Clone(narrow.ProjectionEntities)
		updated.ProjectionEntities[1].Name = "updated before publication"
		fresh := newFallbackMaterializationPass(counted)
		m, err := fresh.forStage(updated)(0)
		if err != nil || calls != 3 || m.Release.Credits[0].ArtistName != updated.ProjectionEntities[1].Name {
			t.Fatalf("fresh pass ignored artist update: calls=%d err=%v", calls, err)
		}
		for _, change := range []string{"revision", "configuration", "evidence", "recording", "artist", "missing", "ambiguous", "ambiguous recording", "duplicate", "malformed"} {
			t.Run(change, func(t *testing.T) {
				s := narrow
				s.Releases = slices.Clone(narrow.Releases)
				s.ProjectionEntities = slices.Clone(narrow.ProjectionEntities)
				switch change {
				case "revision":
					s.AcceptedProjectionRevision = "new"
				case "configuration":
					s.Source.ConfigurationIdentity = "new"
				case "evidence":
					s.Releases[0].FieldEvidence = maps.Clone(selected.FieldEvidence)
					s.Releases[0].FieldEvidence["date"] = catalogdb.FieldEvidence{Authority: 2, FetchOrder: 11}
				case "recording":
					s.ProjectionEntities[0].Name = "different recording"
				case "artist":
					s.ProjectionEntities[1].Name = "different artist"
				case "missing":
					s.ProjectionEntities = s.ProjectionEntities[:1]
				case "ambiguous":
					duplicate := s.ProjectionEntities[1]
					duplicate.ProviderKey = "ARTIST-A"
					s.ProjectionEntities = append(s.ProjectionEntities, duplicate)
				case "ambiguous recording":
					duplicate := s.ProjectionEntities[0]
					duplicate.ProviderKey = strings.ToUpper(duplicate.ProviderKey)
					s.ProjectionEntities = append(s.ProjectionEntities, duplicate)
				case "duplicate":
					s.Releases = append(s.Releases, selected)
				case "malformed":
					s.ProjectionEntities[0].Fields = json.RawMessage(`{`)
				}
				want, wantErr := acceptedProjectionToMaterialization(s, selected.ProviderKey, []FrozenTrackAssignment{assignment})
				before := calls
				actual, actualErr := publish.forStage(s)(0)
				if calls != before+1 || !reflect.DeepEqual(actual, want) || !reflect.DeepEqual(actualErr, wantErr) {
					t.Fatalf("changed stage differs from direct conversion: calls=%d err=%v want=%v", calls-before, actualErr, wantErr)
				}
				if _, err := publish.forStage(narrow)(0); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func TestAcceptedProjectionToMaterializationCreditsFallbackAndExplicitEmpty(t *testing.T) {
	releaseID := uuid.New()
	key := "recording-a"
	firstTrackID, secondTrackID := uuid.New(), uuid.New()
	release := frozenTestRelease(releaseID, "release-a", `{"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"recording-a","artist-credit":[]},{"medium":0,"position":1,"recording_provider_key":"recording-a"}]}`)
	release.Tracks = []catalogdb.MatchingReleaseTrack{
		{ID: firstTrackID, Medium: 0, Position: 0, RecordingProviderKey: key, RecordingTitle: "first"},
		{ID: secondTrackID, Medium: 0, Position: 1, RecordingProviderKey: key},
	}
	snapshot := ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}, ProjectionEntities: []MatchingProjectionEntity{{Kind: "recording", ProviderKey: key, Name: "recording name", Fields: json.RawMessage(`{"artist-credit":[{"name":"Recording display","joinphrase":" and ","artist":{"id":"artist-c"}}]}`), FieldEvidence: json.RawMessage(`{"artist-credit":{"authority":3,"fetch_order":12},"__direct_recording_lookup":{"authority":3,"fetch_order":12}}`)}}}
	assignments := []FrozenTrackAssignment{
		{ProviderTrackID: firstTrackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: key, Medium: 0, Position: 0},
		{ProviderTrackID: secondTrackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: key, Medium: 0, Position: 1},
	}
	got, err := acceptedProjectionToMaterialization(snapshot, "release-a", assignments)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tracks[0].Credits == nil || len(got.Tracks[0].Credits) != 0 {
		t.Fatalf("explicit empty track credits must suppress recording credits: %#v", got.Tracks[0].Credits)
	}
	if len(got.Tracks[1].Credits) != 1 || got.Tracks[1].Credits[0].Name != "Recording display" {
		t.Fatalf("absent track credits must inherit recording credits: %#v", got.Tracks[1].Credits)
	}
	if got.Tracks[1].Title != "recording name" {
		t.Fatalf("recording name should be title fallback: %q", got.Tracks[1].Title)
	}
}

func TestAcceptedProjectionToMaterializationRejectsInvalidIdentityAndMissingData(t *testing.T) {
	releaseID := uuid.New()
	trackID := uuid.New()
	release := frozenTestRelease(releaseID, "release-a", `{"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"recording-a"}]}`)
	release.Tracks = []catalogdb.MatchingReleaseTrack{{ID: trackID, Medium: 0, Position: 0, RecordingProviderKey: "recording-a"}}
	snapshot := ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}}
	valid := FrozenTrackAssignment{ProviderTrackID: trackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: "recording-a", Medium: 0, Position: 0}
	for _, test := range []struct {
		name         string
		releaseKey   string
		id           uuid.UUID
		recordingKey string
		coordinates  bool
	}{
		{name: "foreign release", releaseKey: "release-b", id: releaseID, recordingKey: "recording-a", coordinates: true},
		{name: "missing edge ID", releaseKey: "release-a", id: uuid.Nil, recordingKey: "recording-a", coordinates: true},
		{name: "missing accepted layout", releaseKey: "release-a", id: releaseID, recordingKey: "recording-missing", coordinates: true},
		{name: "missing coordinate", releaseKey: "release-a", id: releaseID, recordingKey: "recording-a", coordinates: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			assignment := valid
			assignment.ReleaseKey = test.releaseKey
			assignment.ProviderReleaseID = test.id
			assignment.RecordingKey = test.recordingKey
			if !test.coordinates {
				assignment.Medium = 9
			}
			if _, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{assignment}); err == nil {
				t.Fatal("expected invalid assignment to be rejected")
			}
		})
	}
	second := valid
	second.Medium = 1
	partial, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{valid, second})
	if !errors.Is(err, errInvalidFrozenMaterialization) || err.Error() != errInvalidFrozenMaterialization.Error()+": provider track ID has conflicting coordinates" {
		t.Fatalf("unexpected error for conflicting second assignment: %v", err)
	}
	if !reflect.DeepEqual(partial, FrozenMaterialization{}) {
		t.Fatalf("second assignment failed but returned a partial materialization: %+v", partial)
	}
	if _, err := acceptedProjectionToMaterialization(snapshot, "absent", nil); err == nil {
		t.Fatal("missing selected release must be rejected")
	}
	wrongID := valid
	wrongID.ProviderTrackID = uuid.New()
	if _, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{wrongID}); err == nil {
		t.Fatal("wrong nonzero provider track ID at a valid coordinate must be rejected")
	}
	reused, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{valid, valid})
	if err != nil || len(reused.Tracks) != 1 {
		t.Fatalf("reusing the same accepted assignment should materialize once: %#v, %v", reused, err)
	}

	// A malformed array invalidates even a decodable prefix. Invalid credits
	// on a successfully matched position must still fail materialization.
	snapshot.Releases[0].Fields = json.RawMessage(`{"normalized_tracks":[
		{"recording_provider_key":"recording-a","title":"partial"},{"position":"bad"}]}`)
	got, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{valid})
	if err != nil || len(got.Tracks) != 1 || got.Tracks[0].Title != "" {
		t.Fatalf("malformed normalized array supplied a position: %+v, %v", got, err)
	}
	snapshot.Releases[0].Fields = json.RawMessage(`{"normalized_tracks":[{"recording_provider_key":"recording-a","artist-credit":42}]}`)
	if _, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{valid}); !errors.Is(err, errInvalidFrozenMaterialization) {
		t.Fatalf("invalid position credits: %v", err)
	}
}

func TestAcceptedProjectionToMaterializationPreservesCreditProvenanceAndTitleAuthority(t *testing.T) {
	releaseID := uuid.New()
	trackID := uuid.New()
	key := "recording-a"
	release := frozenTestRelease(releaseID, "release-a", `{"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"recording-a","artist-credit":[{"name":"Track credit","artist":{"id":"track-artist"}}]}]}`)
	release.FieldEvidence["artist-credit"] = catalogdb.FieldEvidence{Authority: 4, FetchOrder: 40}
	delete(release.FieldEvidence, "normalized_tracks")
	release.Credits = []catalogdb.MatchingReleaseCredit{
		{Position: 0, ArtistProviderKey: "release-artist-a", Name: "First", Authority: 2, FetchOrder: 11},
		{Position: 1, ArtistProviderKey: "release-artist-b", Name: "Second", Authority: 3, FetchOrder: 22},
	}
	release.Tracks = []catalogdb.MatchingReleaseTrack{{ID: trackID, Medium: 0, Position: 0, RecordingProviderKey: key, RecordingTitle: "track fallback"}}
	snapshot := ProviderMatchingSnapshot{
		Releases: []catalogdb.MatchingRelease{release},
		ProjectionEntities: []MatchingProjectionEntity{{
			Kind: "recording", ProviderKey: key, Name: "Recording.Name", Fields: json.RawMessage(`{"title":"conflicting fields.title","artist-credit":[{"name":"Recording credit","artist":{"id":"recording-artist"}}]}`),
			FieldEvidence: json.RawMessage(`{"title":{"authority":5,"fetch_order":55},"artist-credit":{"authority":6,"fetch_order":66},"__direct_recording_lookup":{"authority":3,"fetch_order":66}}`),
		}},
	}
	assignment := FrozenTrackAssignment{ProviderTrackID: trackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: key}
	got, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{assignment})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Release.Credits) != 2 || got.Release.Credits[0].Source == nil || got.Release.Credits[0].Source.Authority != 2 || got.Release.Credits[0].Source.FetchOrder != 11 || got.Release.Credits[1].Source == nil || got.Release.Credits[1].Position != 1 || got.Release.Credits[1].Source.Authority != 3 || got.Release.Credits[1].Source.FetchOrder != 22 {
		t.Fatalf("fallback credit provenance must match every credit: %#v", got.Release.Credits)
	}
	if got.Release.FieldSources["artist-credit"].Authority != 2 {
		t.Fatalf("global fallback evidence must come from an actual credit: %#v", got.Release.FieldSources["artist-credit"])
	}
	track := got.Tracks[0]
	if track.Title != "Recording.Name" || track.TitleSource == nil || track.TitleSource.EntityKind != "recording" || track.TitleSource.Authority != 5 {
		t.Fatalf("recording name should win conflicting fields.title: %#v", track)
	}
	if len(track.Credits) != 1 || track.Credits[0].Source != nil || track.CreditSource != nil {
		t.Fatalf("normalized credits without field evidence must not manufacture provenance: %#v", track)
	}
}

func TestAcceptedProjectionToMaterializationUsesNormalizedPositionData(t *testing.T) {
	releaseID := uuid.New()
	const key = "recording-a"
	release := frozenTestRelease(releaseID, "release-a", `{"normalized_tracks":[
		{"medium":0,"position":0,"musicbrainz_position":0,"recording_provider_key":"recording-a","length":0,"recording":{"id":"recording-a","title":"Pregap"}},
		{"medium":0,"position":1,"musicbrainz_position":1,"recording_provider_key":"recording-a","length":90000,"recording":{"id":"recording-a","title":"First regular","artist-credit":[{"name":"First artist","artist":{"id":"first-artist"}}]}},
		{"medium":0,"position":2,"musicbrainz_position":4,"recording_provider_key":"recording-a","length":94000,"recording":{"id":"recording-a","title":"After gap"}}]}`)
	release.FieldEvidence["normalized_tracks"] = catalogdb.FieldEvidence{Authority: 3, FetchOrder: 40}
	var assignments []FrozenTrackAssignment
	wantTracks := []struct {
		title  string
		length int64
	}{{"Pregap", 0}, {"First regular", 90000}, {"After gap", 94000}}
	for position, want := range wantTracks {
		id := uuid.New()
		length := acceptedReleaseTrackLength(release.Fields, release.FieldEvidence, 0, position, key, 3, 40)
		if length == nil || *length != want.length {
			t.Fatalf("slot %d: want accepted length %d, got %v", position, want.length, length)
		}
		release.Tracks = append(release.Tracks, catalogdb.MatchingReleaseTrack{
			ID: id, Position: position, RecordingProviderKey: key, Authority: 3, FetchOrder: 40, ReleaseLengthMS: length,
		})
		assignments = append(assignments, FrozenTrackAssignment{
			ProviderTrackID: id, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: key, Position: position,
		})
	}
	snapshot := ProviderMatchingSnapshot{
		Releases: []catalogdb.MatchingRelease{release},
		ProjectionEntities: []MatchingProjectionEntity{{
			Kind: "recording", ProviderKey: key, Name: "Unmarked shared title",
			Fields:        json.RawMessage(`{"artist-credit":[{"name":"Unmarked shared credit","artist":{"id":"shared-artist"}}]}`),
			FieldEvidence: json.RawMessage(`{"artist-credit":{"authority":3,"fetch_order":40}}`),
		}},
	}
	got, err := acceptedProjectionToMaterialization(snapshot, "release-a", assignments)
	if err != nil {
		t.Fatal(err)
	}
	for position, want := range wantTracks {
		track := got.Tracks[position]
		if track.RecordingTitle != "" || len(track.RecordingCredits) != 0 || track.RecordingTitleSource != nil || track.RecordingCreditSource != nil {
			t.Errorf("slot %d: unmarked shared recording projection leaked: %+v", position, track)
		}
		if track.Title != want.title || track.TitleSource == nil || track.TitleSource.EntityKind != "release" ||
			track.TitleSource.Field != "normalized_tracks" || track.TitleSource.Authority != 3 || track.TitleSource.FetchOrder != 40 {
			t.Errorf("slot %d: want position-scoped title %q, got %+v", position, want.title, track)
		}
		if track.TrackLengthMS == nil || *track.TrackLengthMS != want.length {
			t.Errorf("slot %d: want frozen length %d, got %+v", position, want.length, track)
		}
	}
	track := got.Tracks[1]
	if len(track.Credits) != 1 || track.Credits[0].Name != "First artist" || track.CreditSource == nil ||
		track.CreditSource.Field != "normalized_tracks" || track.CreditSource.Authority != 3 || !track.TrackCreditOverride {
		t.Fatalf("embedded credits not recovered as position data: %+v", track)
	}

	// Rebuild the same release with different position data. EqualFold matches
	// the Kelvin sign with K, and the first matching row owns the override.
	snapshot.Releases[0].Fields = json.RawMessage(`{"normalized_tracks":[
		{"recording_provider_key":"other","title":"wrong recording"},
		{"recording_provider_key":"K","title":"first","artist-credit":[]},
		{"recording_provider_key":"K","title":"later"},
		{"medium":1,"recording_provider_key":"K","title":"second disc","artist-credit":null}]}`)
	for i := range 2 {
		row := &snapshot.Releases[0].Tracks[i]
		row.Medium, row.Position, row.RecordingProviderKey = i, 0, "K"
		assignments[i].Medium, assignments[i].Position, assignments[i].RecordingKey = i, 0, "K"
	}
	got, err = acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{assignments[1], assignments[0]})
	if err != nil || len(got.Tracks) != 2 || got.Tracks[0].Title != "second disc" || got.Tracks[0].TrackCreditOverride ||
		got.Tracks[1].Title != "first" || !got.Tracks[1].TrackCreditOverride {
		t.Fatalf("position order or first matching override changed: %+v, %v", got.Tracks, err)
	}
}

func TestAcceptedProjectionToMaterializationIgnoresUnprovenRecordingProjection(t *testing.T) {
	releaseID, trackID := uuid.New(), uuid.New()
	key := "recording-a"
	for _, test := range []struct {
		name      string
		item      string
		authority int
	}{
		{name: "normalized evidence mismatch", item: `{"medium":0,"position":0,"recording_provider_key":"recording-a","recording":{"id":"recording-a","title":"Unproven"}}`, authority: 2},
		{name: "embedded recording mismatch", item: `{"medium":0,"position":0,"recording_provider_key":"recording-a","recording":{"id":"recording-b","title":"Unproven"}}`, authority: 3},
		{name: "normalized slot mismatch", item: `{"medium":0,"position":1,"recording_provider_key":"recording-a","recording":{"id":"recording-a","title":"Unproven"}}`, authority: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			fields := `{"media":[{"tracks":[{"position":1,"length":90000,"recording":{"id":"recording-a","title":"Raw media title"}}]}],"normalized_tracks":[` + test.item + `]}`
			release := frozenTestRelease(releaseID, "release-a", fields)
			release.Tracks = []catalogdb.MatchingReleaseTrack{{ID: trackID, Medium: 0, Position: 0, RecordingProviderKey: key, Authority: 3, FetchOrder: 40}}
			release.FieldEvidence = map[string]catalogdb.FieldEvidence{
				"normalized_tracks": {Authority: test.authority, FetchOrder: 40},
				"__tracks":          {Authority: 3, FetchOrder: 40},
				"media":             {Authority: 3, FetchOrder: 40},
			}
			snapshot := ProviderMatchingSnapshot{
				Releases: []catalogdb.MatchingRelease{release},
				ProjectionEntities: []MatchingProjectionEntity{{
					Kind: "recording", ProviderKey: key, Name: "Unmarked shared title",
					Fields:        json.RawMessage(`{"artist-credit":[{"name":"Unmarked shared credit","artist":{"id":"shared-artist"}}]}`),
					FieldEvidence: json.RawMessage(`{"artist-credit":{"authority":3,"fetch_order":40}}`),
				}},
			}
			got, err := acceptedProjectionToMaterialization(snapshot, "release-a", []FrozenTrackAssignment{{
				ProviderTrackID: trackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: key, Medium: 0, Position: 0,
			}})
			if err != nil {
				t.Fatal(err)
			}
			track := got.Tracks[0]
			if track.RecordingTitle != "" || len(track.RecordingCredits) != 0 || track.RecordingTitleSource != nil || track.RecordingCreditSource != nil {
				t.Fatalf("unmarked shared recording projection leaked: %#v", track)
			}
			if track.Title != "" || len(track.Credits) != 0 || track.TitleSource != nil || track.CreditSource != nil {
				t.Fatalf("unproven recording projection leaked into position data: %#v", track)
			}
			if track.TrackLengthMS != nil {
				t.Fatalf("unproven media length leaked into position data: %#v", track)
			}
		})
	}
}

func TestAcceptedProjectionToMaterializationDoesNotMutateInputs(t *testing.T) {
	release := frozenTestRelease(uuid.New(), "release-a", `{"date":"2020","label-info":[1,1]}`)
	snapshot := ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}}
	before, _ := json.Marshal(snapshot)
	if _, err := acceptedProjectionToMaterialization(snapshot, "release-a", nil); err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(snapshot)
	if string(before) != string(after) {
		t.Fatal("converter mutated its input snapshot")
	}
}

func TestAcceptedProjectionToMaterializationPreservesPositionStructure(t *testing.T) {
	releaseID, trackID := uuid.New(), uuid.New()
	key := "recording-a"
	release := frozenTestRelease(releaseID, "release-a", `{"media":[{"position":1,"title":"Disc A","format":"CD","tracks":[{"number":"A1","length":123000,"recording":{"id":"recording-a","title":"Media track"}}]}],"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"recording-a","displayed_number":"A1","length":123000,"recording":{"id":"recording-a","title":"Media track"}}]}`)
	release.FieldEvidence["media"] = catalogdb.FieldEvidence{Authority: 2, FetchOrder: 2}
	release.Tracks = []catalogdb.MatchingReleaseTrack{{
		ID: trackID, Medium: 0, Position: 0, DisplayedNumber: "A1", RecordingProviderKey: key,
		ReleaseLengthMS: frozenInt64Pointer(123000), Authority: 2, FetchOrder: 2,
	}}
	got, err := acceptedProjectionToMaterialization(ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}}, "release-a", []FrozenTrackAssignment{{
		ProviderTrackID: trackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: key, Medium: 0, Position: 0,
	}})
	if err != nil {
		t.Fatal(err)
	}
	track := got.Tracks[0]
	if track.DisplayedNumber != "A1" {
		t.Fatalf("displayed number=%q, want exact provider string A1", track.DisplayedNumber)
	}
	if track.TrackLengthMS == nil || *track.TrackLengthMS != 123000 {
		t.Fatalf("track length=%v, want exact position length 123000", track.TrackLengthMS)
	}
	if track.MediumTitle != "Disc A" || track.MediumFormat != "CD" {
		t.Fatalf("medium title/format=%q/%q, want accepted media values", track.MediumTitle, track.MediumFormat)
	}
}

func TestAcceptedProjectionToMaterializationDoesNotBorrowMediaLength(t *testing.T) {
	releaseID, trackID := uuid.New(), uuid.New()
	key := "recording-a"
	release := frozenTestRelease(releaseID, "release-a", `{"media":[{"position":1,"title":"Disc A","format":"CD","tracks":[{"position":2,"length":90000,"recording":{"id":"recording-a","length":91000}}]}],"normalized_tracks":[{"medium":0,"position":0,"musicbrainz_position":2,"recording_provider_key":"recording-a","recording":{"id":"recording-a","length":91000}}]}`)
	release.FieldEvidence["media"] = catalogdb.FieldEvidence{Authority: 2, FetchOrder: 2}
	release.Tracks = []catalogdb.MatchingReleaseTrack{{
		ID: trackID, Medium: 0, Position: 0, DisplayedNumber: "01", RecordingProviderKey: key, Authority: 2, FetchOrder: 2,
	}}
	got, err := acceptedProjectionToMaterialization(ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}}, "release-a", []FrozenTrackAssignment{{
		ProviderTrackID: trackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: key, Medium: 0, Position: 0,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Tracks[0].TrackLengthMS != nil || acceptedReleaseTrackLength(release.Fields, release.FieldEvidence, 0, 0, key, 2, 2) != nil {
		t.Fatal("absent normalized length must not be replaced by raw media or recording length")
	}
}

func TestAcceptedProjectionToMaterializationRejectsForeignMediaEvidence(t *testing.T) {
	releaseID, trackID := uuid.New(), uuid.New()
	key := "recording-a"
	release := frozenTestRelease(releaseID, "release-a", `{"media":[{"position":1,"title":"Disc A","format":"CD","tracks":[{"length":91000,"recording":{"id":"recording-a"}}]}],"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"recording-a","recording":{"id":"recording-a"}}]}`)
	release.FieldEvidence["media"] = catalogdb.FieldEvidence{Authority: 3, FetchOrder: 40}
	release.Tracks = []catalogdb.MatchingReleaseTrack{{
		ID: trackID, Medium: 0, Position: 0, DisplayedNumber: "1", RecordingProviderKey: key, Authority: 2, FetchOrder: 2,
	}}
	got, err := acceptedProjectionToMaterialization(ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}}, "release-a", []FrozenTrackAssignment{{
		ProviderTrackID: trackID, ProviderReleaseID: releaseID, ReleaseKey: "release-a", RecordingKey: key, Medium: 0, Position: 0,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Tracks[0].MediumTitle != "" || got.Tracks[0].MediumFormat != "" || got.Tracks[0].TrackLengthMS != nil {
		t.Fatalf("foreign media evidence leaked into position structure: %#v", got.Tracks[0])
	}
}

func frozenInt64Pointer(value int64) *int64 { return &value }

func frozenTestRelease(id uuid.UUID, key, fields string) catalogdb.MatchingRelease {
	return catalogdb.MatchingRelease{ID: id, ProviderKey: key, Name: "release name " + key, Fields: json.RawMessage(fields), FieldEvidence: map[string]catalogdb.FieldEvidence{"title": {Authority: 1, FetchOrder: 1}, "artist-credit": {Authority: 1, FetchOrder: 1}, "normalized_tracks": {Authority: 2, FetchOrder: 2}, "date": {Authority: 1, FetchOrder: 1}, "label-info": {Authority: 1, FetchOrder: 1}}}
}
