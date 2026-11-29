package publication

import (
	"reflect"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

func TestProjectSelectedSourceTagsFillsOnlyApprovedUnresolvedFields(t *testing.T) {
	desired := &librarymetadata.Envelope{
		Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition,
		Desired: map[string]librarymetadata.FieldValue{
			"comment": {
				State: librarymetadata.StateExplicitEmpty, Authority: librarymetadata.AuthorityManual,
				Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual},
			},
			"subtitle": {
				State: librarymetadata.StateValue, Value: "Saved", Authority: librarymetadata.AuthorityManual,
				Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceManual},
			},
		},
	}
	input := TagProjectionInput{
		Release:         ReleaseTags{Title: "Matched album", ArtistCreditTerminal: true},
		Position:        PositionTags{Title: "Same title", ArtistCreditTerminal: true, Desired: desired},
		OutputContainer: AudioContainerM4A,
	}
	source := map[string][]string{
		"TITLE": {"Same title"}, "TITLESORT": {"Sort title"}, "ALBUM": {"A different edition"},
		"COMMENT": {"Do not restore"}, "SUBTITLE": {"Source subtitle"},
		"BPM": {"101.5"}, "KEY": {"D minor"}, "WRITER": {"Composer, A", "Composer B"},
		"MOVEMENTNAME": {"Part"}, "MOVEMENTNUMBER": {"2"}, "MOVEMENTCOUNT": {"3"},
		"WORK": {"First work", "Second work"}, "ENCODEDBY": {"Other audio encoder"},
		"MUSICBRAINZ_WORKID": {"a76fda3c-99d6-47a2-bfb6-4d6c8f39ba3b"}, "ITUNESADVISORY": {"1"},
		"ISRC": {"USAAA0100001"}, "LABEL": {"Unmatched edition label"}, "CUSTOM": {"Not a portable field"},
		"REPLAYGAIN_TRACK_GAIN": {"-3 dB"}, "PERFORMER:GUITAR": {"Guitarist"},
	}
	result, err := ProjectSelectedSourceTags(input, source, AudioCodecAAC)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]string{
		"ALBUM": {"Matched album"}, "COMMENT": {}, "SUBTITLE": {"Saved"}, "TITLESORT": {"Sort title"},
		"COMPOSER":     {"Composer, A", "Composer B"},
		"MOVEMENTNAME": {"Part"}, "MOVEMENT": {"2"}, "MOVEMENTTOTAL": {"3"},
		"WORK": {"First work", "Second work"},
	} {
		if got := result.Tags[name]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"KEY", "INITIALKEY", "BPM", "ENCODEDBY", "MUSICBRAINZ_WORKID", "ITUNESADVISORY", "ISRC", "LABEL", "CUSTOM", "REPLAYGAIN_TRACK_GAIN"} {
		if _, present := result.Tags[name]; present {
			t.Errorf("unexpected %s = %q", name, result.Tags[name])
		}
	}
	if len(result.Notices) == 0 {
		t.Error("expected a notice for the unsupported M4A performer credit")
	}
	input.OutputContainer = AudioContainerFLAC
	flac, err := ProjectSelectedSourceTags(input, source, AudioCodecCopy)
	if err != nil {
		t.Fatal(err)
	}
	if got := flac.Tags["PERFORMER:GUITAR"]; !reflect.DeepEqual(got, []string{"Guitarist"}) {
		t.Errorf("FLAC performer = %q", got)
	}
	if got := flac.Tags["BPM"]; !reflect.DeepEqual(got, []string{"101.5"}) {
		t.Errorf("FLAC BPM = %q", got)
	}
}
