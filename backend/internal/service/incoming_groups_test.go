package service

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestReconcileIncomingGroupsPreservesOnlyUnchangedManualMembers(t *testing.T) {
	manualID := uuid.New()
	unchanged := incomingTestFile("00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000021", "album/unchanged.flac", nil)
	unchanged.Locations[0].Mtime = "2026-10-09T11:00:00Z"
	unchanged.CaptureIdentity = "new-selected-metadata-winner"
	duplicate := unchanged.Locations[0]
	duplicate.RootID = uuid.New()
	duplicate.RelativePath = "backup/unchanged.flac"
	unchanged.Locations = append(unchanged.Locations, duplicate)
	root := unchanged.Locations[0].RootID.String()
	changed := incomingTestFile("00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000012", root, "album/changed.flac", nil)
	changed.Locations[0].Mtime = "2026-10-09T11:01:00Z"
	newcomer := incomingTestFile("00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000013", root, "album/new.flac", nil)
	// Tracks 1 and 2 alone would form a compilation, but track 3 is retained.
	changed.Tags = map[string][]string{"ALBUM": {"Sampler"}, "ARTIST": {"First"}, "TRACK": {"1"}}
	newcomer.Tags = map[string][]string{"ALBUM": {"Sampler"}, "ARTIST": {"Second"}, "TRACK": {"2"}}
	unchanged.Tags = map[string][]string{"ALBUM": {"Sampler"}, "ARTIST": {"Third"}, "TRACK": {"3"}}
	oldLocation := incomingMemberLocations(unchanged.VariantID, []IncomingLocation{incomingTestLocation("00000000-0000-4000-8000-000000000021", "album/unchanged.flac")})
	oldLocation = append(oldLocation, incomingMemberLocations(changed.VariantID, []IncomingLocation{incomingTestLocation(root, "album/changed.flac")})...)
	manual, _ := json.Marshal([]IncomingGroupingDiagnostic(nil))
	persisted := []persistence.IncomingGroupingGroup{{ID: manualID, Manual: true, Revision: "old", Members: []uuid.UUID{unchanged.VariantID, changed.VariantID}, Diagnostics: manual, Locations: oldLocation}}
	files := []IncomingFile{unchanged, changed, newcomer}
	physical := make(map[uuid.UUID][]IncomingLocation, len(files))
	ready := make(map[uuid.UUID]bool, len(files))
	for _, file := range files {
		physical[file.VariantID], ready[file.VariantID] = file.Locations, true
	}
	groups, err := reconcileIncomingGroups(incomingCaptureView{
		Files: files, Locations: physical, Ready: ready, Dormant: map[uuid.UUID]bool{unchanged.VariantID: true},
	}, persisted)
	if err != nil {
		t.Fatal(err)
	}
	var retained, reset, newAuto bool
	var retainedRevision string
	for _, group := range groups {
		for _, member := range group.Members {
			if member == unchanged.VariantID {
				retained = group.ID == manualID && group.Manual
				retainedRevision = group.Revision
			}
			if member == changed.VariantID {
				reset = !group.Manual && group.ID != manualID
			}
			if member == newcomer.VariantID {
				newAuto = !group.Manual
			}
		}
	}
	if !retained || !reset || !newAuto || len(groups) != 3 {
		t.Fatalf("manual reconciliation retained=%v changed-reset=%v newcomer-auto=%v groups=%+v", retained, reset, newAuto, groups)
	}
	wantRevision, err := incomingGroupRevision([]uuid.UUID{unchanged.VariantID}, incomingFilesByVariant(files))
	if err != nil || retainedRevision != wantRevision || retainedRevision == "old" {
		t.Fatalf("canonical capture revision = %q, want refreshed %q (%v)", retainedRevision, wantRevision, err)
	}
}

