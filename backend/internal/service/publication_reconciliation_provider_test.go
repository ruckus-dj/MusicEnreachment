package service

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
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
			credits := []librarymetadata.ArtistCredit{
				{ArtistID: uuid.NewString(), ArtistName: "One", JoinPhrase: " & "},
				{ArtistID: uuid.NewString(), ArtistName: "Two"},
			}
			first := &persistence.LibraryFirstPublicationContext{
				TemplateTokens: map[string]string{"TRACK_NAME": "Old", "ALBUM_NAME": "Old"}, NamespaceClaims: []persistence.PublicationNamespaceClaim{claim},
				ReleasePrimaryCredits: credits, PositionPrimaryCredits: credits,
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

	// Only the confirmed clear survives. A label accepted after confirmation
	// supersedes its clear, and unrelated CURRENT fields stay out of scope.
	delta.CatalogSwitch = true
	delta.BeforeTags = map[string][]string{"CATALOGNUMBER": {"LOCAL-1"}, "LABEL": {"Local label"}}
	delta.AfterTags = map[string][]string{"CATALOGNUMBER": {}, "LABEL": {}}
	current["CATALOGNUMBER"], current["LABEL"] = delta.BeforeTags["CATALOGNUMBER"], delta.BeforeTags["LABEL"]
	live = publication.EditionTagPatch(current, map[string][]string{"LABEL": {"New label"}})
	patch, desired, err = reconciliationProviderPatch(delta, live, current, nil)
	if err != nil || !reflect.DeepEqual(patch, map[string][]string{"CATALOGNUMBER": {}}) ||
		!reflect.DeepEqual(desired["LABEL"], current["LABEL"]) || !reflect.DeepEqual(desired["GENRE"], current["GENRE"]) {
		t.Fatalf("catalog switch patch = %v, desired = %v, err = %v", patch, desired, err)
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

func TestPlanReviewedLocalPath(t *testing.T) {
	root := prepareFirstPublicationRoot(t)
	position, generation := uuid.MustParse("deadbeef-0000-4000-8000-000000000000"), uuid.New()
	const current = "Old [deadbeef].flac"
	for _, file := range []string{current, "New.flac"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte("owned"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	claim := persistence.PublicationNamespaceClaim{ID: uuid.New(), CanonicalKey: "current", RelativePath: current, NodeKind: "file", OwnerPositionID: &position}
	first := &persistence.LibraryFirstPublicationContext{Library: &persistence.LibraryPublicationContext{
		ReleaseID: uuid.New(), PositionID: position, Current: &persistence.LibraryPublicationCurrent{Record: persistence.TrackPublication{Generation: generation, RelativePath: current}},
		NamespaceManifest: []persistence.LibraryPublicationNamespaceNode{{Claim: claim, PositionID: &position, Generation: &generation}},
	}, NamespaceClaims: []persistence.PublicationNamespaceClaim{claim}}
	info, err := os.Stat(filepath.Join(root, current))
	if err != nil {
		t.Fatal(err)
	}
	size, modified := info.Size(), info.ModTime().UnixMicro()
	first.Library.Current.Ownership.Identity = persistence.PublicationFileIdentity{
		SizeBytes: &size, MTime: &modified, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("owned"))),
	}
	output := persistence.MetadataSourceOutput{Root: root, Collisions: map[string]bool{current: false, "New.flac": false}}
	// A path-only Local decision has no provider delta or tag changes.
	revision := strings.Repeat("a", 64)
	keep := persistence.PublicationPreparedLyrics{Source: "none", KeepCurrent: true, InputDigest: revision}
	capture := &persistence.PublicationAssetPreparation{
		Guard: persistence.PublicationDeliveryGuard{OperationID: uuid.New(), RiverJobID: 1, RiverAttempt: 1},
		Input: persistence.PublicationInputs{ProviderTags: &persistence.PublicationProviderTagInput{
			CheckLyrics: true, Refresh: &persistence.PublicationProviderTagRefresh{MetadataRequestID: uuid.New()},
		}},
	}
	repository := &automaticLyricsRetryRepository{capture: capture}
	fixture := automaticLyricsRetryFixture{
		repository: repository, lookup: &automaticLyricsRetryLookup{}, commands: &automaticLyricsRetryCommands{},
		service: &PublicationAssetPreparer{repository: repository, river: reconcileRiverStub{}},
	}
	if err := fixture.prepareAssets(); err == nil || fixture.lookup.callCount() != 0 {
		t.Fatal("missing guard receipt allowed a fresh lookup")
	}
	warning := keep
	warning.WarningCode = "lyrics_lookup_failed"
	capture.ApprovedLyrics = &warning
	fixture.expectPrepared(t, warning, 0, 0)
	fixture.expectPrepared(t, warning, 0, 0)
	raw, err := json.Marshal([]any{revision, "", map[string]any{}, keep})
	if err != nil {
		t.Fatal(err)
	}
	guard := persistence.MetadataSourceGuard{
		PositionID: position, OutputEpoch: uuid.New(), Generation: generation, RequestID: uuid.New(),
		ProviderID: uuid.New(), EditionID: uuid.New(), ProviderTrackID: uuid.New(),
		Scope: "local_album_review", PlanDigest: fmt.Sprintf("%x", sha256.Sum256(raw)), Lyrics: keep,
	}
	provider := persistence.PublicationProviderTagInput{
		MetadataSource: persistence.PublicationMetadataSource{
			ProviderID: guard.ProviderID, EditionID: guard.EditionID, ProviderTrackID: guard.ProviderTrackID,
		},
		CheckLyrics: true, AuthorityRevision: revision, Current: persistence.PublicationCurrentWitness{Generation: generation},
		Refresh: &persistence.PublicationProviderTagRefresh{MetadataRequestID: guard.RequestID, LocalEditionID: guard.EditionID},
	}
	for _, title := range []string{"Old", "New"} {
		refresh := &persistence.PublicationProviderTagRefresh{TargetRelativePath: title + ".flac", PathTemplate: "{TRACK_NAME}.{EXT}", AfterPathTokens: map[string]string{"TRACK_NAME": title}}
		preview, err := PlanMetadataSourcePath(t.Context(), output, first, refresh)
		if err != nil || reconciliationNamespaceFile(preview) != title+" [deadbeef].flac" {
			t.Fatalf("read-only plan %q: %v, %v", title, preview, err)
		}
		nodes, err := planReviewedLocalPath(t.Context(), first, root, refresh)
		if err != nil || reconciliationNamespaceFile(nodes) != title+" [deadbeef].flac" {
			t.Fatalf("Local path %q: %v, %v", title, nodes, err)
		}
		guard.TargetPath = reconciliationNamespaceFile(preview)
		provider.Refresh.TargetRelativePath = reconciliationNamespaceFile(nodes)
		if !guard.Matches(guard.OutputEpoch, position, &provider, nil) {
			t.Fatal("worker lost the reviewed destination")
		}
	}

	if !output.Collisions["New.flac"] || output.Collisions[current] {
		t.Fatalf("unexpected suffix dependencies: %v", output.Collisions)
	}
	late := &persistence.PublicationProviderTagRefresh{TargetRelativePath: "New.flac", PathTemplate: "{TRACK_NAME}.{EXT}"}
	if err := os.WriteFile(filepath.Join(root, "New [deadbeef].flac"), []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	replanned, err := PlanMetadataSourcePath(t.Context(), output, first, late)
	if err != nil || reconciliationNamespaceFile(replanned) != "New [deadbeef0000].flac" {
		t.Fatalf("late collision: %v, %v", replanned, err)
	}
	provider.Refresh.TargetRelativePath = reconciliationNamespaceFile(replanned)
	if guard.Matches(guard.OutputEpoch, position, &provider, nil) {
		t.Fatal("late suffix inherited approval")
	}
	late.TargetRelativePath = "New.flac/leaf.flac"
	if _, err := PlanMetadataSourcePath(t.Context(), output, first, late); err == nil {
		t.Fatal("regular file accepted as an intermediate directory")
	}
	late.TargetRelativePath = "missing/nested/" + strings.Repeat("x", 256) + ".flac"
	if _, err := PlanMetadataSourcePath(t.Context(), output, first, late); err == nil {
		t.Fatal("oversized component accepted beneath a missing parent")
	}
	compare := readOnlyNamespaceComparator(func(relative string) (sourcefs.OutputDirectory, error) {
		if relative == "existing" {
			return nil, os.ErrPermission
		}
		return nil, os.ErrNotExist
	})
	if _, err := compare(t.Context(), "existing/missing/nested", "leaf", "leaf"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("nearest ancestor failure lost: %v", err)
	}
	late.TargetRelativePath = "missing/leaf.flac"
	if _, err := PlanMetadataSourcePath(t.Context(), output, first, late); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "missing")); !os.IsNotExist(err) {
		t.Fatal("read-only planning created a parent")
	}

	// The pinned directory may have a different native spelling from the rendered one.
	if err := os.Mkdir(filepath.Join(root, "Pinned"), 0700); err != nil {
		t.Fatal(err)
	}
	scope := "album-scope"
	parent := persistence.PublicationNamespaceClaim{CanonicalKey: "parent", RelativePath: "Pinned", NodeKind: "directory", DirectoryScopeKey: &scope}
	claim.CanonicalKey = "parent/current"
	claim.RelativePath = "Pinned/" + current
	if err := os.WriteFile(filepath.Join(root, claim.RelativePath), []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	candidates := []publication.NamespaceCandidate{
		{RelativePath: "Rendered", NodeKind: "directory", DirectoryScope: scope, PositionID: position},
		{RelativePath: "Rendered/Old.flac", NodeKind: "file", PositionID: position},
	}
	nodes, err := planPublicationNamespaceWithCurrentExemption(t.Context(), root, position, candidates, []persistence.PublicationNamespaceClaim{parent, claim}, false, true, claim.RelativePath, &claim.ID, nil)
	if err != nil || reconciliationNamespaceFile(nodes) != claim.RelativePath {
		t.Fatalf("resolved parent: %v, %v", nodes, err)
	}
}
