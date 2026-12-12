package persistence

import (
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

func TestCurrentProviderRefreshPatchUsesOnlyApplicableCurrentDelta(t *testing.T) {
	delta := PublicationMusicBrainzDelta{
		BeforeTags: map[string][]string{
			"TITLE": {"first"}, "ALBUM": {"old album"}, "ARTIST": {"old artist"},
			"PERFORMER:Drums": {"old credit"}, "DATE": {"2025"}, "COMMENT": {"old"},
		},
		AfterTags: map[string][]string{
			"TITLE": {"latest"}, "ALBUM": {"new album"}, "ARTIST": {"new artist"},
			"PERFORMER:Drums": {"new credit"}, "DATE": {}, "COMMENT": {"old"},
		},
	}
	live := map[string][]string{
		"TITLE": {"latest"}, "ALBUM": {"another album"}, "ARTIST": {"new artist"},
		"PERFORMER:Drums": {"new credit"}, "DATE": {}, "COMMENT": {"old"},
	}
	current := map[string][]string{
		"TITLE": {"first"}, "ALBUM": {"old album"}, "DATE": {"2025"},
	}
	want := map[string][]string{"TITLE": {"latest"}, "DATE": {}}
	if got := currentProviderRefreshPatch(delta, live, current, []string{"ARTIST", "MUSICBRAINZ_PERFORMERID"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("current refresh patch = %#v, want %#v", got, want)
	}
	// A later demand for the same values does not prepare another candidate
	// after the earlier result has actually been installed.
	current["TITLE"] = live["TITLE"]
	delete(current, "DATE")
	if got := currentProviderRefreshPatch(delta, live, current, []string{"ARTIST", "MUSICBRAINZ_PERFORMERID"}); len(got) != 0 {
		t.Fatalf("installed tags are already current, got patch %#v", got)
	}
}

func TestCurrentProviderRefreshKeepsCanonicalReservation(t *testing.T) {
	t.Parallel()

	const template = "{TRACK_NAME}"
	for _, tt := range []struct {
		name        string
		target      string
		before      string
		after       string
		sameDelta   bool
		reservation bool
	}{
		{name: "latest tags only", target: "A.flac", before: "A", after: "A", reservation: true},
		{name: "existing same-path authority", target: "A.flac", before: "A", after: "B", sameDelta: true, reservation: true},
		{name: "new move needs a reservation", target: "A.flac", before: "A", after: "B"},
		{name: "new tags keep reserved collision path", target: "B-suffix.flac", before: "A", after: "B", reservation: true},
		{name: "new path cannot reuse reserved collision path", target: "B-suffix.flac", before: "A", after: "C"},
		{name: "revert cannot use obsolete reservation", target: "B-suffix.flac", before: "A", after: "A"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			delta := PublicationMusicBrainzDelta{
				PathTemplate: template, BeforePathTokens: map[string]string{"TRACK_NAME": tt.before},
				AfterPathTokens: map[string]string{"TRACK_NAME": tt.after},
			}
			digest := delta.Digest()
			refresh := &PublicationProviderTagRefresh{
				PathTemplate: template, AfterPathTokens: map[string]string{"TRACK_NAME": "B"},
				DeltaDigest: "older digest",
			}
			if tt.sameDelta {
				refresh.DeltaDigest = digest
			}
			if got := currentProviderRefreshKeepsReservation("A.flac", tt.target, refresh, delta, digest); got != tt.reservation {
				t.Fatalf("keep reservation = %v, want %v", got, tt.reservation)
			}
		})
	}
}

func TestCurrentExecutionSourceKeepsApprovedSourceAndStream(t *testing.T) {
	admitted := *publicationAudioUpgradeFixture(t).Audio
	source := FirstPublicationSource{
		AssociationID: uuid.New(),
		Selection: PublicationSourceSelection{
			RootID: admitted.RootID, LocationID: admitted.LocationID, WorkID: admitted.WorkID,
			MediaVariantID: admitted.MediaVariantID, ConfiguredPath: admitted.ConfiguredRootPath,
			InventoryPath: admitted.InventoryRootPath, RelativePath: admitted.RelativePath,
			SizeBytes: admitted.SizeBytes, MTime: admitted.MTime,
		},
		Input: admitted,
	}
	source.Input.AnalysedMetadata = &PublicationAnalysedMetadata{Tags: map[string][]string{"ENCODEDBY": {"updated"}}}
	wrongLocation, wrongStream, wrongAssociation := source, source, source
	wrongLocation.Selection.LocationID = uuid.New()
	wrongStream.Input.AudioFacts.StreamIndex++
	wrongAssociation.AssociationID = uuid.New()
	for _, invalid := range []FirstPublicationSource{wrongLocation, wrongStream, wrongAssociation} {
		if _, err := currentExecutionSource([]FirstPublicationSource{invalid}, admitted, &source.AssociationID); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("retargeted source accepted: %v", err)
		}
	}
	if _, err := currentExecutionSource([]FirstPublicationSource{source}, admitted, nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("source without the current selection accepted: %v", err)
	}
	got, err := currentExecutionSource([]FirstPublicationSource{source}, admitted, &source.AssociationID)
	if err != nil || !reflect.DeepEqual(got.Input.AnalysedMetadata, source.Input.AnalysedMetadata) {
		t.Fatalf("held source returned stale evidence: %+v, %v", got, err)
	}
}
