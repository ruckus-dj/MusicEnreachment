package publication

import (
	"reflect"
	"testing"
)

func TestProjectSourceEncoderTags(t *testing.T) {
	current := map[string][]string{
		"TITLE":           {"Track"},
		"ENCODEDBY":       {"old encoder"},
		"ENCODING":        {"old settings"},
		"ENCODERSETTINGS": {"old parameters"},
		"UNRELATED":       {"keep"},
	}
	source := map[string][]string{
		"encodedby":       {"Source encoder"},
		"encoding":        {"Source encoder version"},
		"EncoderSettings": {"Source parameters"},
		"COMMENT":         {"not an encoder description"},
	}
	tests := []struct {
		name   string
		action AudioCodecAction
		want   map[string][]string
	}{
		{
			name:   "copy source descriptions",
			action: AudioCodecCopy,
			want: map[string][]string{
				"TITLE":           {"Track"},
				"ENCODEDBY":       {"Source encoder"},
				"ENCODING":        {"Source encoder version"},
				"ENCODERSETTINGS": {"Source parameters"},
				"UNRELATED":       {"keep"},
			},
		},
		{
			name:   "omit source descriptions when transcoding",
			action: AudioCodecALAC,
			want:   map[string][]string{"TITLE": {"Track"}, "UNRELATED": {"keep"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ProjectSourceEncoderTags(current, source, test.action)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("ProjectSourceEncoderTags() = %#v, want %#v", got, test.want)
			}
		})
	}
	if current["ENCODEDBY"][0] != "old encoder" || source["encodedby"][0] != "Source encoder" {
		t.Fatal("projection mutated source or current tags")
	}
}

func TestProjectAudioUpgradeTagsDropsMeasurementsOfReplacedAudio(t *testing.T) {
	current := map[string][]string{
		"TITLE":                 {"Track"},
		"REPLAYGAIN_TRACK_GAIN": {"-1.20 dB"},
		"REPLAYGAIN_TRACK_PEAK": {"0.98"},
		"REPLAYGAIN_ALBUM_GAIN": {"-2.00 dB"},
		"REPLAYGAIN_ALBUM_PEAK": {"0.99"},
		"R128_TRACK_GAIN":       {"-1200"},
		"R128_ALBUM_GAIN":       {"-1100"},
		"replaygain_reference":  {"89 dB"},
		"R128_UNRELATED":        {"remove"},
		"UNRELATED":             {"keep"},
	}
	source := map[string][]string{
		"ENCODEDBY":             {"Source encoder"},
		"REPLAYGAIN_TRACK_GAIN": {"source measurement"},
	}
	got := ProjectAudioUpgradeTags(current, source, AudioCodecCopy)
	want := map[string][]string{"TITLE": {"Track"}, "ENCODEDBY": {"Source encoder"}, "UNRELATED": {"keep"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ProjectAudioUpgradeTags() = %#v, want %#v", got, want)
	}
	if len(current["REPLAYGAIN_TRACK_GAIN"]) != 1 || current["REPLAYGAIN_TRACK_GAIN"][0] != "-1.20 dB" {
		t.Fatal("audio upgrade projection mutated current tags")
	}
	if _, kept := ProjectSourceEncoderTags(current, nil, AudioCodecALAC)["REPLAYGAIN_TRACK_GAIN"]; !kept {
		t.Fatal("encoder-only projection changed non-upgrade behavior")
	}
}
