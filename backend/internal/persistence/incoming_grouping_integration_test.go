//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestIncomingGroupingCorrectionsCASAndInvalidationWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := NewIncomingGroupingRepository(db)
	state, err := repository.State(ctx)
	if err != nil || state.Revision != 0 || !state.NeedsRefresh {
		t.Fatalf("initial state = %+v, %v", state, err)
	}
	empty, err := repository.List(ctx)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty groups = %#v, %v; want a nonnil empty projection", empty, err)
	}
	ready, unready, plain := domain.MediaMember(domain.MediaVariantID{1}), domain.ProvisionalMember(uuid.New()), domain.MediaMember(domain.MediaVariantID{2})
	groupIDs := []uuid.UUID{uuid.New(), uuid.New()}
	sort.Slice(groupIDs, func(i, j int) bool { return groupIDs[i].String() < groupIDs[j].String() })
	firstID, secondID := groupIDs[0], groupIDs[1]
	rootIDs := []uuid.UUID{uuid.New(), uuid.New()}
	sort.Slice(rootIDs, func(i, j int) bool { return rootIDs[i].String() < rootIDs[j].String() })
	lowRoot, highRoot := rootIDs[0], rootIDs[1]
	mtime := time.Date(2026, time.November, 23, 12, 0, 0, 0, time.UTC)
	highLocation := IncomingGroupingMemberLocation{
		VariantID: ready, RootID: highRoot, WorkID: uuid.New(), LocationID: uuid.New(),
		ConfiguredPath: "/high", InventoryPath: "/inventory/high", RelativePath: "b.flac", SizeBytes: 2, Mtime: mtime,
	}
	lowLastLocation := IncomingGroupingMemberLocation{
		VariantID: ready, RootID: lowRoot, WorkID: uuid.New(), LocationID: uuid.New(),
		ConfiguredPath: "/low", InventoryPath: "/inventory/low", RelativePath: "z.flac", SizeBytes: 3, Mtime: mtime,
	}
	lowFirstLocation := IncomingGroupingMemberLocation{
		VariantID: ready, RootID: lowRoot, WorkID: uuid.New(), LocationID: uuid.New(),
		ConfiguredPath: "/low", InventoryPath: "/inventory/low", RelativePath: "a.flac", SizeBytes: 1, Mtime: mtime,
	}
	// Insert groups and locations out of database order: the read must restore
	// ascending group, member, and location order from the folded statement.
	groups := []IncomingGroupingGroup{
		{ID: secondID, Manual: true, Revision: "r2", Members: []domain.IncomingMemberID{plain}},
		{
			ID: firstID, Manual: true, Revision: "r1",
			Diagnostics:    json.RawMessage(`[{"code":"invalid_release_mbid","values":["not-a-uuid"]}]`),
			Members:        []domain.IncomingMemberID{ready},
			UnreadyMembers: []domain.IncomingMemberID{unready},
			Locations:      []IncomingGroupingMemberLocation{highLocation, lowLastLocation, lowFirstLocation},
		},
	}
	compute := func(_ []IncomingGroupingCapture, _ []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return groups, nil
	}
	if err := repository.Confirm(ctx, state.Revision, compute); err != nil {
		t.Fatalf("confirm corrections: %v", err)
	}
	if count, current, err := repository.ReadVisibleCount(ctx); err != nil || !current || count != 2 {
		t.Fatalf("clean incoming count = %d, current = %v, err = %v; want two groups", count, current, err)
	}
	if err := repository.Confirm(ctx, state.Revision, compute); !errors.Is(err, ErrIncomingGroupingConflict) {
		t.Fatalf("stale confirmation error = %v, want conflict", err)
	}
	persisted, err := repository.List(ctx)
	if err != nil || len(persisted) != 2 {
		t.Fatalf("persisted groups = %+v, %v", persisted, err)
	}
	if persisted[0].ID != firstID || persisted[1].ID != secondID {
		t.Fatalf("persisted group order = %v, %v; want %v, %v", persisted[0].ID, persisted[1].ID, firstID, secondID)
	}
	firstPersisted := persisted[0]
	if !firstPersisted.Manual || firstPersisted.Revision != "r1" {
		t.Fatalf("persisted first group = %+v; want manual r1", firstPersisted)
	}
	var diagnostics []map[string]any
	if err := json.Unmarshal(firstPersisted.Diagnostics, &diagnostics); err != nil || len(diagnostics) != 1 ||
		diagnostics[0]["code"] != "invalid_release_mbid" {
		t.Errorf("persisted diagnostics = %s, %v; want one invalid_release_mbid entry", firstPersisted.Diagnostics, err)
	}
	if len(firstPersisted.Members) != 1 || firstPersisted.Members[0] != ready {
		t.Errorf("persisted ready members = %v; want [%v]", firstPersisted.Members, ready)
	}
	if len(firstPersisted.UnreadyMembers) != 1 || firstPersisted.UnreadyMembers[0] != unready {
		t.Errorf("persisted unready members = %v; want [%v]", firstPersisted.UnreadyMembers, unready)
	}
	wantLocations := []IncomingGroupingMemberLocation{lowFirstLocation, lowLastLocation, highLocation}
	if len(firstPersisted.Locations) != len(wantLocations) {
		t.Fatalf("persisted locations = %+v; want %d ordered fences", firstPersisted.Locations, len(wantLocations))
	}
	for i, want := range wantLocations {
		got := firstPersisted.Locations[i]
		// A supplied work ID cannot be replayed as a current execution fence.
		if got.WorkID == want.WorkID || incomingGroupingLocationKeyOf(got) != incomingGroupingLocationKeyOf(want) {
			t.Errorf("ordered location %d = %+v; want %+v", i, got, want)
		}
	}
	if secondPersisted := persisted[1]; len(secondPersisted.Members) != 1 || secondPersisted.Members[0] != plain ||
		len(secondPersisted.UnreadyMembers) != 0 || len(secondPersisted.Locations) != 0 {
		t.Errorf("persisted second group = %+v; want one ready member without locations", secondPersisted)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return InvalidateIncomingGroupingForRoot(ctx, tx, lowRoot)
	}); err != nil {
		t.Fatalf("invalidate grouping atomically: %v", err)
	}
	state, err = repository.State(ctx)
	if err != nil || state.Revision != 2 || !state.NeedsRefresh {
		t.Fatalf("state after invalidation = %+v, %v", state, err)
	}
	if count, current, err := repository.ReadVisibleCount(ctx); err != nil || current || count != 0 {
		t.Fatalf("invalidated incoming count = %d, current = %v, err = %v; want no trusted count", count, current, err)
	}
}

