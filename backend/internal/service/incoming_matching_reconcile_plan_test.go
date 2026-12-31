package service

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/tagencoding"
)

func TestPlanIncomingMatchingReconcileUsesCompleteArtistValuesDeterministically(t *testing.T) {
	groupID, memberID := uuid.New(), domain.MediaVariantID{2}
	capture := selectedReconcileCapture(`{"ARTIST":["ignored"],"ALBUMARTIST":["Björk / Guðmundsdóttir; Co.","Second Artist"]}`)
	capture.VariantID = &memberID
	snapshot := persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{{
		Group:          persistence.IncomingGroupingGroup{ID: groupID, Revision: "revision-1", Members: domain.MediaMembers([]domain.MediaVariantID{memberID})},
		Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: groupID, Mode: "automatic"},
		MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(memberID): {capture}},
	}}}
	first, err := PlanIncomingMatchingReconcile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	second, err := PlanIncomingMatchingReconcile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Artists) != 1 || first.Artists[0] != second.Artists[0] {
		t.Fatalf("plans are not deterministic: %+v / %+v", first, second)
	}
	want := `(artist:"Björk \/ Guðmundsdóttir; Co." OR artist:"björk guðmundsdóttir co" OR artist:"bjork gudmundsdottir co" OR artist:"Second Artist" OR artist:"second artist")`
	if first.Artists[0].Query != want {
		t.Fatalf("query = %q, want %q", first.Artists[0].Query, want)
	}

	// Identification and artist text contribute to one durable plan even
	// when no album tag is available.
	a, b := uuid.UUID{1}.String(), uuid.UUID{2}.String()
	snapshot.Groups[0].MemberCaptures[domain.MediaMember(memberID)][0].Identification = domain.MusicBrainzIDs{
		Recordings: []string{b, a, b}, Releases: []string{a, a},
	}
	identified, err := PlanIncomingMatchingReconcile(snapshot)
	if err != nil || len(identified.Artists) != 0 || len(identified.Fallbacks) != 1 {
		t.Fatalf("identified group: %+v, %v", identified, err)
	}
	plan := identified.Fallbacks[0].Plan
	if len(plan.Stages) != 5 || plan.Stages[0].Kind != "release_id" || plan.Stages[0].Query != a ||
		plan.Stages[1].Query != `(rid:"`+a+`") AND reid:*` || plan.Stages[2].Query != `(rid:"`+b+`") AND reid:*` ||
		plan.Stages[3].Kind != "artist_releases" || plan.Stages[4].Kind != policy.ArtistCatalogStage || plan.Stages[4].Query != want {
		t.Fatalf("incomplete or duplicated identified plan: %+v", plan)
	}
	c := uuid.UUID{0xab}.String()
	for _, alias := range []string{"musicbrainz_trackid", "MUSICBRAINZ RECORDING ID", "MUSICBRAINZ_RECORDINGID", "MUSICBRAINZ_RECORDING_ID"} {
		tags := []map[string][]string{
			{alias: {b, " " + strings.ToUpper(c) + " ", "invalid", uuid.Nil.String(), "x" + uuid.UUID{4}.String() + "x"}, "MUSICBRAINZ_RELEASETRACKID": {uuid.UUID{3}.String()}},
			{alias: {c}},
		}
		members := []domain.CatalogMember{{Identification: domain.MusicBrainzIDs{Recordings: []string{b, a}}}}
		combined, artist := policy.PlanIdentifiedQueries(tags, members)
		if artist || len(combined.Stages) != 3 || !slices.Equal(combined.Stages[:2], plan.Stages[1:3]) ||
			combined.Stages[2].Kind != "recording_id" || combined.Stages[2].Query != `(rid:"`+c+`") AND reid:*` ||
			!slices.Equal(members[0].Identification.Recordings, []string{b, a}) {
			t.Fatalf("%s: combined plan=%+v, members=%+v", alias, combined, members)
		}
		tagOnly, artist := policy.PlanFallbackQueries(tags[1:])
		if artist || !slices.Equal(tagOnly.Stages, combined.Stages[2:]) {
			t.Fatalf("%s: tag-only plan=%+v", alias, tagOnly)
		}
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policy.CanonicalFallbackQueryPlan(raw); err != nil {
		t.Fatal(err)
	}
}