func TestIncomingCaptureIdentityIncludesPersistedWinnerValues(t *testing.T) {
	winner := uuid.New()
	capture := persistence.IncomingGroupingCapture{
		MetadataWinner: &winner, MetadataObservedAt: timePointer(time.Date(2026, 10, 9, 11, 0, 0, 123456000, time.UTC)),
		MetadataProvenance: []byte(`{"reader":"test"}`), Tags: []byte(`{"ALBUM":["A"]}`),
		ProbeResult: []byte(`{"duration":120}`), Fingerprint: stringPointer("fp"),
	}
	first, err := incomingCaptureIdentity(capture)
	if err != nil {
		t.Fatal(err)
	}
	capture.Tags = []byte(`{"ALBUM":["B"]}`)
	second, err := incomingCaptureIdentity(capture)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("persisted metadata values must fence capture revision even with a stable winner ID")
	}
	capture.Tags = []byte(`{"ALBUM":["A"]}`)
	nextWinner := uuid.New()
	capture.MetadataWinner = &nextWinner
	third, err := incomingCaptureIdentity(capture)
	if err != nil {
		t.Fatal(err)
	}
	if first == third {
		t.Fatal("selected metadata winner UUID must fence capture revision")
	}
}

func TestIncomingCapturesCoalesceSameSHAMetadataButRetainTechnicalPerLocation(t *testing.T) {
	variantID, workOne, workTwo, rootID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	metadataID, metadataWinner := uuid.New(), uuid.New()
	base := persistence.IncomingGroupingCapture{
		WorkID: workOne, VariantID: variantID, CaptureAnalysisID: &metadataID,
		RootID: rootID, LocationID: uuid.New(), ConfiguredPath: "/music", InventoryPath: "/music",
		RelativePath: "a.flac", SizeBytes: 100, Mtime: time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC),
		Tags: []byte(`{"ALBUM":["A"]}`), ProbeResult: []byte(`{"duration":120}`), SourceSHA256: &domain.MediaVariantID{1},
		MetadataWinner: &metadataWinner, MetadataObservedAt: timePointer(time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC)),
		MetadataProvenance: []byte(`{"reader":"one"}`), Ready: true,
	}
	other := base
	other.WorkID = workTwo
	other.LocationID = uuid.New()
	other.RelativePath = "backup/a.flac"
	other.ProbeResult = []byte(`{"duration":121}`)
	other.Fingerprint = stringPointer("other-fingerprint")
	view, err := incomingFilesFromCaptures([]persistence.IncomingGroupingCapture{base, other})
	if err != nil {
		t.Fatalf("coalesce same SHA metadata: %v", err)
	}
	if len(view.Files) != 1 || len(view.Files[0].Locations) != 2 || view.Files[0].Locations[0].TechnicalIdentity == view.Files[0].Locations[1].TechnicalIdentity {
		t.Fatalf("same SHA should coalesce metadata but retain per-location technical selections: %+v", view)
	}
}

func TestAutomaticGroupsKeepMembershipWhenEvidenceAndInventoryChange(t *testing.T) {
	root, analysis := uuid.New(), uuid.New()
	first := persistence.IncomingGroupingCapture{
		WorkID: uuid.New(), VariantID: uuid.New(), RootID: root, LocationID: uuid.New(),
		CaptureAnalysisID: &analysis, RelativePath: "album/a.flac", ConfiguredPath: "/music", InventoryPath: "/music",
		SizeBytes: 10, Mtime: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Tags: []byte(`{"ALBUM":["Album"],"ARTIST":["Artist"],"DATE":["2000"]}`), Ready: true,
	}
	second := first
	second.WorkID, second.VariantID, second.LocationID = uuid.New(), uuid.New(), uuid.New()
	second.RelativePath = "album/b.flac"
	initial, err := computeIncomingGroups([]persistence.IncomingGroupingCapture{first, second}, nil)
	if err != nil || len(initial) != 1 || len(initial[0].Members) != 2 {
		t.Fatalf("initial group = %+v, err=%v", initial, err)
	}
	first.Tags = []byte(`{"ALBUM":["Changed"],"ARTIST":["Artist"],"DATE":["2001"]}`)
	newcomer := second
	newcomer.WorkID, newcomer.VariantID, newcomer.LocationID = uuid.New(), uuid.New(), uuid.New()
	newcomer.RelativePath = "album/c.flac"
	refreshed, err := computeIncomingGroups([]persistence.IncomingGroupingCapture{first, second, newcomer}, initial)
	if err != nil {
		t.Fatal(err)
	}
	if len(refreshed) != 2 {
		t.Fatalf("refresh must retain original group and create a newcomer group: %+v", refreshed)
	}
	var retained, added bool
	for _, group := range refreshed {
		if group.ID == initial[0].ID && reflect.DeepEqual(group.Members, initial[0].Members) {
			retained = true
		}
		if len(group.Members) == 1 && group.Members[0] == newcomer.VariantID {
			added = true
		}
	}
	if !retained || !added {
		t.Fatalf("retained=%v added=%v groups=%+v", retained, added, refreshed)
	}
}

