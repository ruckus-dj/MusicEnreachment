package settings

import (
	"testing"

	"github.com/google/uuid"
)

func TestMusicBrainzMetadataTTLHours(t *testing.T) {
	for _, tt := range []struct {
		name   string
		raw    string
		exists bool
		want   int
		valid  bool
	}{
		{"default", "", false, 336, true},
		{"minimum", "24", true, 24, true},
		{"maximum", "2562047", true, 2562047, true},
		{"below minimum", "23", true, 0, false},
		{"above maximum", "2562048", true, 0, false},
		{"malformed", "24.5", true, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSettingValue(musicBrainzMetadataTTLHoursSetting, tt.raw, tt.exists)
			if (err == nil) != tt.valid || got != tt.want {
				t.Fatalf("got %d, %v; want %d, valid=%v", got, err, tt.want, tt.valid)
			}
		})
	}
}

func TestRegistryRejectsInvalidTypedValues(t *testing.T) {
	for _, value := range []string{"broken", "", "SOURCE"} {
		if _, err := serializeSetting(publicationSetting, value); err == nil {
			t.Errorf("publication format %q was accepted", value)
		}
	}
	if _, err := outputCaseSetting.parse("not-a-bool"); err == nil {
		t.Fatal("invalid stored filesystem boolean was accepted")
	}
	if _, err := activeFFmpegSetting.parse("not-a-uuid"); err == nil {
		t.Fatal("invalid stored active installation ID was accepted")
	}
	id := uuid.New()
	value, err := serializeSetting(activeFFmpegSetting, id)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := activeFFmpegSetting.parse(value)
	if err != nil || decoded != id {
		t.Fatalf("active ID round trip = %s, %v; want %s", decoded, err, id)
	}
}
