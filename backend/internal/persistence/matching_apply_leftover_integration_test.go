//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type leftoverTestMember struct {
	id        uuid.UUID
	workID    uuid.UUID
	sourceSHA string
	locations []IncomingGroupingMemberLocation
}

type leftoverTestFixture struct {
	groupID          uuid.UUID
	seed             string
	kept             leftoverTestMember
	omitted          leftoverTestMember
	initialMembers   []uuid.UUID
	initialUnready   []uuid.UUID
	initialLocations []IncomingGroupingMemberLocation
}

type leftoverTestTargetCapture struct {
	SchemaVersion int                        `json:"schema_version"`
	GroupID       uuid.UUID                  `json:"group_id"`
	Members       []leftoverTestTargetMember `json:"members"`
}

type leftoverTestTargetMember struct {
	VariantID    uuid.UUID                        `json:"variant_id"`
	Ready        bool                             `json:"ready"`
	SourceSHA256 string                           `json:"source_sha256"`
	Locations    []IncomingGroupingMemberLocation `json:"locations"`
}

// seedLeftoverTestGroup writes one captured group exactly as the grouping
// projection would persist it. The immutable target capture always marks both
// members ready; omittedReady/omittedPresent optionally make the live database
// membership stale behind that capture.
func seedLeftoverTestGroup(t *testing.T, ctx context.Context, db *bun.DB, omittedReady, omittedPresent bool) leftoverTestFixture {
	t.Helper()
	mtime := time.Date(2026, time.November, 29, 10, 30, 0, 123456000, time.UTC)
	kept := leftoverTestMember{id: uuid.New(), workID: uuid.New(), sourceSHA: strings.Repeat("a", 64)}
	kept.locations = []IncomingGroupingMemberLocation{
		{
			VariantID: kept.id, RootID: uuid.New(), WorkID: kept.workID, LocationID: uuid.New(),
			ConfiguredPath: "/kept", InventoryPath: "/inventory/kept", RelativePath: "disc-1/01.flac",
			SizeBytes: 101, Mtime: mtime,
		},
		{
			VariantID: kept.id, RootID: uuid.New(), WorkID: kept.workID, LocationID: uuid.New(),
			ConfiguredPath: "/kept", InventoryPath: "/inventory/kept", RelativePath: "disc-2/01.flac",
			SizeBytes: 102, Mtime: mtime.Add(time.Minute),
		},
	}
	omitted := leftoverTestMember{id: uuid.New(), workID: uuid.New(), sourceSHA: strings.Repeat("b", 64)}
	omitted.locations = []IncomingGroupingMemberLocation{
		{
			VariantID: omitted.id, RootID: uuid.New(), WorkID: omitted.workID, LocationID: uuid.New(),
			ConfiguredPath: "/omitted", InventoryPath: "/inventory/omitted", RelativePath: "disc-1/02.flac",
			SizeBytes: 201, Mtime: mtime,
		},
		{
			VariantID: omitted.id, RootID: uuid.New(), WorkID: omitted.workID, LocationID: uuid.New(),
			ConfiguredPath: "/omitted", InventoryPath: "/inventory/omitted", RelativePath: "disc-2/02.flac",
			SizeBytes: 202, Mtime: mtime.Add(time.Minute),
		},
	}

	groupID := uuid.New()
	fixture := leftoverTestFixture{
		groupID:        groupID,
		seed:           "leftover-test-target-capture",
		kept:           kept,
		omitted:        omitted,
		initialMembers: []uuid.UUID{kept.id},
		initialLocations: append(
			append([]IncomingGroupingMemberLocation(nil), kept.locations...),
			func() []IncomingGroupingMemberLocation {
				if omittedPresent {
					return omitted.locations
				}
				return nil
			}()...,
		),
	}
	if omittedPresent {
		if omittedReady {
			fixture.initialMembers = append(fixture.initialMembers, omitted.id)
		} else {
			fixture.initialUnready = []uuid.UUID{omitted.id}
		}
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID:             groupID,
			Manual:         false,
			Revision:       "captured-revision",
			Members:        fixture.initialMembers,
			UnreadyMembers: fixture.initialUnready,
			Diagnostics:    json.RawMessage(`[]`),
			Locations:      fixture.initialLocations,
		})
	}); err != nil {
		t.Fatalf("seed captured leftover group: %v", err)
	}
	return fixture
}