func TestAutomaticGroupWaitsForDirectFolderAnalysis(t *testing.T) {
	root, analysis := uuid.New(), uuid.New()
	ready := persistence.IncomingGroupingCapture{
		WorkID: uuid.New(), VariantID: uuid.New(), RootID: root, LocationID: uuid.New(),
		CaptureAnalysisID: &analysis, RelativePath: "album/a.flac", Tags: []byte(`{}`), Ready: true,
	}
	pending := persistence.IncomingGroupingCapture{RootID: root, LocationID: uuid.New(), RelativePath: "album/b.flac"}
	snapshot, err := buildIncomingSnapshot(0, []persistence.IncomingGroupingCapture{ready, pending}, nil)
	if err != nil || len(snapshot.Groups) != 0 {
		t.Fatalf("group appeared before folder analysis: %+v err=%v", snapshot.Groups, err)
	}
	if pending.Variant() != nil {
		t.Fatal("unanalysed path has a content identity")
	}
	pending.VariantID = uuid.New()
	pending.SourceSHA256 = &domain.MediaVariantID{1}
	pending.WorkID, pending.CaptureAnalysisID, pending.Tags, pending.Ready = uuid.New(), uuidPointer(uuid.New()), []byte(`{}`), true
	snapshot, err = buildIncomingSnapshot(0, []persistence.IncomingGroupingCapture{ready, pending}, nil)
	if err != nil || len(snapshot.Groups) != 1 || len(snapshot.Groups[0].Members) != 2 {
		t.Fatalf("ready folder not grouped: %+v err=%v", snapshot.Groups, err)
	}
}

func TestAutomaticGroupsDoNotBridgeFoldersThroughDuplicateVariant(t *testing.T) {
	root, analysis := uuid.New(), uuid.New()
	base := persistence.IncomingGroupingCapture{
		WorkID: uuid.New(), VariantID: uuid.New(), RootID: root, LocationID: uuid.New(),
		CaptureAnalysisID: &analysis, RelativePath: "a/shared.flac", Tags: []byte(`{}`),
		SourceSHA256: &domain.MediaVariantID{2}, Ready: true,
	}
	duplicate := base
	duplicate.WorkID, duplicate.LocationID, duplicate.RelativePath = uuid.New(), uuid.New(), "b/shared.flac"
	a := base
	a.WorkID, a.VariantID, a.LocationID, a.RelativePath = uuid.New(), uuid.New(), uuid.New(), "a/other.flac"
	a.SourceSHA256 = &domain.MediaVariantID{3}
	b := a
	b.WorkID, b.VariantID, b.LocationID, b.RelativePath = uuid.New(), uuid.New(), uuid.New(), "b/other.flac"
	b.SourceSHA256 = &domain.MediaVariantID{4}
	check := func(captures []persistence.IncomingGroupingCapture) []persistence.IncomingGroupingGroup {
		t.Helper()
		groups, err := computeIncomingGroups(captures, nil)
		if err != nil || len(groups) != 2 {
			t.Fatalf("duplicate bridged folders: groups=%+v err=%v", groups, err)
		}
		var paired, separate bool
		for _, group := range groups {
			hasShared, hasA, hasB := false, false, false
			for _, member := range group.Members {
				hasShared = hasShared || member == base.VariantID
				hasA = hasA || member == a.VariantID
				hasB = hasB || member == b.VariantID
			}
			paired = paired || (hasShared && hasA && !hasB && len(group.Members) == 2)
			separate = separate || (hasB && len(group.Members) == 1)
			for _, location := range group.Locations {
				if location.VariantID == base.VariantID && location.RelativePath != "a/shared.flac" {
					t.Fatalf("duplicate location leaked into group evidence: %+v", group.Locations)
				}
			}
		}
		if !paired || !separate {
			t.Fatalf("canonical variant must choose folder a: %+v", groups)
		}
		return groups
	}
	forward := check([]persistence.IncomingGroupingCapture{base, duplicate, a, b})
	reverse := check([]persistence.IncomingGroupingCapture{b, a, duplicate, base})
	if !reflect.DeepEqual(forward, reverse) {
		t.Fatalf("input order changed initial partition: %+v vs %+v", forward, reverse)
	}
}