func TestPlanIncomingMatchingReconcileFallsBackWhenAlbumArtistUnusable(t *testing.T) {
	for _, test := range []struct {
		name string
		tags string
		want string
	}{
		{name: "absent", tags: `{"ARTIST":["Fallback"]}`, want: `artist:"Fallback"`},
		{name: "present but empty", tags: `{"ALBUMARTIST":[" "],"ARTIST":["Fallback"]}`, want: `artist:"Fallback"`},
		{name: "compilation only", tags: `{"ALBUMARTIST":["Various Artists"]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			groupID, memberID := uuid.New(), domain.MediaVariantID{2}
			capture := selectedReconcileCapture(test.tags)
			capture.VariantID = &memberID
			snapshot := persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{{
				Group:          persistence.IncomingGroupingGroup{ID: groupID, Revision: "r", Members: domain.MediaMembers([]domain.MediaVariantID{memberID})},
				Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: groupID, Mode: "automatic"},
				MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(memberID): {capture}},
			}}}
			plan, err := PlanIncomingMatchingReconcile(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if test.want == "" {
				if len(plan.Artists) != 0 || len(plan.Fallbacks) != 1 || plan.Fallbacks[0].GroupID != groupID {
					t.Fatalf("empty-album-artist result = %+v", plan)
				}
				return
			}
			if len(plan.Artists) != 1 || !strings.Contains(plan.Artists[0].Query, test.want) {
				t.Fatalf("plan = %+v, want query %q", plan, test.want)
			}
		})
	}
}

func TestPlanIncomingMatchingReconcileSkipsManualAuthorityAndUnreadyGroups(t *testing.T) {
	manualID, unreadyID, chosenID, memberID := uuid.New(), uuid.New(), uuid.New(), domain.MediaVariantID{4}
	group := func(id uuid.UUID, authority string, ready bool) persistence.IncomingMatchingReconcileGroup {
		capture := selectedReconcileCapture(`{"ARTIST":["Artist"]}`)
		capture.VariantID = &memberID
		result := persistence.IncomingMatchingReconcileGroup{
			Group:          persistence.IncomingGroupingGroup{ID: id, Revision: "r", Members: domain.MediaMembers([]domain.MediaVariantID{memberID})},
			Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: id, Mode: authority},
			MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(memberID): {capture}},
		}
		if !ready {
			result.Group.UnreadyMembers = []domain.IncomingMemberID{domain.MediaMember(memberID)}
			result.Group.Members = nil
		}
		return result
	}
	corrected := group(uuid.New(), "automatic", true)
	corrected.Group.Manual = true
	returned := group(chosenID, "automatic", true)
	returned.Group.Manual = true
	returned.Authority.Revision = 2
	incomplete := group(uuid.New(), "automatic", true)
	incomplete.MemberCaptures[domain.MediaMember(memberID)][0].Fingerprint = nil
	plan, err := PlanIncomingMatchingReconcile(persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{
		incomplete, group(manualID, "manual", true), group(unreadyID, "automatic", false), corrected, returned,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Artists) != 1 || plan.Artists[0].GroupID != chosenID {
		t.Fatalf("planned groups = %+v, want %s", plan.Artists, chosenID)
	}
}

func TestPlanIncomingMatchingReconcilePlansEveryEligibleGroup(t *testing.T) {
	firstID, secondID := uuid.MustParse("00000000-0000-4000-8000-000000000001"), uuid.MustParse("00000000-0000-4000-8000-000000000002")
	firstMember, secondMember := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	group := func(id uuid.UUID, member domain.MediaVariantID, artist string) persistence.IncomingMatchingReconcileGroup {
		capture := selectedReconcileCapture(`{"ARTIST":["` + artist + `"]}`)
		capture.VariantID = &member
		return persistence.IncomingMatchingReconcileGroup{
			Group:          persistence.IncomingGroupingGroup{ID: id, Revision: "revision", Members: domain.MediaMembers([]domain.MediaVariantID{member})},
			Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: id, Mode: "automatic"},
			MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(member): {capture}},
		}
	}
	plan, err := PlanIncomingMatchingReconcile(persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{
		group(secondID, secondMember, "Second"), group(firstID, firstMember, "First"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Artists) != 2 || plan.Artists[0].GroupID != firstID || plan.Artists[1].GroupID != secondID {
		t.Fatalf("planned groups = %+v, want ordered groups %s, %s", plan.Artists, firstID, secondID)
	}
}

func TestPlanIncomingMatchingReconcileUsesSelectedCaptureAcrossLocations(t *testing.T) {
	groupID, memberID := uuid.New(), domain.MediaVariantID{2}
	unready := persistence.IncomingGroupingCapture{WorkID: uuid.New(), VariantID: &memberID}
	selected := selectedReconcileCapture(`{"ARTIST":["Selected artist"]}`)
	selected.WorkID = uuid.New()
	selected.VariantID = &memberID
	selected.RootID = uuid.New()
	selected.RelativePath = "z/selected.flac"
	group := persistence.IncomingMatchingReconcileGroup{
		Group:          persistence.IncomingGroupingGroup{ID: groupID, Revision: "r", Members: domain.MediaMembers([]domain.MediaVariantID{memberID})},
		Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: groupID, Mode: "automatic"},
		MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(memberID): {unready, selected}},
	}
	plan, err := PlanIncomingMatchingReconcile(persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{group}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Artists) != 1 || !strings.Contains(plan.Artists[0].Query, `artist:"Selected artist"`) {
		t.Fatalf("plan = %+v, want selected metadata", plan)
	}
}

func TestPlanIncomingMatchingReconcileRejectsConflictingSelectedMetadata(t *testing.T) {
	groupID, memberID := uuid.New(), domain.MediaVariantID{2}
	first := selectedReconcileCapture(`{"ARTIST":["First"]}`)
	first.VariantID = &memberID
	second := selectedReconcileCapture(`{"ARTIST":["Second"]}`)
	second.VariantID = &memberID
	second.CaptureAnalysisID = first.CaptureAnalysisID
	group := persistence.IncomingMatchingReconcileGroup{
		Group:          persistence.IncomingGroupingGroup{ID: groupID, Revision: "r", Members: domain.MediaMembers([]domain.MediaVariantID{memberID})},
		Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: groupID, Mode: "automatic"},
		MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(memberID): {first, second}},
	}
	if _, err := PlanIncomingMatchingReconcile(persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{group}}); err == nil || !strings.Contains(err.Error(), "conflicting selected metadata captures") {
		t.Fatalf("error = %v, want conflicting selected metadata error", err)
	}
}

func TestPlanIncomingMatchingFallbackUsesFiniteTypedStagesAndWholeTagValues(t *testing.T) {
	groupID, memberID := uuid.New(), domain.MediaVariantID{2}
	capture := selectedReconcileCapture(`{"ALBUM":["Raw album"],"TITLE":["Raw track"]}`)
	capture.VariantID = &memberID
	capture.TagEncoding = json.RawMessage(`{"version":1,"automatic":{"version":1,"entries":[
		{"key":"ALBUM","index":0,"original":"Raw album","replacement":"Björk / Live; Vol. 2"},
		{"key":"TITLE","index":0,"original":"Raw track","replacement":"Песня / версия; live"}
	]}}`)
	snapshot := persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{{
		Group:          persistence.IncomingGroupingGroup{ID: groupID, Revision: "rev", Members: domain.MediaMembers([]domain.MediaVariantID{memberID})},
		Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: groupID, Mode: "automatic"},
		MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(memberID): {capture}},
	}}}
	initial, err := PlanIncomingMatchingReconcile(snapshot)
	plans := initial.Fallbacks
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 {
		t.Fatalf("plans = %+v, want one plan", plans)
	}
	got := plans[0].Plan
	if got.SchemaVersion != TypedFallbackQueryPlanVersion || len(got.Stages) != 2 {
		t.Fatalf("plan = %+v, want current version and two ordered stages", got)
	}
	if got.Stages[0].Kind != "album" || got.Stages[1].Kind != "track" {
		t.Fatalf("stage order = %+v", got.Stages)
	}
	for _, stage := range got.Stages {
		if stage.Offset != 0 || stage.Limit != 10 || !strings.Contains(stage.Query, "/") ||
			!strings.Contains(stage.Query, ";") || strings.Contains(stage.Query, "Raw") {
			t.Fatalf("stage = %+v, expected bounded effective query preserving '/' and ';'", stage)
		}
	}
	if !strings.Contains(got.Stages[1].Query, ` AND `) || !strings.Contains(got.Stages[1].Query, `release:`) || !strings.Contains(got.Stages[1].Query, `recording:`) {
		t.Fatalf("combined query = %q, want grouped release and recording AND", got.Stages[1].Query)
	}
}

func TestPlanIncomingMatchingFallbackPlansAlbumOnlyAsAlbumStage(t *testing.T) {
	groupID, memberID := uuid.New(), domain.MediaVariantID{2}
	snapshot := fallbackSnapshot(groupID, memberID, `{"ALBUM":["only album"]}`)
	assertAlbumOnly := func() {
		t.Helper()
		initial, err := PlanIncomingMatchingReconcile(snapshot)
		plans := initial.Fallbacks
		if err != nil {
			t.Fatal(err)
		}
		if len(plans) != 1 {
			t.Fatalf("plans = %+v, want one plan", plans)
		}
		plan := plans[0].Plan
		want := TypedFallbackQueryStage{Kind: "album", Query: `release:"only album"`, Limit: 10}
		if plan.SchemaVersion != TypedFallbackQueryPlanVersion || len(plan.Stages) != 1 || plan.Stages[0] != want {
			t.Fatalf("plan = %+v, want single bounded album stage %+v", plan, want)
		}
	}
	assertAlbumOnly()

	// Adding the compilation's tracks must not expand the query by their
	// titles or turn a participant into the release-wide artist.
	group := &snapshot.Groups[0]
	first := group.MemberCaptures[domain.MediaMember(memberID)]
	first[0].Tags = json.RawMessage(`{"ALBUM":["only album"],"ARTIST":["a feat. b"],"TITLE":["first"],"TCMP":["YES"]}`)
	second := selectedReconcileCapture(`{"ALBUM":["only album"],"ARTIST":["a & c"],"TITLE":["second"]}`)
	group.Group.Members = append(group.Group.Members, second.MemberID())
	group.MemberCaptures[second.MemberID()] = []persistence.IncomingGroupingCapture{second}

	assertCompilationSearch := func(scenario string) {
		t.Helper()
		artist, err := PlanIncomingMatchingReconcile(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if len(artist.Artists) != 0 {
			t.Fatalf("%s: artist plan = %+v, want no artist search for compilation", scenario, artist)
		}
		plans := artist.Fallbacks
		if len(plans) != 1 || len(plans[0].Plan.Stages) != 2 ||
			plans[0].Plan.Stages[0].Query != `+(release:"only album") (tracksmedium:2^2)` {
			t.Fatalf("%s: expected album first without a random participant: %+v %v", scenario, plans, err)
		}
	}
	assertCompilationSearch("explicit compilation")

	first[0].Tags = json.RawMessage(`{"ALBUM":["only album"],"ARTIST":["a"],"ALBUMARTIST":["A"],"TITLE":["first"],"TRACKNUMBER":["1"]}`)
	second.Tags = json.RawMessage(`{"ALBUM":["only album"],"ARTIST":["b"],"ALBUM ARTIST":["b"],"TITLE":["second"],"TRACKNUMBER":["2"]}`)
	group.MemberCaptures[second.MemberID()] = []persistence.IncomingGroupingCapture{second}
	assertCompilationSearch("repeated album artists")
	first[0].Tags = json.RawMessage(`{"ALBUM":["only album"],"ARTIST":["a"],"TITLE":["first"]}`)
	first[0].RelativePath = "set/01 - Wind.flac"
	second.Tags = json.RawMessage(`{"ALBUM":["only album"],"ARTIST":["b"],"TITLE":["second"]}`)
	second.RelativePath = "set/02 - Moon.flac"
	second.RootID = first[0].RootID
	group.MemberCaptures[second.MemberID()] = []persistence.IncomingGroupingCapture{second}
	assertCompilationSearch("numbers only in filenames")
	captures := flattenReconcileCaptures(*group)
	members := persistence.MatchingMembersFromCaptures(captures)
	if query, err := mbcatalog.ArtistQuery(members); err != nil || query != "" {
		t.Fatalf("unexpected Local artist query %q: %v", query, err)
	}
	for _, member := range members {
		if tags, err := tagencoding.CatalogTags(member); err != nil || tags["TRACKNUMBER"] != nil {
			t.Fatal("filename hints leaked into scoring tags")
		}
	}
	checkReleaseTagPlans(t)
	var tracks []map[string][]string
	for _, title := range []string{"A", "B", "C", "Zero Gravity Waltz"} {
		tracks = append(tracks, map[string][]string{
			"ALBUM": {"Live"}, "ARTIST": {"High River"}, "TITLE": {title}, "DATE": {"2022-10-10"},
		})
	}
	plan, artist := policy.PlanFallbackQueries(tracks)
	if artist || len(plan.Stages) != 3 || plan.Stages[0].Kind != "album" ||
		!strings.HasPrefix(plan.Stages[0].Query, `+(release:"Live")`) ||
		!strings.Contains(plan.Stages[0].Query, `artistname:"High River"^4`) ||
		!strings.Contains(plan.Stages[0].Query, "date:2022*") ||
		plan.Stages[1].Kind != "track" || !strings.Contains(plan.Stages[1].Query, "Zero Gravity Waltz") ||
		!strings.HasSuffix(plan.Stages[1].Query, " AND reid:*") ||
		plan.Stages[2].Kind != "artist_releases" ||
		plan.Stages[2].Query != `+(artistname:"High River") (release:"Live"^4 OR release:"live"^2 OR tracksmedium:4^2 OR date:2022*)` {
		t.Fatalf("expected title with optional hints, specific tracks, then artist releases: %+v", plan)
	}

	// Discovery may vary punctuation, not the words, accents or numbers.
	albums := []string{"Signa\u0301ls 3 (Night) CD1 [Deluxe Edition]", "Signals 4 — The Remixes"}
	exact := "(release:\"Signa\u0301ls 3 \\(Night\\) CD1 \\[Deluxe Edition\\]\" OR release:\"Signals 4 — The Remixes\")"
	variants := []string{"Signa\u0301ls 3 Night CD1 Deluxe Edition", "Signals 4 The Remixes"}
	retry := "(release:\"" + variants[0] + "\" OR release:\"" + variants[1] + "\")"
	if query := policy.RecoveryAlbumQuery(albums, ""); query != exact {
		t.Fatalf("initial album search = %q", query)
	}
	oversized := append([]string{strings.Repeat("X", 2049)}, albums...)
	if query := policy.RecoveryAlbumQuery(oversized, ""); query != exact {
		t.Fatalf("oversized title displaced complete album names: %q", query)
	}
	if query := policy.RecoveryAlbumQuery(albums, policy.RecoveryEmpty); query != retry {
		t.Fatalf("album variant = %q", query)
	}
	if query := policy.RecoveryAlbumQuery(append(albums, variants...), policy.RecoveryEmpty); query != "" {
		t.Fatalf("already searched variants must not trigger a retry: %q", query)
	}
	if query := policy.RecoveryAlbumQuery([]string{"Signals  3 CD1"}, policy.RecoveryEmpty); query != "" {
		t.Fatalf("whitespace alone must not trigger a duplicate retry: %q", query)
	}
	edition, byArtist := policy.PlanFallbackQueries([]map[string][]string{{"ALBUM": albums}})
	wantEdition := exact[:len(exact)-1] + " OR " + retry[1:]
	if byArtist || len(edition.Stages) != 1 || edition.Stages[0].Kind != "album" || edition.Stages[0].Query != wantEdition {
		t.Fatalf("edition album search = %+v, want %q", edition, wantEdition)
	}
	artistEdition, artistOnly := policy.PlanFallbackQueries([]map[string][]string{{
		"ALBUM": albums, "ALBUMARTIST": {"Fjørd / Lúmen; Co."},
	}})
	wantWords := `(release:"signáls" OR release:"3" OR release:"night" OR release:"cd1" OR release:"deluxe" OR ` +
		`release:"edition" OR release:"signals" OR release:"4" OR release:"the" OR release:"remixes")^2`
	const credit = `artistname:"Fjørd \/ Lúmen; Co."`
	wantArtist := `+(` + credit + `) (` + wantEdition + `^4 OR ` + wantWords + `)`
	if artistOnly || len(artistEdition.Stages) != 2 || artistEdition.Stages[0].Kind != "album" ||
		artistEdition.Stages[0].Query != "+("+wantEdition+") ("+credit+"^4)" || artistEdition.Stages[1].Kind != "artist_releases" ||
		artistEdition.Stages[1].Query != wantArtist {
		t.Fatalf("artist release search = %+v, want %q", artistEdition, wantArtist)
	}
	var longTitle strings.Builder
	for i := 0; i < 200; i++ {
		if i != 0 {
			longTitle.WriteByte(' ')
		}
		longTitle.WriteRune(rune('a' + i%26))
		longTitle.WriteRune(rune('a' + (i/26)%26))
	}
	bounded, _ := policy.PlanFallbackQueries([]map[string][]string{{
		"ALBUM": {longTitle.String()}, "ARTIST": {"Bounded Artist"},
	}})
	if len(bounded.Stages) != 2 || bounded.Stages[1].Kind != "artist_releases" ||
		bounded.Stages[1].Query != `+(artistname:"Bounded Artist") (release:"`+longTitle.String()+`"^4)` || len(bounded.Stages[1].Query) > 2048 {
		t.Fatalf("bounded artist release search = %+v, want mandatory credit without partial title words", bounded)
	}
	if policy.RecoveryAlbumQuery(albums, policy.RecoverySuccess) != "" ||
		policy.RecoveryAlbumQuery(albums, policy.RecoveryDeliveryError) != "" ||
		policy.RecoveryAlbumQuery(albums, policy.RecoveryUnsuitable) != "" {
		t.Fatal("only a successful empty album search permits title variants")
	}
}

func checkReleaseTagPlans(t *testing.T) {
	t.Helper()
	const id = "123e4567-e89b-12d3-a456-426614174000"
	const other = "123e4567-e89b-12d3-a456-426614174001"
	for _, key := range []string{"RELEASEMBID", "MUSICBRAINZ_ALBUMID", "MUSICBRAINZ ALBUM ID", "MUSICBRAINZ_ALBUM_ID",
		"MUSICBRAINZ_RELEASEID", "MUSICBRAINZ RELEASE ID", "MUSICBRAINZ_RELEASE_ID", "MUSICBRAINZ_RELEASEMBID"} {
		tags := map[string][]string{" " + strings.ToLower(key) + " ": {id}, "ALBUM": {"Day"}}
		direct, _ := policy.PlanFallbackQueries([]map[string][]string{tags})
		if len(direct.Stages) != 2 || direct.Stages[0].Kind != "release_id" || direct.Stages[0].Query != id || direct.Stages[1].Kind != "album" ||
			!slices.Equal(incomingFields(tags).ReleaseMBID, []string{id}) || !slices.Equal(catalog.SourceFields(tags)["release_mbid"], []string{id}) {
			t.Fatalf("expected exact release before title for %s: %+v", key, direct)
		}
	}
	if plan, _ := policy.PlanFallbackQueries([]map[string][]string{{"RELEASEMBID": {uuid.Nil.String(), "x" + other + "x", id}}}); len(plan.Stages) != 1 || plan.Stages[0].Query != id {
		t.Fatalf("invalid values displaced the sole release: %+v", plan)
	}
	ambiguous, _ := policy.PlanFallbackQueries([]map[string][]string{
		{"RELEASEMBID": {id}, "ALBUM": {"Day"}}, {"MUSICBRAINZ_RELEASE_ID": {other}},
	})
	if len(ambiguous.Stages) != 1 || ambiguous.Stages[0].Kind != "album" {
		t.Fatalf("different release IDs must not pick a winner: %+v", ambiguous)
	}

	// A complete sequence joins the files even though the second tag is malformed.
	a := selectedReconcileCapture(`{"ALBUM":["Day"],"TRACKNUMBER":["1"],"MUSICBRAINZ_ALBUM_ID":["` + id + `"]}`)
	b := selectedReconcileCapture(`{"ALBUM":["Day"],"TRACKNUMBER":["2"],"MUSICBRAINZ RELEASE ID":["bad"]}`)
	a.RootID, b.RootID = uuid.UUID{1}, uuid.UUID{1}
	a.RelativePath, b.RelativePath = "set/a.flac", "set/b.flac"
	b.VariantID = &domain.MediaVariantID{2}
	check := func(want ...string) {
		t.Helper()
		view, err := incomingFilesFromCaptures([]persistence.IncomingGroupingCapture{a, b})
		if err != nil {
			t.Fatal(err)
		}
		groups, err := GroupIncomingFiles(view.Files)
		if err != nil || len(groups) != 1 || len(groups[0].Members) != 2 || len(groups[0].Diagnostics) != 1 ||
			groups[0].Diagnostics[0].Code != "invalid_release_mbid" || !slices.Equal(groups[0].Diagnostics[0].Values, []string{"bad"}) {
			t.Fatalf("group or diagnostic lost: %+v, %v", groups, err)
		}
		group := groups[0]
		current := persistence.IncomingMatchingReconcileGroup{
			Group:          persistence.IncomingGroupingGroup{ID: group.ID, Revision: group.Revision, Members: group.Members},
			Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: group.ID, Mode: "automatic"},
			MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{a.MemberID(): {a}, b.MemberID(): {b}},
		}
		initial, err := PlanIncomingMatchingReconcile(persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{current}})
		if err != nil || len(initial.Fallbacks) != 1 {
			t.Fatalf("initial plan: %+v, %v", initial, err)
		}
		recheck, err := mbcatalog.AlbumPlan(persistence.MatchingMembersFromCaptures(flattenReconcileCaptures(current)))
		first := initial.Fallbacks[0].Plan
		if err != nil || first.SchemaVersion != recheck.SchemaVersion || !slices.Equal(first.Stages, recheck.Stages) ||
			len(first.Stages) != len(want)+1 || first.Stages[len(want)].Kind != "album" {
			t.Fatalf("initial=%+v recheck=%+v err=%v", first, recheck, err)
		}
		for i, release := range want {
			if first.Stages[i].Kind != "release_id" || first.Stages[i].Query != release {
				t.Fatalf("expected releases %v before album: %+v", want, first)
			}
		}
	}
	check(id)
	a.Tags = json.RawMessage(`{"ALBUM":["Day"],"TRACKNUMBER":["1"],"RELEASEMBID":["` + id + `"," {` + strings.ToUpper(id) + `} "]}`)
	a.Identification.Releases = []string{other, other}
	check(id, other)
}

func TestPlanIncomingMatchingFallbackPlansTitleOnlyAsTrackStage(t *testing.T) {
	groupID, memberID := uuid.New(), domain.MediaVariantID{2}
	initial, err := PlanIncomingMatchingReconcile(fallbackSnapshot(groupID, memberID, `{"TITLE":["Only title"]}`))
	plans := initial.Fallbacks
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 {
		t.Fatalf("plans = %+v, want one plan", plans)
	}
	stages := plans[0].Plan.Stages
	if plans[0].Plan.SchemaVersion != TypedFallbackQueryPlanVersion || len(stages) != 1 {
		t.Fatalf("plan = %+v, want current version and a single track stage", plans[0].Plan)
	}
	if stages[0].Kind != "track" || stages[0].Offset != 0 || stages[0].Limit != 10 || !strings.Contains(stages[0].Query, `recording:"Only title"`) {
		t.Fatalf("stage = %+v, want bounded track query", stages[0])
	}
}

func TestPlanIncomingMatchingFallbackRetainsTypedEmptyPlanWhenTagsAbsent(t *testing.T) {
	groupID, memberID := uuid.New(), domain.MediaVariantID{2}
	initial, err := PlanIncomingMatchingReconcile(fallbackSnapshot(groupID, memberID, `{}`))
	plans := initial.Fallbacks
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || plans[0].GroupID != groupID {
		t.Fatalf("plans = %+v, want one retained target for %s", plans, groupID)
	}
	if plans[0].Plan.SchemaVersion != TypedFallbackQueryPlanVersion || plans[0].Plan.Stages == nil || len(plans[0].Plan.Stages) != 0 {
		t.Fatalf("plan = %+v, want current version and a typed empty stage list", plans[0].Plan)
	}
}

func TestPlanIncomingMatchingFallbackUsesAlbumBeforeArtist(t *testing.T) {
	for _, test := range []struct {
		name string
		tags string
	}{
		{
			name: "album artist",
			tags: `{"ALBUMARTIST":["Album Lead feat. Album Guest ft. Overflow","Already Searched"],` +
				`"ALBUMARTISTS":["First / Name; Duo & Co, \"Quoted\"\\Mix","Guest 2"],` +
				`"ARTISTS":[" first / name; duo & co, \"quoted\"\\mix ","already searched",` +
				`"Guest 3","Guest 4","Guest 5","Guest 6","Guest 7"],` +
				`"ARTIST":["Track Credit"],"ALBUM":["Album"],"TITLE":["Title"],` +
				`"ISRC":[" xx-abc-26-00001 ","XXABC2600001","invalid"]}`,
		},
		{name: "artist fallback", tags: `{"ARTIST":["Artist / Guest"],"ALBUM":["Album"],"TITLE":["Title"]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			groupID, memberID := uuid.New(), domain.MediaVariantID{2}
			initial, err := PlanIncomingMatchingReconcile(fallbackSnapshot(groupID, memberID, test.tags))
			plans := initial.Fallbacks
			if err != nil {
				t.Fatal(err)
			}
			if len(plans) != 1 || len(plans[0].Plan.Stages) < 2 || plans[0].Plan.Stages[0].Kind != "album" {
				t.Fatalf("plans = %+v, want album first even with artist tags", plans)
			}
			var tags map[string][]string
			if err := json.Unmarshal([]byte(test.tags), &tags); err != nil {
				t.Fatal(err)
			}
			input := []map[string][]string{tags}
			if len(policy.PlanRecoverySearch(policy.RecoverySuccess, input)) != 0 ||
				len(policy.PlanRecoverySearch(policy.RecoveryUnsuitable, input)) != 0 ||
				len(policy.PlanRecoverySearch(policy.RecoveryDeliveryError, input)) != 0 {
				t.Fatal("only a confirmed empty search permits recovery")
			}
			stages := policy.PlanRecoverySearch(policy.RecoveryEmpty, input)
			var calls []string
			result, err := policy.ExecuteRecoverySearch(stages, func(stage policy.RecoveryStage) (policy.RecoveryStageResult[string], error) {
				if stage.Limit != 10 || stage.Key == "" {
					t.Fatalf("invalid recovery stage: %+v", stage)
				}
				calls = append(calls, stage.Kind)
				return policy.RecoveryStageResult[string]{Response: stage.Kind}, nil
			})
			want := []string{"album"}
			if tags["ALBUMARTIST"] != nil {
				want = []string{"isrc", "participants", "album"}
				if len(stages) != len(want) || !slices.Equal(stages[0].Inputs, []string{"XXABC2600001"}) {
					t.Fatalf("ISRC recovery stage = %+v, want the normalized code", stages)
				}
				wantParticipants := []string{
					`First / Name; Duo & Co, "Quoted"\Mix`, "Guest 2", "Guest 3", "Guest 4", "Guest 5",
					"Guest 6", "Guest 7", "Track Credit", "Album Lead", "Album Guest",
				}
				if stage := stages[1]; stage.Kind != "participants" || !slices.Equal(stage.Inputs, wantParticipants) {
					t.Fatalf("participant recovery stage = %+v, want %q", stage, wantParticipants)
				}
				wantQuery := `(artist:"First \/ Name; Duo \& Co, \"Quoted\"\\Mix" OR artist:"Guest 2" OR ` +
					`artist:"Guest 3" OR artist:"Guest 4" OR artist:"Guest 5" OR artist:"Guest 6" OR artist:"Guest 7" OR ` +
					`artist:"Track Credit" OR artist:"Album Lead" OR artist:"Album Guest")`
				if query := policy.RecoveryParticipantQuery(stages[1].Inputs); query != wantQuery {
					t.Fatalf("participant query = %s, want %s", query, wantQuery)
				}
				oversized := append([]string{" ", wantParticipants[0]}, wantParticipants...)
				oversized = append(oversized, "Extra")
				if query := policy.RecoveryParticipantQuery(oversized); query != wantQuery {
					t.Fatalf("oversized participant query = %s, want %s", query, wantQuery)
				}
				if got := plans[0].Plan.Stages; len(got) != 3 || got[1].Kind != "isrc" || got[2].Kind != "track" {
					t.Fatalf("expected album, ISRC, recording: %+v", got)
				}
				assertISRCRecoveryPlan(t, tags)
			}
			if err != nil || !slices.Equal(calls, want) || len(result.ByKey) != len(want) {
				t.Fatalf("recovery stages = %v, want %v, error: %v", calls, want, err)
			}
		})
	}
}

