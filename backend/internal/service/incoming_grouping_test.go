package service

import (
	"crypto/sha256"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestGroupIncomingFilesMBIDDoesNotCrossFolders(t *testing.T) {
	first := incomingTestFile("00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000021", "one/track.flac", map[string][]string{"MUSICBRAINZ_ALBUMID": {" 123E4567-E89B-12D3-A456-426614174000 "}, "ALBUM": {"Record"}, "ARTIST": {"Artist"}})
	second := incomingTestFile("00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000012", "00000000-0000-4000-8000-000000000022", "other/track.flac", map[string][]string{"MUSICBRAINZ_ALBUMID": {"123e4567-e89b-12d3-a456-426614174000"}, "ALBUM": {"Record"}, "ARTIST": {"Artist"}})
	groups, err := GroupIncomingFiles([]IncomingFile{first, second})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || len(groups[0].Members) != 1 || len(groups[1].Members) != 1 {
		t.Fatalf("identical MBIDs must not merge folders, got %#v", groups)
	}
	reversed, err := GroupIncomingFiles([]IncomingFile{second, first})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(groups, reversed) {
		t.Fatalf("input permutation changed identity/revision: %#v %#v", groups, reversed)
	}
}

func TestGroupIncomingFilesFolderBoundaries(t *testing.T) {
	first := incomingTestFile("00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000021", "album/a.flac", map[string][]string{"MUSICBRAINZ_ALBUMID": {"123e4567-e89b-12d3-a456-426614174000"}})
	for _, tc := range []struct {
		name, root, path string
	}{
		{"sibling", "00000000-0000-4000-8000-000000000021", "other/b.flac"},
		{"nested", "00000000-0000-4000-8000-000000000021", "album/CD2/b.flac"},
		{"other_root_same_path", "00000000-0000-4000-8000-000000000022", "album/b.flac"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second := incomingTestFile("00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000012", tc.root, tc.path, first.Tags)
			groups, err := GroupIncomingFiles([]IncomingFile{first, second})
			if err != nil || len(groups) != 2 {
				t.Fatalf("different root/direct parent must stay separate: groups=%+v err=%v", groups, err)
			}
		})
	}
}

