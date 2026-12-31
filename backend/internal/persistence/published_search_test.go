package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestPublishedSearchBindingTargets(t *testing.T) {
	if IsPublishedBindingBusy(ErrIncomingMatchConflict) {
		t.Fatal("stale delivery classified as busy")
	}
	for _, busy := range []error{errAutomaticBindingBusy, errPublishedCatalogBusy} {
		if !errors.Is(busy, ErrIncomingMatchConflict) || !IsPublishedBindingBusy(errors.Join(ErrIncomingMatchConflict, busy)) {
			t.Fatalf("lost temporary binding conflict: %v", busy)
		}
	}
	first, second := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	position, target, track := uuid.New(), uuid.New(), uuid.New()
	album := PublishedAlbum{Positions: map[uuid.UUID]domain.MediaVariantID{position: first, uuid.New(): second}}
	pair := MatchingLayoutDecisionAssignment{FileMemberID: first, ProviderTrackID: track}
	result := PublishedSearchResult{Target: target, Pairs: []MatchingLayoutDecisionAssignment{pair}}
	if tracks, err := result.bindingTargets(album); err != nil || len(tracks) != 1 || tracks[position] != track {
		t.Fatalf("partial bindings = %v, %v", tracks, err)
	}

	withExtraPair := func(source domain.MediaVariantID, id uuid.UUID) PublishedSearchResult {
		return PublishedSearchResult{Target: target, Pairs: []MatchingLayoutDecisionAssignment{
			pair, {FileMemberID: source, ProviderTrackID: id},
		}}
	}
	album.CurrentKey = "old"
	old := uuid.New()
	album.Snapshot.Releases = []catalogdb.MatchingRelease{{ID: old, ProviderKey: "old"}, {ID: target, ProviderKey: "new"}}
	if change, err := result.replacement(album); err != nil || len(change.tracks) != 0 {
		t.Fatalf("partial winner authorized replacement: %+v, %v", change, err)
	}
	full := withExtraPair(second, uuid.New())
	change, err := full.replacement(album)
	if err != nil || change.old != old || change.target != target || len(change.tracks) != 2 {
		t.Fatalf("full replacement = %+v, %v", change, err)
	}
	recording := uuid.NewString()
	winner := &album.Snapshot.Releases[1]
	winner.ProviderKey, winner.Fields = uuid.NewString(), []byte("{}")
	winner.Tracks = []catalogdb.MatchingReleaseTrack{{ID: track, RecordingProviderKey: recording}}
	digest := func() string {
		t.Helper()
		value, err := editionInputs(PublishedSearchArgs{}, album, "same trial")
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	initial := digest()
	for _, mutate := range []func(){
		func() { winner.Tracks[0].Medium++ },
		func() { winner.Tracks[0].Position++ },
		func() { winner.Tracks[0].ID = uuid.New() },
		func() { winner.ProviderKey = uuid.NewString() },
		func() { winner.ID = uuid.New() },
		func() { album.Positions[position] = second },
	} {
		saved := *winner
		saved.Tracks = append([]catalogdb.MatchingReleaseTrack(nil), winner.Tracks...)
		mutate()
		if digest() == initial {
			t.Fatal("changed translation reused a previous pair")
		}
		*winner, album.Positions[position] = saved, first
	}
	rows := album.Snapshot.Releases
	rows[0], rows[1] = rows[1], rows[0]
	if digest() != initial {
		t.Fatal("candidate order changed score identity")
	}
	rows[0], rows[1] = rows[1], rows[0]
	for _, id := range []string{recording, uuid.NewString(), ""} {
		field := librarymetadata.ManualFieldValue(librarymetadata.StateValue, id, true)
		if id == "" {
			field = librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
		}
		ok, err := change.preservesID(album.Snapshot, position, librarymetadata.ScopePosition, "recording_mbid", field)
		if err != nil || ok != (id == recording || id == "") {
			t.Fatalf("manual recording ID %q: preserved=%v, err=%v", id, ok, err)
		}
	}
	for _, id := range []uuid.UUID{old, uuid.New()} {
		full.Target = id
		if _, err := full.replacement(album); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("accepted non-challenger %s: %v", id, err)
		}
	}
	for name, invalid := range map[string]PublishedSearchResult{
		"missing release": {Pairs: result.Pairs},
		"missing track":   withExtraPair(second, uuid.Nil),
		"unknown source":  withExtraPair(domain.MediaVariantID{3}, uuid.New()),
		"same position":   withExtraPair(first, uuid.New()),
		"same track":      withExtraPair(second, track),
	} {
		if tracks, err := invalid.bindingTargets(album); !errors.Is(err, ErrIncomingMatchConflict) || tracks != nil {
			t.Errorf("%s bindings = %v, %v", name, tracks, err)
		}
	}
	album.Positions[uuid.New()] = first
	if tracks, err := result.bindingTargets(album); !errors.Is(err, ErrIncomingMatchConflict) || tracks != nil {
		t.Fatalf("ambiguous source bindings = %v, %v", tracks, err)
	}
}
