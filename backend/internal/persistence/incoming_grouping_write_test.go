package persistence

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func decodeIncomingGroupingBatch[T any](t *testing.T, batch string) []T {
	t.Helper()
	var rows []T
	if err := json.Unmarshal([]byte(batch), &rows); err != nil {
		t.Fatalf("decode incoming grouping batch: %v", err)
	}
	return rows
}

func TestPrepareIncomingGroupingRowsNormalizesAndOrders(t *testing.T) {
	groupID := uuid.MustParse("00000000-0000-4000-8000-000000000010")
	ready := domain.MediaMember(domain.MediaVariantID{2})
	unready := domain.ProvisionalMember(uuid.MustParse("00000000-0000-4000-8000-000000000001"))
	mtime := time.Date(2026, time.December, 1, 12, 0, 0, 123456000, time.UTC)
	observedMtime := mtime.Add(999 * time.Nanosecond).In(time.FixedZone("inventory", -5*60*60))
	location := IncomingGroupingMemberLocation{
		VariantID: ready, RootID: uuid.New(), WorkID: uuid.New(), LocationID: uuid.New(),
		ConfiguredPath: "/music", InventoryPath: "/inventory", RelativePath: "album/track.flac",
		SizeBytes: 7, Mtime: observedMtime,
	}
	emptyGroupID := uuid.MustParse("00000000-0000-4000-8000-000000000011")

	rows, err := prepareIncomingGroupingRows([]IncomingGroupingGroup{
		{
			ID: groupID, Manual: true, Revision: "revision-1",
			Members: []domain.IncomingMemberID{ready}, UnreadyMembers: []domain.IncomingMemberID{unready},
			Locations: []IncomingGroupingMemberLocation{location},
		},
		{ID: emptyGroupID, Revision: "revision-2", Diagnostics: json.RawMessage(`null`)},
	})
	if err != nil {
		t.Fatalf("prepare incoming grouping rows: %v", err)
	}
	if len(rows.groupBatches) != 1 || len(rows.memberBatches) != 1 || len(rows.locationBatches) != 1 {
		t.Fatalf("batches = %d groups, %d members, %d locations; want one each",
			len(rows.groupBatches), len(rows.memberBatches), len(rows.locationBatches))
	}

	groups := decodeIncomingGroupingBatch[incomingGroupingGroupWriteRow](t, rows.groupBatches[0])
	if len(groups) != 2 || groups[0].ID != groupID || groups[1].ID != emptyGroupID {
		t.Fatalf("group payload order = %+v; want caller order", groups)
	}
	if string(groups[0].Diagnostics) != `[]` || string(groups[1].Diagnostics) != `[]` {
		t.Fatalf("diagnostics = %q, %q; want empty arrays", groups[0].Diagnostics, groups[1].Diagnostics)
	}
	if groups[0].Revision != "revision-1" || !groups[0].Manual {
		t.Errorf("group payload = %+v; want manual revision-1", groups[0])
	}

	members := decodeIncomingGroupingBatch[incomingGroupingMemberWriteRow](t, rows.memberBatches[0])
	if len(members) != 2 {
		t.Fatalf("member payload = %+v; want two members", members)
	}
	if members[0].VariantID != unready || members[0].Ready {
		t.Errorf("first member = %+v; want sorted unready member", members[0])
	}
	if members[1].VariantID != ready || !members[1].Ready {
		t.Errorf("second member = %+v; want sorted ready member", members[1])
	}

	locations := decodeIncomingGroupingBatch[incomingGroupingLocationWriteRow](t, rows.locationBatches[0])
	if len(locations) != 1 {
		t.Fatalf("location payload = %+v; want one location", locations)
	}
	if strings.Contains(rows.locationBatches[0], "work_id") || strings.Contains(rows.locationBatches[0], location.WorkID.String()) {
		t.Fatal("location payload contains execution identity")
	}
	got := locations[0]
	if got.GroupID != groupID || got.VariantID != ready || got.SourceRootID != location.RootID ||
		got.LocationID != location.LocationID ||
		got.ConfiguredPath != location.ConfiguredPath || got.InventoryPath != location.InventoryPath ||
		got.RelativePath != location.RelativePath || got.SizeBytes != location.SizeBytes || got.Mtime != mtime {
		t.Errorf("location payload = %+v; want %+v with mtime %s", got, location, mtime)
	}
}