func assertISRCRecoveryPlan(t *testing.T, tags map[string][]string) {
	t.Helper()
	const first, second, third = "XXABC2600001", "XXABC2600002", "XXABC2600003"
	missing := []string{
		"XXABC2600010", "XXABC2600011", "XXABC2600012", "XXABC2600013", "XXABC2600014", "XXABC2600015",
		"XXABC2600016", "XXABC2600017", "XXABC2600018", "XXABC2600019", "XXABC2600020",
	}
	files := []map[string][]string{
		tags,
		{" tsrc ": {" xx-abc-26-00003 ", first, "garbage"}},
		{"ISRC": append([]string{second, second, missing[10]}, missing[:10]...)},
	}
	positions := []policy.ISRCPosition{
		{ReleaseID: "b-full", RecordingID: "rec1", Medium: 0, Position: 1, Codes: []string{first}},
		{ReleaseID: "b-full", RecordingID: "rec3", Medium: 1, Position: 1, Codes: []string{third}},
		{ReleaseID: "b-full", RecordingID: "rec2", Medium: 1, Position: 2, Codes: []string{second}},
		{ReleaseID: "a-full", RecordingID: "rec1", Medium: 0, Position: 1, Codes: []string{first}},
		{ReleaseID: "a-full", RecordingID: "rec3", Medium: 1, Position: 1, Codes: []string{third}},
		{ReleaseID: "a-full", RecordingID: "rec2", Medium: 1, Position: 2, Codes: []string{second}},
		{ReleaseID: "c-constrained", RecordingID: "rec1", Position: 1, Codes: []string{first}},
		{ReleaseID: "c-constrained", RecordingID: "rec2", Position: 2, Codes: []string{second}},
		{ReleaseID: "c-constrained", RecordingID: "rec2", Position: 3, Codes: []string{second}},
		{ReleaseID: "0-single", RecordingID: "rec1", Position: 1, Codes: []string{first, " xx-abc-26-00001 "}},
		{ReleaseID: "0-single", RecordingID: "rec1", Position: 1, Codes: []string{first}},
		{ReleaseID: "0-single", RecordingID: "unmatched", Position: 2, Codes: []string{"XXABC2699999"}},
		{RecordingID: "no-edition", Position: 1, Codes: []string{missing[0]}},
		{ReleaseID: "no-recording", Position: 1, Codes: []string{missing[1]}},
		{ReleaseID: "invalid-position", RecordingID: "rec", Position: -1, Codes: []string{missing[2]}},
	}
	plan := policy.PlanISRCRecovery(files, positions)
	want := []policy.ISRCRecoveryCandidate{
		{ReleaseID: "a-full", Files: 3, Positions: 3, Codes: 3, Coverage: 3},
		{ReleaseID: "b-full", Files: 3, Positions: 3, Codes: 3, Coverage: 3},
		{ReleaseID: "c-constrained", Files: 3, Positions: 3, Codes: 2, Coverage: 2},
		{ReleaseID: "0-single", Files: 2, Positions: 1, Codes: 1, Coverage: 1},
	}
	if !slices.Equal(plan.Candidates, want) || !slices.Equal(plan.MissingCodes, missing) {
		t.Fatalf("ISRC recovery plan = %+v, want candidates %+v and missing codes %v", plan, want, missing)
	}
	query := `(isrc:"` + strings.Join(missing[:10], `" OR isrc:"`) + `")`
	search := policy.TypedFallbackQueryStage{Kind: "track", Query: query, Limit: 10}
	if plan.RecordingSearch == nil || *plan.RecordingSearch != search {
		t.Fatalf("recording search = %+v, want %+v", plan.RecordingSearch, search)
	}
	local := policy.PlanISRCRecovery(files[:2], positions)
	if len(local.MissingCodes) != 0 || local.RecordingSearch != nil {
		t.Fatalf("locally covered codes must not trigger a recording search: %+v", local)
	}
}

