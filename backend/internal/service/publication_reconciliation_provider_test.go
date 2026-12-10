package service

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPlanReconciliationProviderPathUsesLiveTokensAndPreservesDrift(t *testing.T) {
	for _, tt := range []struct {
		name, current, live, want, template string
		needsOutput                         bool
		beforeCollision                     bool
	}{
		{name: "canonical title move", current: "Old.flac", live: "New", want: "New.flac", needsOutput: true},
		{name: "stale provider delivery", current: "Old.flac", live: "Newer", want: "Old.flac"},
		{name: "unrelated path drift", current: "Different.flac", live: "New", want: "Different.flac", needsOutput: true},
		{
			name: "changed token unused by path template", current: "Old [deadbeef].flac", live: "New",
			want: "Old [deadbeef].flac", template: "{ALBUM_NAME}.{EXT}",
		},
		{
			name: "different candidates check collisions against suffixed current", current: "Old [deadbeef].flac",
			live: "New", needsOutput: true, beforeCollision: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "no output root")
			position, generation := uuid.MustParse("deadbeef-0000-4000-8000-000000000000"), uuid.New()
			claim := persistence.PublicationNamespaceClaim{ID: uuid.New(), CanonicalKey: "current", RelativePath: tt.current, NodeKind: "file", OwnerPositionID: &position}
			if tt.needsOutput {
				root = prepareFirstPublicationRoot(t)
				if err := os.WriteFile(filepath.Join(root, tt.current), []byte("current"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.beforeCollision {
				if err := os.WriteFile(filepath.Join(root, "Old.flac"), []byte("occupied"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := &persistence.LibraryPublicationContext{
				ReleaseID: uuid.New(), PositionID: position,
				Current:           &persistence.LibraryPublicationCurrent{Record: persistence.TrackPublication{Generation: generation, RelativePath: tt.current}},
				NamespaceManifest: []persistence.LibraryPublicationNamespaceNode{{Claim: claim, PositionID: &position, Generation: &generation}},
			}
			artist := uuid.New()
			credits := []librarymetadata.ArtistCredit{{ArtistID: artist.String(), ArtistName: "Artist"}}
			first := &persistence.LibraryFirstPublicationContext{
				TemplateTokens: map[string]string{"TRACK_NAME": "Old", "ALBUM_NAME": "Old"}, NamespaceClaims: []persistence.PublicationNamespaceClaim{claim},
				ReleasePrimaryCredits: credits, PositionPrimaryCredits: credits,
				SelectedReleasePrimaryArtistID: &artist, SelectedPositionPrimaryArtistID: &artist,
			}
			delta := &persistence.PublicationMusicBrainzDelta{BeforePathTokens: map[string]string{"TRACK_NAME": "Old"}, AfterPathTokens: map[string]string{"TRACK_NAME": "New"}}
			template := tt.template
			if template == "" {
				template = "{TRACK_NAME}.{EXT}"
			}
			got, _, err := planReconciliationProviderPath(
				t.Context(), first, root, template, snapshot, delta, map[string]string{"TRACK_NAME": tt.live},
			)
			if tt.beforeCollision {
				if err == nil || !strings.Contains(err.Error(), `requested target "Old.flac" is occupied`) {
					t.Fatalf("path = %q, error = %v; want predecessor collision", got, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("path = %q, error = %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestReconciliationProviderPatchUsesOnlyCausalLiveValues(t *testing.T) {
	delta := &persistence.PublicationMusicBrainzDelta{
		BeforeTags: map[string][]string{
			"TITLE": {"old"}, "ALBUM": {"same"}, "ARTIST": {"old artist"},
			"DATE": {"old date"}, "GENRE": {"old genre"},
		},
		AfterTags: map[string][]string{
			"TITLE": {"new"}, "ALBUM": {"same"}, "ARTIST": {"new artist"},
			"DATE": {"new date"},
		},
	}
	current := map[string][]string{"TITLE": {"current"}, "ARTIST": {"manual"}, "GENRE": {"keep"}}
	live := map[string][]string{
		"TITLE": {"new"}, "ALBUM": {"same"}, "ARTIST": {"new artist"},
		"DATE": {"newer date"}, "COMMENT": {"unrelated"},
	}
	patch, desired, err := reconciliationProviderPatch(delta, live, current, []string{"ARTIST"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(patch, map[string][]string{"TITLE": {"new"}}) {
		t.Fatalf("unexpected patch: %#v", patch)
	}
	if !reflect.DeepEqual(desired, map[string][]string{"TITLE": {"new"}, "ARTIST": {"manual"}, "GENRE": {"keep"}}) {
		t.Fatalf("unexpected desired tags: %#v", desired)
	}
	patch["TITLE"][0] = "changed"
	if live["TITLE"][0] != "new" {
		t.Fatal("patch aliases live authority")
	}
}

func TestRenderReconciliationPath(t *testing.T) {
	tests := []struct {
		name      string
		template  string
		tokens    map[string]string
		want      []string
		wantError bool
	}{
		{name: "same extension and numeric formatting", template: `{ALBUM_NAME}/{TRACK_NUMBER:02} - {TRACK_NAME}.{EXT}`,
			tokens: map[string]string{"ALBUM_NAME": "Album", "TRACK_NUMBER": "2", "TRACK_NAME": "Song"},
			want:   []string{"Album", "02 - Song.flac"}},
		{name: "fallback", template: `{ALBUM_YEAR | "Unknown"}/{TRACK_NAME}.{EXT}`,
			tokens: map[string]string{"TRACK_NAME": "Song"}, want: []string{"Unknown", "Song.flac"}},
		{name: "unsafe value stays in one component", template: `{TRACK_NAME}.{EXT}`,
			tokens: map[string]string{"TRACK_NAME": "../bad"}, want: []string{".. - bad.flac"}},
		{name: "invalid number", template: `{TRACK_NUMBER:02}.{EXT}`,
			tokens: map[string]string{"TRACK_NUMBER": "bad"}, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := publication.RenderPathFromTokens(tt.template, "flac", tt.tokens)
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("path = %#v, want %#v", got, tt.want)
			}
		})
	}
}
