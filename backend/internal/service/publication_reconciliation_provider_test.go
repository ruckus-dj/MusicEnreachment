package service

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPlanReconciliationProviderPathUsesLiveTokensAndPreservesDrift(t *testing.T) {
	for _, tt := range []struct {
		name, current, live, want string
	}{
		{"canonical title move", "Old.flac", "New", "New.flac"},
		{"stale provider delivery", "Old.flac", "Newer", "Old.flac"},
		{"unrelated path drift", "Different.flac", "New", "Different.flac"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := prepareFirstPublicationRoot(t)
			position, generation := uuid.New(), uuid.New()
			claim := persistence.PublicationNamespaceClaim{ID: uuid.New(), CanonicalKey: "current", RelativePath: tt.current, NodeKind: "file", OwnerPositionID: &position}
			if err := os.WriteFile(filepath.Join(root, tt.current), []byte("current"), 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot := &persistence.LibraryPublicationContext{
				ReleaseID: uuid.New(), PositionID: position,
				Current:           &persistence.LibraryPublicationCurrent{Record: persistence.TrackPublication{Generation: generation, RelativePath: tt.current}},
				NamespaceManifest: []persistence.LibraryPublicationNamespaceNode{{Claim: claim, PositionID: &position, Generation: &generation}},
			}
			artist := uuid.New()
			credits := []librarymetadata.ArtistCredit{{ArtistID: artist.String(), ArtistName: "Artist"}}
			first := &persistence.LibraryFirstPublicationContext{
				TemplateTokens: map[string]string{"TRACK_NAME": "Old"}, NamespaceClaims: []persistence.PublicationNamespaceClaim{claim},
				ReleasePrimaryCredits: credits, PositionPrimaryCredits: credits,
				SelectedReleasePrimaryArtistID: &artist, SelectedPositionPrimaryArtistID: &artist,
			}
			delta := &persistence.PublicationMusicBrainzDelta{BeforePathTokens: map[string]string{"TRACK_NAME": "Old"}, AfterPathTokens: map[string]string{"TRACK_NAME": "New"}}
			got, _, err := planReconciliationProviderPath(context.Background(), first, root, "{TRACK_NAME}.{EXT}", snapshot, delta, map[string]string{"TRACK_NAME": tt.live})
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
		{name: "unsafe value", template: `{TRACK_NAME}.{EXT}`, tokens: map[string]string{"TRACK_NAME": "../bad"}, wantError: true},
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