func TestPlanIncomingMatchingFallbackArtistQueries(t *testing.T) {
	for _, tags := range []string{
		`{"ALBUMARTIST":[" "],"ARTIST":["Singer"],"ALBUM":["Album"],"TITLE":["Title"]}`,
		`{"ALBUMARTIST":["Singer"],"ARTIST":[""],"ALBUM":["Album"],"TITLE":["Title"]}`,
	} {
		initial, err := PlanIncomingMatchingReconcile(fallbackSnapshot(uuid.New(), domain.MediaVariantID{2}, tags))
		if err != nil || len(initial.Fallbacks) != 1 {
			t.Fatalf("plan for %s = %+v, %v", tags, initial, err)
		}
		stages := initial.Fallbacks[0].Plan.Stages
		if len(stages) != 3 || stages[1].Kind != "track" || stages[2].Kind != "artist_releases" ||
			!strings.Contains(stages[1].Query, `artistname:"Singer"`) || !strings.Contains(stages[2].Query, `artistname:"Singer"`) {
			t.Fatalf("artist queries for %s = %+v", tags, stages)
		}
	}

	tags := map[string][]string{"ALBUM": {"Album"}, "ARTIST": {"Singer"}, "TITLE": {"Title"}, "ISRC": {"XXABC2600001"}}
	sets := []map[string][]string{tags}
	plan, artist := policy.PlanFallbackQueries(sets)
	if artist || len(plan.Stages) != 4 || plan.Stages[0].Kind != "album" ||
		plan.Stages[1].Kind != "isrc" || plan.Stages[1].Query != `(isrc:"XXABC2600001") AND reid:*` ||
		plan.Stages[2].Kind != "track" || plan.Stages[3].Kind != "artist_releases" {
		t.Fatalf("expected all four searches: %+v", plan)
	}
	delete(tags, "ALBUM")
	if next, artist := policy.PlanFallbackQueries(sets); !artist || len(next.Stages) != 0 {
		t.Fatalf("artist lookup must precede recovery even with ISRC and title: %+v", next)
	}
	delete(tags, "ARTIST")
	delete(tags, "TITLE")
	if next, artist := policy.PlanFallbackQueries(sets); artist || !slices.Equal(next.Stages, plan.Stages[1:2]) {
		t.Fatalf("expected only the independent ISRC search: %+v", next)
	}
}

func fallbackSnapshot(groupID uuid.UUID, memberID domain.MediaVariantID, tags string) persistence.IncomingMatchingReconcileSnapshot {
	capture := selectedReconcileCapture(tags)
	capture.VariantID = &memberID
	return persistence.IncomingMatchingReconcileSnapshot{Groups: []persistence.IncomingMatchingReconcileGroup{{
		Group:          persistence.IncomingGroupingGroup{ID: groupID, Revision: "rev", Members: domain.MediaMembers([]domain.MediaVariantID{memberID})},
		Authority:      persistence.IncomingGroupMatchingAuthority{GroupID: groupID, Mode: "automatic"},
		MemberCaptures: map[domain.IncomingMemberID][]persistence.IncomingGroupingCapture{domain.MediaMember(memberID): {capture}},
	}}}
}

func selectedReconcileCapture(tags string) persistence.IncomingGroupingCapture {
	analysisID := uuid.New()
	return persistence.IncomingGroupingCapture{
		VariantID: &domain.MediaVariantID{9}, CaptureAnalysisID: &analysisID, Ready: true, ProbeResult: json.RawMessage(matchingAudioProbe), Fingerprint: new("fp"),
		Tags: json.RawMessage(tags),
	}
}