func (fixture leftoverTestFixture) snapshot(t *testing.T) MatchingApplyInputSnapshotV2 {
	t.Helper()
	target := leftoverTestTargetCapture{
		SchemaVersion: 2,
		GroupID:       fixture.groupID,
		Members: []leftoverTestTargetMember{
			{VariantID: fixture.kept.id, Ready: true, SourceSHA256: fixture.kept.sourceSHA, Locations: fixture.kept.locations},
			{VariantID: fixture.omitted.id, Ready: true, SourceSHA256: fixture.omitted.sourceSHA, Locations: fixture.omitted.locations},
		},
	}
	raw, err := json.Marshal(target)
	if err != nil {
		t.Fatalf("encode captured matching target: %v", err)
	}
	return MatchingApplyInputSnapshotV2{
		Authority: MatchingApplySnapshotAuthorityV2{
			GroupID:             fixture.groupID,
			TargetCaptureDigest: fixture.seed,
		},
		TargetCapture: raw,
		Omitted: []MatchingApplySnapshotOmittedMember{{
			FileMemberID: fixture.omitted.id,
			WorkID:       fixture.omitted.workID,
			SourceSHA256: fixture.omitted.sourceSHA,
		}},
	}
}

func readLeftoverTestGroups(t *testing.T, ctx context.Context, db *bun.DB) map[uuid.UUID]IncomingGroupingGroup {
	t.Helper()
	persisted, err := NewIncomingGroupingRepository(db).List(ctx)
	if err != nil {
		t.Fatalf("read persisted incoming groups: %v", err)
	}
	groups := make(map[uuid.UUID]IncomingGroupingGroup, len(persisted))
	for _, group := range persisted {
		groups[group.ID] = group
	}
	return groups
}

func assertLeftoverTestMembers(t *testing.T, label string, got, want []uuid.UUID) {
	t.Helper()
	got = append([]uuid.UUID(nil), got...)
	want = append([]uuid.UUID(nil), want...)
	slices.SortFunc(got, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(got, want) {
		t.Fatalf("%s members = %v; want %v", label, got, want)
	}
}

func assertLeftoverTestLocations(t *testing.T, label string, got, want []IncomingGroupingMemberLocation) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s locations = %+v; want %d fences %+v", label, got, len(want), want)
	}
	remaining := append([]IncomingGroupingMemberLocation(nil), got...)
	for _, expected := range want {
		index := -1
		for i, actual := range remaining {
			if actual.VariantID == expected.VariantID && actual.RootID == expected.RootID &&
				actual.WorkID == expected.WorkID && actual.LocationID == expected.LocationID &&
				actual.ConfiguredPath == expected.ConfiguredPath && actual.InventoryPath == expected.InventoryPath &&
				actual.RelativePath == expected.RelativePath && actual.SizeBytes == expected.SizeBytes &&
				actual.Mtime.Equal(expected.Mtime) {
				index = i
				break
			}
		}
		if index < 0 {
			t.Fatalf("%s location fence %+v is missing from %+v", label, expected, got)
		}
		remaining = append(remaining[:index], remaining[index+1:]...)
	}
}

func assertLeftoverTestOriginalIntact(t *testing.T, group IncomingGroupingGroup, fixture leftoverTestFixture) {
	t.Helper()
	if group.Manual || group.Revision != "captured-revision" {
		t.Fatalf("original group = %+v; want unchanged non-manual captured revision", group)
	}
	assertLeftoverTestMembers(t, "original ready", group.Members, fixture.initialMembers)
	assertLeftoverTestMembers(t, "original unready", group.UnreadyMembers, fixture.initialUnready)
	assertLeftoverTestLocations(t, "original", group.Locations, fixture.initialLocations)
}

