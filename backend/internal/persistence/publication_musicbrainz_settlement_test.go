package persistence

import (
	"maps"
	"testing"

	"github.com/google/uuid"
)

func TestRebaseMusicBrainzPublicationPath(t *testing.T) {
	t.Parallel()

	source := uuid.New()
	for _, tt := range []struct {
		name        string
		target      string
		latest      string
		template    string
		otherSource bool
		wantBefore  string
	}{
		{name: "committed move then revert", target: "B.flac", latest: "A", template: "{TRACK_NAME}", wantBefore: "B"},
		{name: "committed move then newer title", target: "B.flac", latest: "C", template: "{TRACK_NAME}", wantBefore: "B"},
		{name: "tag-only settlement", target: "A.flac", latest: "C", template: "{TRACK_NAME}", wantBefore: "A"},
		{name: "different template", target: "B.flac", latest: "C", template: "{ALBUM_NAME}", wantBefore: "A"},
		{name: "different provider authority", target: "B.flac", latest: "C", template: "{TRACK_NAME}", otherSource: true, wantBefore: "A"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			delta := PublicationMusicBrainzDelta{
				ProviderSourceID: source, Endpoint: "https://musicbrainz.example",
				ConfigurationIdentity: "config", ReleaseKey: "release", TrackKey: "track",
				PathTemplate: tt.template,
				BeforePathTokens: map[string]string{
					"TRACK_NAME": "A", "ALBUM_NAME": "Original",
				},
				AfterPathTokens: map[string]string{
					"TRACK_NAME": tt.latest, "ALBUM_NAME": "New",
				},
			}
			if tt.otherSource {
				delta.ProviderSourceID = uuid.New()
			}
			desired := maps.Clone(delta.AfterPathTokens)
			input := &PublicationProviderTagInput{
				Current: PublicationCurrentWitness{RelativePath: "A.flac"}, ProviderSourceID: source,
				Endpoint: delta.Endpoint, ConfigurationIdentity: delta.ConfigurationIdentity,
				Refresh: &PublicationProviderTagRefresh{
					ReleaseKey: delta.ReleaseKey, TrackKey: delta.TrackKey, PathTemplate: "{TRACK_NAME}",
					TargetRelativePath: tt.target, AfterPathTokens: map[string]string{"TRACK_NAME": "B"},
				},
			}
			rebased := rebaseMusicBrainzPublicationPath(&delta, input)
			want := map[string]string{"TRACK_NAME": tt.wantBefore, "ALBUM_NAME": "Original"}
			if rebased != (tt.wantBefore == "B") || !maps.Equal(want, delta.BeforePathTokens) || !maps.Equal(desired, delta.AfterPathTokens) {
				t.Fatalf("rebased=%v before=%v after=%v; want before=%v after=%v",
					rebased, delta.BeforePathTokens, delta.AfterPathTokens, want, desired)
			}
		})
	}
}