func TestUnreadyManualMemberRetainsCorrectionAndReturnsWhenReady(t *testing.T) {
	variantID, workID, rootID, locationID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	metadataID, metadataWinner := uuid.New(), uuid.New()
	capture := persistence.IncomingGroupingCapture{
		WorkID: workID, VariantID: variantID, CaptureAnalysisID: &metadataID, RootID: rootID, LocationID: locationID,
		ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "album/track.flac", SizeBytes: 100,
		Mtime: time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC), Tags: []byte(`{"ALBUM":["A"]}`),
		MetadataWinner: &metadataWinner, MetadataObservedAt: timePointer(time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC)),
		MetadataProvenance: []byte(`{"reader":"test"}`), Fingerprint: stringPointer("fp-current"),
		FingerprintWinner: uuidPointer(uuid.New()), Ready: false,
	}
	groupID := uuid.New()
	fence := incomingMemberLocations(variantID, []IncomingLocation{{
		RootID: rootID, WorkID: workID, LocationID: locationID, ConfiguredPath: "/music", InventoryPath: "/music",
		RelativePath: capture.RelativePath, SizeBytes: capture.SizeBytes, Mtime: normalizedIncomingMtime(capture.Mtime),
	}})
	persisted := []persistence.IncomingGroupingGroup{{ID: groupID, Manual: true, Members: []uuid.UUID{variantID}, Locations: fence, Revision: "prior"}}
	view, err := incomingFilesFromCaptures([]persistence.IncomingGroupingCapture{capture})
	if err != nil {
		t.Fatal(err)
	}
	retained, err := reconcileIncomingGroups(view, persisted)
	if err != nil || len(visibleIncomingGroups(retained)) != 0 || len(retained) != 1 || len(retained[0].UnreadyMembers) != 1 {
		t.Fatalf("unready physical member should be hidden but retained: groups=%+v err=%v", retained, err)
	}
	stored, err := persistableIncomingGroups(retained, view.Locations, view.Files)
	if err != nil || len(stored) != 1 || len(stored[0].UnreadyMembers) != 1 {
		t.Fatalf("unready correction fence was not persisted: groups=%+v err=%v", stored, err)
	}
	capture.Ready = true
	newcomer := capture
	newcomer.WorkID, newcomer.LocationID, newcomer.CaptureAnalysisID = uuid.New(), uuid.New(), uuidPointer(uuid.New())
	newcomer.VariantID = uuid.New()
	newcomer.RelativePath = "album/new.flac"
	newcomer.MetadataWinner = uuidPointer(uuid.New())
	readyView, err := incomingFilesFromCaptures([]persistence.IncomingGroupingCapture{capture, newcomer})
	if err != nil {
		t.Fatal(err)
	}
	returned, err := reconcileIncomingGroups(readyView, stored)
	if err != nil || len(visibleIncomingGroups(returned)) != 2 {
		t.Fatalf("manual group should return after analysis readiness: groups=%+v err=%v", returned, err)
	}
	var manualReturned, newcomerAuto bool
	for _, group := range returned {
		for _, member := range group.Members {
			if member == variantID {
				manualReturned = group.ID == groupID && group.Manual
			}
			if member == newcomer.VariantID {
				newcomerAuto = !group.Manual
			}
		}
	}
	if !manualReturned || !newcomerAuto {
		t.Fatalf("manual protection/newcomer regrouping failed: %+v", returned)
	}

	pending := persistence.IncomingGroupingCapture{
		RootID: rootID, LocationID: uuid.New(), VariantID: uuid.New(),
		RelativePath: "album/booklet.pdf",
	}
	nested := pending
	nested.LocationID, nested.VariantID, nested.RelativePath = uuid.New(), uuid.New(), "album/CD2/pending.flac"
	checkFolder := func(wantVisible int) {
		t.Helper()
		snapshot, err := buildIncomingSnapshot(0, []persistence.IncomingGroupingCapture{capture, newcomer, pending, nested}, stored)
		if err != nil || len(snapshot.Groups) != wantVisible || len(snapshot.Files) != 2 {
			t.Fatalf("direct folder readiness: groups=%+v files=%d err=%v", snapshot.Groups, len(snapshot.Files), err)
		}
	}
	checkFolder(0)
	pending.NonAudioAnalysisSettled = true
	checkFolder(2)
}