func assertLeftoverTestNoAuthority(t *testing.T, ctx context.Context, db *bun.DB) {
	t.Helper()
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_group_matching_authority`).Scan(ctx, &count); err != nil {
		t.Fatalf("count matching authority rows: %v", err)
	}
	if count != 0 {
		t.Fatalf("matching authority rows = %d; want none after rollback", count)
	}
}

// TestPersistFrozenMatchingLeftoverGroupDetachesOnlyOmittedMemberPostgreSQL
// exercises the persistence boundary directly: the omitted ready member is
// detached from the captured group, all of its location fences and work
// identities move to a new manual review group, the kept member is untouched,
// and the grouping projection is marked stale.
func TestPersistFrozenMatchingLeftoverGroupDetachesOnlyOmittedMemberPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixture := seedLeftoverTestGroup(t, ctx, db, true, true)
	repository := NewIncomingGroupingRepository(db)
	before, err := repository.State(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return persistFrozenMatchingLeftoverGroup(ctx, tx, fixture.snapshot(t))
	}); err != nil {
		t.Fatalf("persist frozen matching leftover group: %v", err)
	}

	groups := readLeftoverTestGroups(t, ctx, db)
	if len(groups) != 2 {
		t.Fatalf("persisted groups = %+v; want the captured group and one review group", groups)
	}
	original, ok := groups[fixture.groupID]
	if !ok {
		t.Fatalf("original captured group %s is missing", fixture.groupID)
	}
	if original.Manual || original.Revision != "captured-revision" {
		t.Fatalf("original group = %+v; want unchanged non-manual captured revision", original)
	}
	assertLeftoverTestMembers(t, "original ready", original.Members, []uuid.UUID{fixture.kept.id})
	assertLeftoverTestMembers(t, "original unready", original.UnreadyMembers, nil)
	assertLeftoverTestLocations(t, "original", original.Locations, fixture.kept.locations)

	var leftover IncomingGroupingGroup
	leftoverCount := 0
	for id, group := range groups {
		if id != fixture.groupID {
			leftover, leftoverCount = group, leftoverCount+1
		}
	}
	if leftoverCount != 1 {
		t.Fatalf("review group count = %d; want exactly one", leftoverCount)
	}
	if !leftover.Manual {
		t.Fatalf("review group = %+v; want manual grouping correction", leftover)
	}
	wantRevision := matchingLeftoverGroupRevision(fixture.seed, []uuid.UUID{fixture.omitted.id})
	if leftover.Revision != wantRevision {
		t.Fatalf("review group revision = %q; want %q", leftover.Revision, wantRevision)
	}
	assertLeftoverTestMembers(t, "review ready", leftover.Members, []uuid.UUID{fixture.omitted.id})
	assertLeftoverTestMembers(t, "review unready", leftover.UnreadyMembers, nil)
	assertLeftoverTestLocations(t, "review", leftover.Locations, fixture.omitted.locations)

	var diagnostics []matchingLeftoverReviewDiagnostic
	if err := json.Unmarshal(leftover.Diagnostics, &diagnostics); err != nil {
		t.Fatalf("decode review diagnostics %s: %v", leftover.Diagnostics, err)
	}
	wantDiagnostics := []matchingLeftoverReviewDiagnostic{{
		VariantID: fixture.omitted.id,
		Code:      matchingLeftoverReviewDiagnosticCode,
	}}
	if !reflect.DeepEqual(diagnostics, wantDiagnostics) {
		t.Fatalf("review diagnostics = %+v; want %+v", diagnostics, wantDiagnostics)
	}

	var authority struct {
		Mode     string `bun:"mode"`
		Revision int64  `bun:"revision"`
	}
	if err := db.NewRaw(`SELECT mode, revision FROM incoming_group_matching_authority WHERE group_id=?`, leftover.ID).
		Scan(ctx, &authority.Mode, &authority.Revision); err != nil {
		t.Fatalf("read review matching authority: %v", err)
	}
	if authority.Mode != "manual" || authority.Revision != 1 {
		t.Fatalf("review matching authority = %+v; want manual revision 1", authority)
	}

	state, err := repository.State(ctx)
	if err != nil || !state.NeedsRefresh || state.Revision != before.Revision+1 {
		t.Fatalf("grouping state after detach = %+v, %v; want dirty revision %d", state, err, before.Revision+1)
	}
	var wakeCount int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &wakeCount); err != nil || wakeCount != 1 {
		t.Fatalf("durable current wake count = %d, %v; want 1", wakeCount, err)
	}
	// ReadVisibleCount only trusts a clean projection. Clear the deliberate
	// stale marker to prove both groups are visible when the projection runs.
	if _, err := db.ExecContext(ctx, `UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton=true`); err != nil {
		t.Fatalf("clear grouping stale marker: %v", err)
	}
	if count, current, err := NewIncomingGroupingRepository(db).ReadVisibleCount(ctx); err != nil || !current || count != 2 {
		t.Fatalf("visible incoming groups = %d, current = %v, err = %v; want both groups", count, current, err)
	}
}

// TestPersistFrozenMatchingLeftoverGroupRejectsStaleMembershipPostgreSQL
// proves a changed live membership fails with ErrIncomingMatchConflict and
// leaves the captured group, its fences, and the grouping epoch byte-for-byte
// unchanged.
func TestPersistFrozenMatchingLeftoverGroupRejectsStaleMembershipPostgreSQL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		omittedReady   bool
		omittedPresent bool
	}{
		{name: "unready", omittedReady: false, omittedPresent: true},
		{name: "missing", omittedReady: true, omittedPresent: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := context.Background()
			fixture := seedLeftoverTestGroup(t, ctx, db, testCase.omittedReady, testCase.omittedPresent)
			if _, err := db.ExecContext(ctx, `UPDATE incoming_grouping_state SET revision=7, needs_refresh=false WHERE singleton=true`); err != nil {
				t.Fatalf("seed grouping epoch: %v", err)
			}

			err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return persistFrozenMatchingLeftoverGroup(ctx, tx, fixture.snapshot(t))
			})
			if !errors.Is(err, ErrIncomingMatchConflict) {
				t.Fatalf("stale leftover error = %v; want ErrIncomingMatchConflict", err)
			}

			groups := readLeftoverTestGroups(t, ctx, db)
			if len(groups) != 1 {
				t.Fatalf("persisted groups after stale rejection = %+v; want only the captured group", groups)
			}
			original, ok := groups[fixture.groupID]
			if !ok {
				t.Fatalf("original captured group %s is missing after stale rejection", fixture.groupID)
			}
			assertLeftoverTestOriginalIntact(t, original, fixture)

			state, stateErr := NewIncomingGroupingRepository(db).State(ctx)
			if stateErr != nil || state.Revision != 7 || state.NeedsRefresh {
				t.Fatalf("grouping state after stale rejection = %+v, %v; want revision 7 and clean", state, stateErr)
			}
			assertLeftoverTestNoAuthority(t, ctx, db)
		})
	}
}

// TestPersistFrozenMatchingLeftoverGroupRollsBackPartialDetachPostgreSQL forces
// a failure after the omitted member was already deleted and the review group
// was inserted. The surrounding transaction must restore the original
// membership and fences and leave no review group or authority behind.
func TestPersistFrozenMatchingLeftoverGroupRollsBackPartialDetachPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixture := seedLeftoverTestGroup(t, ctx, db, true, true)
	if _, err := db.ExecContext(ctx, `UPDATE incoming_grouping_state SET revision=5, needs_refresh=false WHERE singleton=true`); err != nil {
		t.Fatalf("seed grouping epoch: %v", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION reject_leftover_test_authority() RETURNS trigger LANGUAGE plpgsql AS $function$
BEGIN
	RAISE EXCEPTION 'test: reject leftover matching authority';
END
$function$`); err != nil {
		t.Fatalf("create rejecting authority trigger function: %v", err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DROP FUNCTION IF EXISTS reject_leftover_test_authority() CASCADE`); err != nil {
			t.Errorf("drop rejecting authority trigger function: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_leftover_test_authority
		BEFORE INSERT ON incoming_group_matching_authority
		FOR EACH ROW WHEN (NEW.mode = 'manual')
		EXECUTE FUNCTION reject_leftover_test_authority()`); err != nil {
		t.Fatalf("create rejecting authority trigger: %v", err)
	}

	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return persistFrozenMatchingLeftoverGroup(ctx, tx, fixture.snapshot(t))
	})
	if err == nil || !strings.Contains(err.Error(), "persist review authority") {
		t.Fatalf("review authority failure = %v; want a persisted-authority error", err)
	}

	groups := readLeftoverTestGroups(t, ctx, db)
	if len(groups) != 1 {
		t.Fatalf("persisted groups after rollback = %+v; want only the captured group", groups)
	}
	original, ok := groups[fixture.groupID]
	if !ok {
		t.Fatalf("original captured group %s is missing after rollback", fixture.groupID)
	}
	assertLeftoverTestOriginalIntact(t, original, fixture)

	state, stateErr := NewIncomingGroupingRepository(db).State(ctx)
	if stateErr != nil || state.Revision != 5 || state.NeedsRefresh {
		t.Fatalf("grouping state after rollback = %+v, %v; want revision 5 and clean", state, stateErr)
	}
	assertLeftoverTestNoAuthority(t, ctx, db)
}