func TestPrepareIncomingGroupingRowsBoundsEncodedBatches(t *testing.T) {
	groups := make([]IncomingGroupingGroup, incomingGroupingWriteBatchSize+1)
	for index := range groups {
		groups[index] = IncomingGroupingGroup{ID: uuid.New(), Revision: fmt.Sprintf("revision-%d", index)}
	}
	rows, err := prepareIncomingGroupingRows(groups)
	if err != nil {
		t.Fatalf("prepare incoming grouping rows: %v", err)
	}
	if len(rows.groupBatches) != 2 {
		t.Fatalf("group batches = %d; want 2 bounded batches", len(rows.groupBatches))
	}
	first := decodeIncomingGroupingBatch[incomingGroupingGroupWriteRow](t, rows.groupBatches[0])
	second := decodeIncomingGroupingBatch[incomingGroupingGroupWriteRow](t, rows.groupBatches[1])
	if len(first) != incomingGroupingWriteBatchSize || len(second) != 1 {
		t.Fatalf("batch sizes = %d, %d; want %d, 1", len(first), len(second), incomingGroupingWriteBatchSize)
	}
	if first[0].ID != groups[0].ID || second[0].ID != groups[len(groups)-1].ID {
		t.Fatalf("batch order lost the caller order")
	}
}

func TestPrepareIncomingGroupingRowsRejectsInvalidMemberIdentity(t *testing.T) {
	member := domain.MediaMember(domain.MediaVariantID{2})
	tests := []struct {
		name  string
		group IncomingGroupingGroup
	}{
		{name: "nil member", group: IncomingGroupingGroup{ID: uuid.New(), Members: []domain.IncomingMemberID{{}}}},
		{name: "duplicate ready member", group: IncomingGroupingGroup{ID: uuid.New(), Members: []domain.IncomingMemberID{member, member}}},
		{name: "duplicate unready member", group: IncomingGroupingGroup{ID: uuid.New(), UnreadyMembers: []domain.IncomingMemberID{member, member}}},
		{name: "ready and unready member", group: IncomingGroupingGroup{ID: uuid.New(), Members: []domain.IncomingMemberID{member}, UnreadyMembers: []domain.IncomingMemberID{member}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows, err := prepareIncomingGroupingRows([]IncomingGroupingGroup{test.group})
			if err == nil || err.Error() != "incoming group member identity is invalid" {
				t.Fatalf("error = %v; want member identity rejection", err)
			}
			if len(rows.groupBatches) != 0 || len(rows.memberBatches) != 0 || len(rows.locationBatches) != 0 {
				t.Fatalf("rows = %+v; want no partial payload", rows)
			}
		})
	}
}

func TestPrepareIncomingGroupingRowsRejectsInvalidLocationFence(t *testing.T) {
	member := domain.MediaMember(domain.MediaVariantID{2})
	valid := IncomingGroupingMemberLocation{
		VariantID: member, RootID: uuid.New(), WorkID: uuid.New(), LocationID: uuid.New(),
		ConfiguredPath: "/music", InventoryPath: "/inventory", RelativePath: "track.flac", SizeBytes: 1,
	}
	tests := []struct {
		name     string
		location IncomingGroupingMemberLocation
	}{
		{name: "variant", location: func() IncomingGroupingMemberLocation {
			location := valid
			location.VariantID = domain.IncomingMemberID{}
			return location
		}()},
		{name: "root", location: func() IncomingGroupingMemberLocation {
			location := valid
			location.RootID = uuid.Nil
			return location
		}()},
		{name: "location", location: func() IncomingGroupingMemberLocation {
			location := valid
			location.LocationID = uuid.Nil
			return location
		}()},
		{name: "configured path", location: func() IncomingGroupingMemberLocation {
			location := valid
			location.ConfiguredPath = ""
			return location
		}()},
		{name: "inventory path", location: func() IncomingGroupingMemberLocation {
			location := valid
			location.InventoryPath = ""
			return location
		}()},
		{name: "relative path", location: func() IncomingGroupingMemberLocation {
			location := valid
			location.RelativePath = ""
			return location
		}()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := prepareIncomingGroupingRows([]IncomingGroupingGroup{{
				ID: uuid.New(), Members: []domain.IncomingMemberID{member}, Locations: []IncomingGroupingMemberLocation{test.location},
			}})
			if err == nil || err.Error() != "incoming group location fence is invalid" {
				t.Fatalf("error = %v; want location fence rejection", err)
			}
		})
	}
}