func timePointer(value time.Time) *time.Time { return &value }

func uuidPointer(value uuid.UUID) *uuid.UUID { return &value }

func TestApplyIncomingDraftKeepsUnaffectedGroupKinds(t *testing.T) {
	first, second, third := uuid.New(), uuid.New(), uuid.New()
	auto := IncomingGroup{ID: uuid.New(), Members: []uuid.UUID{first, second}}
	manual := IncomingGroup{ID: uuid.New(), Manual: true, Members: []uuid.UUID{third}}
	proposed := []IncomingGroup{
		{ID: uuid.New(), Members: []uuid.UUID{first}},
		{ID: uuid.New(), Members: []uuid.UUID{second}},
		manual,
	}
	result, err := applyIncomingDraft([]IncomingGroup{auto, manual}, proposed)
	if err != nil {
		t.Fatal(err)
	}
	if result[0].ID == proposed[0].ID || !result[0].Manual || result[1].ID == proposed[1].ID || !result[1].Manual {
		t.Fatalf("changed groups must be freshly namespaced manual groups: %+v", result)
	}
	if result[2].ID != manual.ID || !result[2].Manual {
		t.Fatalf("unaffected manual group was overwritten: %+v", result[2])
	}
}

func TestManualCorrectionPhysicalFenceIncludesConfiguredInventoryNamespace(t *testing.T) {
	member, root := uuid.New(), uuid.New()
	old := incomingMemberLocations(member, []IncomingLocation{{RootID: root, ConfiguredPath: "/music-a", InventoryPath: "/music-a", RelativePath: "album/a.flac", SizeBytes: 10, Mtime: "2026-10-09T11:00:00Z"}})
	current := []IncomingLocation{{RootID: root, ConfiguredPath: "/music-b", InventoryPath: "/music-b", RelativePath: "album/a.flac", SizeBytes: 10, Mtime: "2026-10-09T11:00:00Z"}}
	if hasSurvivingLocation(member, old, current) {
		t.Fatal("same path/stat in a different configured inventory namespace must not retain a correction")
	}
}

func TestManualCorrectionPhysicalFenceUsesStoragePrecision(t *testing.T) {
	t.Parallel()

	member := uuid.New()
	location := IncomingLocation{
		RootID: uuid.New(), LocationID: uuid.New(), RelativePath: "album/a.flac",
		SizeBytes: 10, Mtime: "2026-10-09T11:00:00.123456Z",
	}
	old := incomingMemberLocations(member, []IncomingLocation{location})
	for _, tt := range []struct {
		name  string
		mtime string
		size  int64
		want  bool
	}{
		{name: "same microsecond", mtime: "2026-10-09T06:00:00.123456999-05:00", size: 10, want: true},
		{name: "next microsecond", mtime: "2026-10-09T11:00:00.123457Z", size: 10},
		{name: "different size", mtime: location.Mtime, size: 11},
		{name: "missing mtime", size: 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			observed := location
			observed.Mtime, observed.SizeBytes = tt.mtime, tt.size
			if got := hasSurvivingLocation(member, old, []IncomingLocation{observed}); got != tt.want {
				t.Fatalf("hasSurvivingLocation = %t; want %t", got, tt.want)
			}
		})
	}
}

func incomingTestLocation(root, relative string) IncomingLocation {
	return IncomingLocation{RootID: uuid.MustParse(root), RelativePath: relative, SizeBytes: 10, Mtime: "2026-10-09T11:00:00Z"}
}