func TestAnalysisInvalidationFencesOnlyAffectedMatchingGroupsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := NewIncomingGroupingRepository(db)
	rootID := uuid.New()
	newLocation := func(path string) IncomingGroupingMemberLocation {
		return IncomingGroupingMemberLocation{
			VariantID: domain.MediaMember(sha256.Sum256([]byte(path))), RootID: rootID, WorkID: uuid.New(), LocationID: uuid.New(),
			ConfiguredPath: "/source", InventoryPath: "/source", RelativePath: path,
			SizeBytes: 1, Mtime: time.Now().UTC(),
		}
	}
	changed := newLocation("first/song.flac")
	unrelated := newLocation("second/song.flac")
	duplicate := newLocation("shared/copy.flac")
	duplicate.VariantID = changed.VariantID
	foreign := newLocation("shared/other.flac")
	foreign.RootID = uuid.New()
	foreign.VariantID = unrelated.VariantID
	first := IncomingGroupingGroup{ID: uuid.New(), Revision: "first", Members: []domain.IncomingMemberID{changed.VariantID}, Locations: []IncomingGroupingMemberLocation{changed, duplicate}}
	second := IncomingGroupingGroup{ID: uuid.New(), Revision: "second", Members: []domain.IncomingMemberID{unrelated.VariantID}, Locations: []IncomingGroupingMemberLocation{unrelated, foreign}}
	invalidate := func(location uuid.UUID) {
		t.Helper()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
				return err
			}
			return invalidateIncomingGroupingForLocations(ctx, tx, location)
		}); err != nil {
			t.Fatalf("invalidate source analysis location: %v", err)
		}
	}
	generation := func(group uuid.UUID) int64 {
		t.Helper()
		var result int64
		if err := db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, group).Scan(ctx, &result); err != nil {
			t.Fatalf("read matching generation: %v", err)
		}
		return result
	}
	assertPendingWake := func() {
		t.Helper()
		var wakes int
		if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &wakes); err != nil || wakes != 1 {
			t.Fatalf("want one durable current wake, got %d, err=%v", wakes, err)
		}
	}
	refresh := func(groups ...IncomingGroupingGroup) {
		t.Helper()
		if err := repository.Refresh(ctx, func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
			return groups, nil
		}); err != nil {
			t.Fatalf("refresh grouping: %v", err)
		}
	}

	invalidate(uuid.New())
	assertPendingWake()
	refresh(first, second)
	full, err := repository.MatchingReconcileSnapshot(ctx)
	if err != nil || len(full.Groups) != 2 {
		t.Fatalf("full snapshot: groups=%d err=%v", len(full.Groups), err)
	}
	scoped, err := repository.MatchingReconcileSnapshot(ctx, first.ID, uuid.New(), first.ID)
	if err != nil || len(scoped.Groups) != 1 || scoped.Groups[0].Group.ID != first.ID {
		t.Fatalf("scoped snapshot: groups=%d err=%v", len(scoped.Groups), err)
	}
	for _, group := range full.Groups {
		if group.Group.ID == first.ID && !reflect.DeepEqual(group, scoped.Groups[0]) {
			t.Fatal("scoped snapshot changed affected group")
		}
	}
	firstGeneration, secondGeneration := generation(first.ID), generation(second.ID)
	invalidate(changed.LocationID)
	if state, err := repository.State(ctx); err != nil || !state.NeedsRefresh {
		t.Fatalf("source analysis must still invalidate grouping: state=%+v err=%v", state, err)
	}
	if got := generation(first.ID); got != firstGeneration+1 {
		t.Errorf("affected group generation = %d, want %d", got, firstGeneration+1)
	}
	if got := generation(second.ID); got != secondGeneration {
		t.Errorf("unrelated group generation = %d, want unchanged %d", got, secondGeneration)
	}
	assertPendingWake()
	// A secondary physical copy counts, but the same folder in another
	// root does not. Overlapping witnesses produce one obligation.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		ids, err := invalidateIncomingInventory(ctx, tx, rootID, []uuid.UUID{duplicate.LocationID, duplicate.LocationID, foreign.LocationID})
		if err != nil {
			return err
		}
		return requestInventoryMatching(ctx, tx, ids)
	}); err != nil {
		t.Fatal(err)
	}
	if generation(first.ID) != firstGeneration+2 || generation(second.ID) != secondGeneration {
		t.Fatal("inventory change missed the duplicate or crossed a root boundary")
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		return InvalidateIncomingGroupingForRoot(ctx, tx, rootID)
	}); err != nil {
		t.Fatal(err)
	}
	if generation(first.ID) != firstGeneration+3 || generation(second.ID) != secondGeneration+1 {
		t.Fatal("root change must fence each group exactly once")
	}
	secondGeneration++
	assertPendingWake()
	refresh(first)
	removed, err := repository.MatchingReconcileSnapshot(ctx, second.ID)
	if err != nil || len(removed.Groups) != 0 {
		t.Fatalf("removed group: groups=%d err=%v", len(removed.Groups), err)
	}
	if got := generation(second.ID); got != secondGeneration+1 {
		t.Errorf("removed group generation = %d, want %d", got, secondGeneration+1)
	}

	// Simulate a fresh correction and exercise the SQL gates, including
	// a refresh which replaces the group rows but must not lose authority.
	first.ID, first.Manual = uuid.New(), true
	refresh(first)
	configure := func() {
		t.Helper()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return requestAllAutomaticIncomingMatchingReconciliationWith(ctx, tx)
		}); err != nil {
			t.Fatal(err)
		}
	}
	invalidate(changed.LocationID)
	configure()
	var requests int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_generation WHERE group_id=? AND requested_generation>0`, first.ID).Scan(ctx, &requests); err != nil || requests != 0 {
		t.Fatalf("composition alone requested matching: %d %v", requests, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'automatic',2)`, first.ID); err != nil {
		t.Fatal(err)
	}
	configure()
	invalidate(duplicate.LocationID)
	refresh(first)
	if got := generation(first.ID); got != 2 {
		t.Fatalf("config, analysis and unchanged refresh after return: %d", got)
	}
	waiting := first
	waiting.UnreadyMembers, waiting.Members = first.Members, nil
	refresh(waiting)
	refresh(waiting)
	if got := generation(first.ID); got != 3 {
		t.Fatalf("loss of readiness: %d", got)
	}
	refresh(first)
	if got := generation(first.ID); got != 4 {
		t.Fatalf("restored readiness: %d", got)
	}
	first.Revision = "changed"
	refresh(first)
	if got := generation(first.ID); got != 5 {
		t.Fatalf("changed revision: %d", got)
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_group_matching_authority SET mode='manual',revision=3 WHERE group_id=?`, first.ID); err != nil {
		t.Fatal(err)
	}
	invalidate(changed.LocationID)
	configure()
	refresh(waiting)
	if got := generation(first.ID); got != 5 {
		t.Fatalf("manual authority received a request: %d", got)
	}
}

func TestIncomingGroupingConfirmRetainsUnreadyOnlyManualGroupWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := NewIncomingGroupingRepository(db)
	state, err := repository.State(ctx)
	if err != nil || state.Revision != 0 || !state.NeedsRefresh {
		t.Fatalf("initial state = %+v, %v", state, err)
	}
	readyLeft, readyRight, unready := domain.MediaMember(domain.MediaVariantID{1}), domain.MediaMember(domain.MediaVariantID{2}), domain.ProvisionalMember(uuid.New())
	leftID, rightID, priorID := uuid.New(), uuid.New(), uuid.New()
	// A split gives the ready parts two fresh identities; the members that cannot
	// be regrouped stay under the previous manual identity, exactly as the
	// service-layer retainUnreadyMembers step builds them.
	groups := []IncomingGroupingGroup{
		{ID: leftID, Manual: true, Revision: "left", Members: []domain.IncomingMemberID{readyLeft}},
		{ID: rightID, Manual: true, Revision: "right", Members: []domain.IncomingMemberID{readyRight}},
		{ID: priorID, Manual: true, Revision: "prior", UnreadyMembers: []domain.IncomingMemberID{unready}},
	}
	compute := func(computed []IncomingGroupingGroup) IncomingGroupingCompute {
		return func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
			return computed, nil
		}
	}
	if err := repository.Confirm(ctx, state.Revision, compute(groups)); err != nil {
		t.Fatalf("confirm split retaining unready manual group: %v", err)
	}
	if err := repository.Confirm(ctx, state.Revision, compute(groups)); !errors.Is(err, ErrIncomingGroupingConflict) {
		t.Fatalf("stale confirmation error = %v, want conflict", err)
	}
	state, err = repository.State(ctx)
	if err != nil || state.Revision != 1 {
		t.Fatalf("state after confirmed split = %+v, %v; want revision 1", state, err)
	}
	persisted, err := repository.List(ctx)
	if err != nil || len(persisted) != 3 {
		t.Fatalf("persisted groups = %+v, %v; want two split parts and the unready remainder", persisted, err)
	}
	byID := make(map[uuid.UUID]IncomingGroupingGroup, len(persisted))
	for _, group := range persisted {
		byID[group.ID] = group
	}
	remainder, exists := byID[priorID]
	if !exists || !remainder.Manual || len(remainder.Members) != 0 || len(remainder.UnreadyMembers) != 1 || remainder.UnreadyMembers[0] != unready {
		t.Fatalf("persisted unready remainder = %+v, exists = %v", remainder, exists)
	}
	for _, id := range []uuid.UUID{leftID, rightID} {
		if group, exists := byID[id]; !exists || len(group.Members) != 1 || len(group.UnreadyMembers) != 0 {
			t.Fatalf("persisted split part %v = %+v, exists = %v", id, group, exists)
		}
	}
	var readiness []bool
	if err := db.NewRaw(`SELECT ready FROM incoming_group_member WHERE group_id=? ORDER BY ready`, priorID).Scan(ctx, &readiness); err != nil {
		t.Fatalf("read remainder member readiness: %v", err)
	}
	if len(readiness) != 1 || readiness[0] {
		t.Fatalf("remainder member readiness = %v; want one unready member", readiness)
	}
	epoch := state.Revision
	invalid := []struct {
		name  string
		group IncomingGroupingGroup
	}{
		{name: "nil identity", group: IncomingGroupingGroup{Manual: true, Revision: "nil", Members: []domain.IncomingMemberID{domain.MediaMember(domain.MediaVariantID{1})}}},
		{name: "empty manual correction", group: IncomingGroupingGroup{ID: uuid.New(), Manual: true, Revision: "empty"}},
		{name: "automatic unready only", group: IncomingGroupingGroup{ID: uuid.New(), Revision: "automatic", UnreadyMembers: []domain.IncomingMemberID{domain.MediaMember(domain.MediaVariantID{2})}}},
	}
	for _, item := range invalid {
		computed := append(append([]IncomingGroupingGroup(nil), groups...), item.group)
		if err := repository.Confirm(ctx, epoch, compute(computed)); err == nil || !strings.Contains(err.Error(), "computed incoming group is invalid") {
			t.Fatalf("%s rejection error = %v", item.name, err)
		}
	}
	persisted, err = repository.List(ctx)
	if err != nil || len(persisted) != 3 {
		t.Fatalf("persisted groups after rejected computations = %+v, %v; want rollback to the confirmed split", persisted, err)
	}
	state, err = repository.State(ctx)
	if err != nil || state.Revision != epoch {
		t.Fatalf("state after rejected computations = %+v, %v; want revision %d", state, err, epoch)
	}
}