func TestReplayIncomingGroupingActionsUsesCurrentPartition(t *testing.T) {
	firstID, secondID := uuid.New(), uuid.New()
	firstMember, secondMember := domain.MediaMember(domain.MediaVariantID{1}), domain.MediaMember(domain.MediaVariantID{2})
	groups := []IncomingGroup{
		{ID: firstID, Revision: "one", Members: []domain.IncomingMemberID{firstMember}},
		{ID: secondID, Revision: "two", Members: []domain.IncomingMemberID{secondMember}},
	}
	base, err := IncomingGroupsRevision(groups)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := ReplayIncomingGroupingActions(groups, base, []IncomingGroupingAction{{Kind: "merge", GroupIDs: []uuid.UUID{firstID, secondID}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(draft.Groups) != 1 || len(draft.Groups[0].Members) != 2 {
		t.Fatalf("merge actions were not replayed against current groups: %#v", draft.Groups)
	}
	if _, err := ReplayIncomingGroupingActions(groups, "stale", nil); err == nil {
		t.Fatal("expected stale base revision to be rejected")
	}
	if _, err := ReplayIncomingGroupingActions(groups, base, []IncomingGroupingAction{{Kind: "move", MemberIDs: []domain.IncomingMemberID{domain.ProvisionalMember(uuid.New())}, TargetGroupID: firstID}}); err == nil {
		t.Fatal("expected nonexistent member reference to be rejected")
	}
}

func TestGroupIncomingFilesEditionFieldsAndDiscNumber(t *testing.T) {
	baseTags := map[string][]string{"ALBUM": {"Album"}, "ALBUMARTIST": {"Artist"}, "ALBUMDATE": {"2001"}, "CATALOGNUMBER": {"cat"}, "RELEASECOUNTRY": {"US"}, "DISCNUMBER": {"1"}}
	a := incomingTestFile("00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000021", "a.flac", baseTags)
	b := incomingTestFile("00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000012", "00000000-0000-4000-8000-000000000021", "b.flac", map[string][]string{"ALBUM": {"Album"}, "ALBUMARTIST": {"Artist"}, "DATE": {"2001"}, "CATALOG": {"cat"}, "RELEASECOUNTRY": {"US"}, "DISCNUMBER": {"2"}})
	groups, err := GroupIncomingFiles([]IncomingFile{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Fatalf("aliases and disc number should not split group: %#v", groups)
	}
	for index, change := range []map[string][]string{{"DATE": {"2002"}}, {"CATALOGNUMBER": {"other"}}, {"RELEASECOUNTRY": {"GB"}}} {
		changedTags := map[string][]string{"ALBUM": {"Album"}, "ALBUMARTIST": {"Artist"}, "DATE": {"2001"}, "CATALOGNUMBER": {"cat"}, "RELEASECOUNTRY": {"US"}}
		for key, value := range change {
			changedTags[key] = value
		}
		changed := b
		changed.Tags = changedTags
		split, err := GroupIncomingFiles([]IncomingFile{a, changed})
		if err != nil {
			t.Fatal(err)
		}
		if len(split) != 2 {
			t.Errorf("edition field case %d should split, got %#v", index, split)
		}
	}

	const releaseMBID = "123e4567-e89b-12d3-a456-426614174000"
	a.Tags = map[string][]string{
		"ALBUM": {"Sampler"}, "ARTIST": {"Same Artist"}, "ALBUMARTIST": {"First Credit"}, "TRACKNUMBER": {"1"},
		"DISC": {"1"}, "COMPILATION": {"1"}, "DATE": {"2001"}, "CATALOG": {"first"}, "RELEASECOUNTRY": {"US"},
	}
	b.Tags = map[string][]string{
		"ALBUM": {" sampler "}, "ARTIST": {"Same Artist"}, "ALBUMARTIST": {"Second Credit"}, "TRACKNUMBER": {"2"},
		"DISC": {"1"}, "TCMP": {"0"}, "DATE": {"2002"}, "CATALOG": {"second"}, "RELEASECOUNTRY": {"GB"},
	}
	assertAlbumSequence := func(scenario string) {
		t.Helper()
		groups, err := GroupIncomingFiles([]IncomingFile{a, b})
		if err != nil || len(groups) != 1 || len(groups[0].Members) != 2 {
			t.Fatalf("%s: split album sequence: groups=%v err=%v", scenario, groups, err)
		}
	}
	assertAlbumSequence("ignores artists, flags, and other edition fields")
	delete(b.Tags, "ARTIST")
	a.Tags["RELEASEMBID"] = []string{releaseMBID}
	assertAlbumSequence("one known release MBID")
	b.Tags["RELEASEMBID"] = []string{"not-an-id"}
	assertAlbumSequence("malformed MBID is only a diagnostic")
	groups, err = GroupIncomingFiles([]IncomingFile{a, b})
	wantDiagnostics := []IncomingGroupingDiagnostic{{
		VariantID: domain.MediaMember(b.VariantID), Code: "invalid_release_mbid", Values: []string{"not-an-id"},
	}}
	if err != nil || len(groups) != 1 || !reflect.DeepEqual(groups[0].Diagnostics, wantDiagnostics) {
		t.Fatalf("grouping override lost MBID diagnostics: groups=%v err=%v", groups, err)
	}
	delete(b.Tags, "RELEASEMBID")

	for _, scenario := range []struct {
		name, field string
		values      []string
	}{
		{"disc boundary", "DISC", []string{"2"}},
		{"track gap", "TRACKNUMBER", []string{"3"}},
		{"missing track number", "TRACKNUMBER", nil},
		{"duplicate track number", "TRACKNUMBER", []string{"1"}},
		{"missing ALBUM", "ALBUM", nil},
		{"ambiguous ALBUM", "ALBUM", []string{"Sampler", "Other"}},
		{"conflicting release MBID", "RELEASEMBID", []string{"123e4567-e89b-12d3-a456-426614174001"}},
	} {
		original := b.Tags[scenario.field]
		b.Tags[scenario.field] = scenario.values
		files := []IncomingFile{a, b}
		expected, err := groupIncomingFilesByEdition(files, nil)
		if err != nil {
			t.Fatal(err)
		}
		groups, err := GroupIncomingFiles(files)
		if err != nil || !reflect.DeepEqual(groups, expected) {
			t.Errorf("%s: groups=%v, want ordinary grouping %v; err=%v", scenario.name, groups, expected, err)
		}
		b.Tags[scenario.field] = original
	}
	extra := incomingTestFile(
		"00000000-0000-4000-8000-000000000003",
		"00000000-0000-4000-8000-000000000013",
		a.Locations[0].RootID.String(),
		"extra.flac",
		map[string][]string{"ALBUM": {"Other"}, "TRACK": {"3"}, "DISC": {"1"}},
	)
	groups, err = GroupIncomingFiles([]IncomingFile{a, b, extra})
	if err != nil || len(groups) != 3 {
		t.Fatalf("regrouped a subset of a mixed folder/disc: groups=%v err=%v", groups, err)
	}
	a.Locations[0].RelativePath = "mix/01 - Wind.flac"
	b.Locations[0].RelativePath = "mix/02. Moon.flac"
	delete(b.Tags, "TRACKNUMBER")
	groups, err = GroupIncomingFiles([]IncomingFile{a, b})
	if err != nil || len(groups) != 2 {
		t.Fatal("filename filled a gap in partial track tags")
	}
	delete(a.Tags, "TRACKNUMBER")
	assertAlbumSequence("only filename numbers")
	assessments, err := AssessIncomingAlbumSequences([]IncomingFile{b, a})
	if err != nil || len(assessments) != 1 {
		t.Fatalf("assessments=%v err=%v", assessments, err)
	}
	expectedMembers := []domain.IncomingMemberID{domain.MediaMember(a.VariantID), domain.MediaMember(b.VariantID)}
	if expectedMembers[0].String() > expectedMembers[1].String() {
		expectedMembers[0], expectedMembers[1] = expectedMembers[1], expectedMembers[0]
	}
	wantAssessment := IncomingAlbumSequenceAssessment{
		RootID: a.Locations[0].RootID, Folder: "mix", Disc: 1, Album: "sampler", ReleaseMBID: releaseMBID,
		Members: expectedMembers, Outcome: IncomingAlbumSequenceStrongCandidate,
		Reason: "continuous_track_sequence",
	}
	if !reflect.DeepEqual(assessments[0], wantAssessment) {
		t.Fatalf("assessment=%+v, want %+v", assessments[0], wantAssessment)
	}
	for _, name := range []string{"01. Moon.flac", "03. Moon.flac", "02Moon.flac", "Moon 02.flac"} {
		b.Locations[0].RelativePath = "mix/" + name
		groups, err = GroupIncomingFiles([]IncomingFile{a, b})
		if err != nil || len(groups) != 2 {
			t.Errorf("unexpected filename sequence for %q: groups=%v err=%v", name, groups, err)
		}
	}
}

func TestGroupIncomingFilesFallbackAndMultiValueNormalization(t *testing.T) {
	root := uuid.MustParse("00000000-0000-4000-8000-000000000021")
	a := incomingTestFile("00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000011", root.String(), "a/song.flac", map[string][]string{"ALBUM": {"Café;Live / Set"}, "ARTIST": {"First", "Second", "First"}, "DATE": {"2000"}})
	b := incomingTestFile("00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000012", "00000000-0000-4000-8000-000000000022", "b/song.flac", map[string][]string{"ALBUM": {"Cafe\u0301;Live / Set"}, "ARTIST": {"First", "Second"}, "DATE": {"2000"}})
	groups, err := GroupIncomingFiles([]IncomingFile{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 {
		t.Fatalf("normalized full arrays must not group across roots, got %#v", groups)
	}
	if !reflect.DeepEqual(incomingFields(a.Tags).Artist, []string{"first", "second"}) {
		t.Fatalf("artist order/dedup not retained: %#v", incomingFields(a.Tags).Artist)
	}
	if normalizeIncomingTag("  X/Y;Z  ") != "x/y;z" {
		t.Fatal("separator was split or trimmed incorrectly")
	}
	if got := incomingFields(map[string][]string{"ALBUM": {"", "  "}, "ALBUMARTIST": {"  "}, "ARTIST": {" Artist "}}); got.Album != nil || got.Artist[0] != "artist" {
		t.Fatalf("empty exclusion or full artist fallback failed: %#v", got)
	}
	blankAlbumArtist := incomingFields(map[string][]string{"ALBUMARTIST": {"", "  "}, "ARTIST": {"Fallback Artist"}})
	if !reflect.DeepEqual(blankAlbumArtist.Artist, []string{"fallback artist"}) {
		t.Fatalf("blank album artist did not fall back to artist: %#v", blankAlbumArtist.Artist)
	}
	insufficientA := incomingTestFile("00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000013", root.String(), "one/song.flac", map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist"}})
	insufficientB := incomingTestFile("00000000-0000-4000-8000-000000000004", "00000000-0000-4000-8000-000000000014", root.String(), "two/song.flac", map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist"}})
	fallback, err := GroupIncomingFiles([]IncomingFile{insufficientA, insufficientB})
	if err != nil {
		t.Fatal(err)
	}
	if len(fallback) != 2 {
		t.Fatalf("insufficient keys in different folders merged: %#v", fallback)
	}
	blankDateCatalogA := incomingTestFile("00000000-0000-4000-8000-000000000005", "00000000-0000-4000-8000-000000000015", root.String(), "three/song.flac", map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist"}, "DATE": {"", "  "}, "CATALOG": {" "}})
	blankDateCatalogB := incomingTestFile("00000000-0000-4000-8000-000000000006", "00000000-0000-4000-8000-000000000016", root.String(), "four/song.flac", map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist"}, "DATE": {" "}, "CATALOG": {"", "  "}})
	fallback, err = GroupIncomingFiles([]IncomingFile{blankDateCatalogA, blankDateCatalogB})
	if err != nil {
		t.Fatal(err)
	}
	if len(fallback) != 2 {
		t.Fatalf("blank date/catalog values merged files from different folders: %#v", fallback)
	}
}

// TestGroupIncomingFilesFolderFallbackKeepsEditionFields locks the fallback
// contract: folder boundaries do not override same-folder conflicts. Files must
// still agree on every captured edition field; conflicting filled values and a
// missing value versus a filled one stay in separate groups, while genuinely
// absent edition tags and cross-folder insufficiency keep their prior behavior.
func TestGroupIncomingFilesFolderFallbackKeepsEditionFields(t *testing.T) {
	const (
		root      = "00000000-0000-4000-8000-000000000021"
		variantA  = "00000000-0000-4000-8000-000000000001"
		analysisA = "00000000-0000-4000-8000-000000000011"
		variantB  = "00000000-0000-4000-8000-000000000002"
		analysisB = "00000000-0000-4000-8000-000000000012"
	)
	sameFolder := func(tagsA, tagsB map[string][]string) []IncomingFile {
		return []IncomingFile{
			incomingTestFile(variantA, analysisA, root, "album/a.flac", tagsA),
			incomingTestFile(variantB, analysisB, root, "album/b.flac", tagsB),
		}
	}
	conflicts := []struct {
		name         string
		first, other map[string][]string
	}{
		{"album", map[string][]string{"ALBUM": {"Album A"}, "ARTIST": {"Artist"}}, map[string][]string{"ALBUM": {"Album B"}, "ARTIST": {"Artist"}}},
		{"artist", map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist A"}}, map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist B"}}},
		{"country", map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist"}, "RELEASECOUNTRY": {"US"}}, map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist"}, "RELEASECOUNTRY": {"GB"}}},
		{"date", map[string][]string{"ARTIST": {"Artist"}, "DATE": {"2001"}}, map[string][]string{"ARTIST": {"Artist"}, "DATE": {"2002"}}},
		{"catalog", map[string][]string{"ARTIST": {"Artist"}, "CATALOGNUMBER": {"cat-a"}}, map[string][]string{"ARTIST": {"Artist"}, "CATALOGNUMBER": {"cat-b"}}},
	}
	for _, conflict := range conflicts {
		t.Run("conflict_"+conflict.name, func(t *testing.T) {
			groups, err := GroupIncomingFiles(sameFolder(conflict.first, conflict.other))
			if err != nil {
				t.Fatal(err)
			}
			if len(groups) != 2 {
				t.Fatalf("same-folder %s conflict merged into one folder group: %#v", conflict.name, groups)
			}
		})
	}
	missing := []struct {
		name string
		tags map[string][]string
	}{
		{"album", map[string][]string{"ALBUM": {"Album"}}},
		{"artist", map[string][]string{"ARTIST": {"Artist"}}},
		{"country", map[string][]string{"RELEASECOUNTRY": {"US"}}},
		{"date", map[string][]string{"DATE": {"2001"}}},
		{"catalog", map[string][]string{"CATALOGNUMBER": {"cat"}}},
	}
	for _, field := range missing {
		t.Run("missing_"+field.name, func(t *testing.T) {
			groups, err := GroupIncomingFiles(sameFolder(field.tags, map[string][]string{"TITLE": {"Track"}}))
			if err != nil {
				t.Fatal(err)
			}
			if len(groups) != 2 {
				t.Fatalf("missing %s was treated as matching a filled value: %#v", field.name, groups)
			}
		})
	}
	t.Run("absent_edition_tags_group_by_folder", func(t *testing.T) {
		groups, err := GroupIncomingFiles(sameFolder(nil, map[string][]string{"TITLE": {"Track"}}))
		if err != nil {
			t.Fatal(err)
		}
		if len(groups) != 1 || len(groups[0].Members) != 2 {
			t.Fatalf("genuinely absent edition tags should group by folder: %#v", groups)
		}
	})
	t.Run("cross_folder_insufficient_stays_separate", func(t *testing.T) {
		tags := map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Artist"}}
		groups, err := GroupIncomingFiles([]IncomingFile{
			incomingTestFile(variantA, analysisA, root, "one/song.flac", tags),
			incomingTestFile(variantB, analysisB, root, "two/song.flac", tags),
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(groups) != 2 {
			t.Fatalf("insufficient same-tag keys in different folders merged: %#v", groups)
		}
	})
}

func TestGroupIncomingFilesRejectsInvalidRelativePaths(t *testing.T) {
	for _, relativePath := range []string{"", "/absolute/song.flac", "../outside/song.flac", "folder/../../outside/song.flac"} {
		t.Run(relativePath, func(t *testing.T) {
			file := incomingTestFile("00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000021", relativePath, nil)
			if _, err := GroupIncomingFiles([]IncomingFile{file}); err == nil {
				t.Fatalf("invalid relative path %q accepted", relativePath)
			}
		})
	}
}

func TestGroupIncomingFilesLocationsDeduplicateAndMBIDDiagnostics(t *testing.T) {
	file := incomingTestFile("00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000021", "dir/song.flac", map[string][]string{"MUSICBRAINZ_ALBUMID": {"bad", "123e4567-e89b-12d3-a456-426614174000", "123E4567-E89B-12D3-A456-426614174000", "also-bad"}})
	file.Locations = append(file.Locations, file.Locations[0])
	groups, err := GroupIncomingFiles([]IncomingFile{file})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || len(groups[0].Members) != 1 || len(groups[0].Diagnostics) != 1 || groups[0].Diagnostics[0].Code != "invalid_release_mbid" {
		t.Fatalf("duplicate path or invalid ID handling failed: %#v", groups)
	}
	file.Tags["MUSICBRAINZ_ALBUMID"] = []string{"123e4567-e89b-12d3-a456-426614174000", "123e4567-e89b-12d3-a456-426614174001"}
	groups, err = GroupIncomingFiles([]IncomingFile{file})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Diagnostics[0].Code != "multiple_release_mbids" {
		t.Fatalf("multiple IDs were not isolated unresolved: %#v", groups)
	}

	// Without track numbers only ordinary edition keys can join these files.
	peer := incomingTestFile("peer", uuid.NewString(), file.Locations[0].RootID.String(), "dir/peer.flac", nil)
	for _, valid := range [][]string{nil, {"123e4567-e89b-12d3-a456-426614174000"}} {
		peer.Tags = map[string][]string{"ALBUM": {"Day"}}
		if valid != nil {
			peer.Tags["RELEASEMBID"] = valid
		}
		file.Tags = map[string][]string{"ALBUM": {"Day"}, "MUSICBRAINZ_RELEASEMBID": append([]string{uuid.Nil.String()}, valid...)}
		groups, err = GroupIncomingFiles([]IncomingFile{file, peer})
		want := []IncomingGroupingDiagnostic{{VariantID: domain.MediaMember(file.VariantID), Code: "invalid_release_mbid", Values: []string{uuid.Nil.String()}}}
		if err != nil || len(groups) != 1 || len(groups[0].Members) != 2 || !reflect.DeepEqual(groups[0].Diagnostics, want) ||
			!reflect.DeepEqual(matchingMBIDDiagnostics(file.VariantID, catalog.SourceFields(file.Tags)), want) {
			t.Fatalf("zero UUID became release evidence: %+v, %v", groups, err)
		}
	}
}

func TestIncomingGroupDraftOperationsArePureAndValidateReferences(t *testing.T) {
	a, b, c := domain.ProvisionalMember(uuid.New()), domain.ProvisionalMember(uuid.New()), domain.ProvisionalMember(uuid.New())
	groups := []IncomingGroup{{ID: uuid.New(), Revision: "r1", Members: []domain.IncomingMemberID{a, b}, Diagnostics: []IncomingGroupingDiagnostic{{VariantID: a, Code: "diag-a", Values: []string{"a"}}, {VariantID: b, Code: "diag-b", Values: []string{"b"}}}}, {ID: uuid.New(), Revision: "r2", Members: []domain.IncomingMemberID{c}, Diagnostics: []IncomingGroupingDiagnostic{{VariantID: c, Code: "diag-c", Values: []string{"c"}}}}}
	original := cloneIncomingGroups(groups)
	base, err := IncomingGroupsRevision(groups)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := DraftIncomingMerge(groups, base, groups[0].ID, groups[1].ID)
	if err != nil || len(merged.Groups) != 1 || len(merged.Groups[0].Members) != 3 {
		t.Fatalf("merge failed: %#v %v", merged, err)
	}
	split, err := DraftIncomingSplit(groups, base, groups[0].ID, []domain.IncomingMemberID{a})
	if err != nil || len(split.Groups) != 3 {
		t.Fatalf("split failed: %#v %v", split, err)
	}
	moved, err := DraftIncomingMove(groups, base, []domain.IncomingMemberID{c}, groups[0].ID)
	if err != nil || len(moved.Groups) != 1 || len(moved.Groups[0].Members) != 3 {
		t.Fatalf("move failed: %#v %v", moved, err)
	}
	if !reflect.DeepEqual(groups, original) {
		t.Fatal("draft helper mutated originals")
	}
	assertIncomingDraftDiagnosticMembers(t, merged.Groups, map[domain.IncomingMemberID]bool{a: true, b: true, c: true})
	assertIncomingDraftDiagnosticMembers(t, split.Groups, map[domain.IncomingMemberID]bool{a: true, b: true, c: true})
	assertIncomingDraftDiagnosticMembers(t, moved.Groups, map[domain.IncomingMemberID]bool{a: true, b: true, c: true})
	if _, err := DraftIncomingMerge(groups, base, uuid.New(), groups[1].ID); err == nil {
		t.Fatal("unknown group reference accepted")
	}
	if _, err := DraftIncomingSplit(groups, base, groups[0].ID, []domain.IncomingMemberID{domain.ProvisionalMember(uuid.New())}); err == nil {
		t.Fatal("unknown split member accepted")
	}
	if _, err := DraftIncomingMove(groups, base, []domain.IncomingMemberID{domain.ProvisionalMember(uuid.New())}, groups[0].ID); err == nil {
		t.Fatal("unknown move member accepted")
	}
	if _, err := DraftIncomingMerge(groups, "stale", groups[0].ID, groups[1].ID); err == nil {
		t.Fatal("stale base revision accepted")
	}
}

func TestDraftIncomingMoveReassignsDiagnosticsAndChangesAggregateRevision(t *testing.T) {
	a, b, c, d := domain.ProvisionalMember(uuid.New()), domain.ProvisionalMember(uuid.New()), domain.ProvisionalMember(uuid.New()), domain.ProvisionalMember(uuid.New())
	groups := []IncomingGroup{
		{ID: uuid.New(), Revision: "source-revision", Members: []domain.IncomingMemberID{a, b}, Diagnostics: []IncomingGroupingDiagnostic{{VariantID: a, Code: "source-a"}, {VariantID: b, Code: "source-b"}}},
		{ID: uuid.New(), Revision: "target-revision", Members: []domain.IncomingMemberID{c, d}, Diagnostics: []IncomingGroupingDiagnostic{{VariantID: c, Code: "target-c"}, {VariantID: d, Code: "target-d"}}},
	}
	original := cloneIncomingGroups(groups)
	baseRevision, err := IncomingGroupsRevision(groups)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := DraftIncomingMove(groups, baseRevision, []domain.IncomingMemberID{a}, groups[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if draft.BaseRevision != baseRevision {
		t.Fatalf("move changed base revision: got %q want %q", draft.BaseRevision, baseRevision)
	}
	if len(draft.Groups) != 2 {
		t.Fatalf("move should keep both non-empty groups: %#v", draft.Groups)
	}
	assertIncomingDraftDiagnosticMembers(t, draft.Groups, map[domain.IncomingMemberID]bool{a: true, b: true, c: true, d: true})
	for _, group := range draft.Groups {
		for _, diagnostic := range group.Diagnostics {
			contains := false
			for _, member := range group.Members {
				contains = contains || member == diagnostic.VariantID
			}
			if !contains {
				t.Errorf("group %s retained stale diagnostic for %s", group.ID, diagnostic.VariantID)
			}
		}
	}
	newRevision, err := IncomingGroupsRevision(draft.Groups)
	if err != nil {
		t.Fatal(err)
	}
	if newRevision == baseRevision {
		t.Fatal("moving membership did not change aggregate revision")
	}
	if !reflect.DeepEqual(groups, original) {
		t.Fatal("move mutated original groups")
	}
}

func assertIncomingDraftDiagnosticMembers(t *testing.T, groups []IncomingGroup, expected map[domain.IncomingMemberID]bool) {
	t.Helper()
	seen := make(map[domain.IncomingMemberID]bool)
	for _, group := range groups {
		members := make(map[domain.IncomingMemberID]bool, len(group.Members))
		for _, member := range group.Members {
			members[member] = true
		}
		for _, diagnostic := range group.Diagnostics {
			if !members[diagnostic.VariantID] {
				t.Errorf("group %s has diagnostic for non-member %s", group.ID, diagnostic.VariantID)
			}
			seen[diagnostic.VariantID] = true
		}
	}
	for variant := range expected {
		if !seen[variant] {
			t.Errorf("diagnostic for variant %s was lost", variant)
		}
	}
}

func incomingTestFile(variant, analysis, root, relative string, tags map[string][]string) IncomingFile {
	return IncomingFile{VariantID: sha256.Sum256([]byte(variant)), CaptureAnalysisID: uuid.MustParse(analysis), Locations: []IncomingLocation{{RootID: uuid.MustParse(root), RelativePath: relative, SizeBytes: 10, Mtime: "mtime"}}, Tags: tags}
}
