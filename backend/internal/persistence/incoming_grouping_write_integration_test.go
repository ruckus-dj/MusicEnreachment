//go:build integration

package persistence

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestIncomingGroupingBatchedWriteIsAtomicPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repository := NewIncomingGroupingRepository(db)
	mtime := time.Date(2026, 12, 1, 13, 30, 0, 123456789, time.FixedZone("fixture", 3600))
	wantMtime := mtime.UTC().Truncate(time.Microsecond)
	group := IncomingGroupingGroup{ID: uuid.New(), Manual: true, Revision: "valid"}
	rootID := uuid.New()
	for i := range incomingGroupingWriteBatchSize + 1 {
		memberID := domain.MediaMember(domain.MediaVariantID{byte(i), byte(i >> 8)})
		group.Members = append(group.Members, memberID)
		group.Locations = append(group.Locations, IncomingGroupingMemberLocation{
			VariantID: memberID, RootID: rootID, WorkID: uuid.New(), LocationID: uuid.New(),
			ConfiguredPath: "/music", InventoryPath: "/music",
			RelativePath: fmt.Sprintf("album/track-%d.flac", i), SizeBytes: 123, Mtime: mtime,
		})
	}
	refresh := func(group IncomingGroupingGroup) error {
		return repository.Refresh(ctx, func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
			return []IncomingGroupingGroup{group}, nil
		})
	}
	if err := refresh(group); err != nil {
		t.Fatal(err)
	}
	savedState, err := repository.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertSavedGroup := func() {
		t.Helper()
		got, err := repository.List(ctx)
		if err != nil || len(got) != 1 || got[0].ID != group.ID || got[0].Revision != group.Revision {
			t.Fatalf("read groups = %d, err = %v; want the original group", len(got), err)
		}
		if len(got[0].Members) != len(group.Members) || len(got[0].Locations) != len(group.Locations) {
			t.Fatalf("read %d members and %d locations; want %d of each", len(got[0].Members), len(got[0].Locations), len(group.Members))
		}
		for _, location := range got[0].Locations {
			if !location.Mtime.Equal(wantMtime) || location.SizeBytes != 123 {
				t.Fatalf("location %s changed: size %d, mtime %v; want size 123 and %v", location.RelativePath, location.SizeBytes, location.Mtime, wantMtime)
			}
		}
	}
	assertSavedGroup()

	// The second location batch violates a database constraint after the new
	// group, members, and first location batch were written.
	bad := group
	bad.ID, bad.Revision = uuid.New(), "invalid"
	bad.Locations = append([]IncomingGroupingMemberLocation(nil), group.Locations...)
	bad.Locations[len(bad.Locations)-1].SizeBytes = -1
	var constraint *pgconn.PgError
	if err := refresh(bad); !errors.As(err, &constraint) || constraint.ConstraintName != "incoming_group_member_location_size_bytes_check" {
		t.Fatalf("invalid second batch error = %v; want the location size check", err)
	}
	if state, err := repository.State(ctx); err != nil || state != savedState {
		t.Fatalf("grouping state after rollback = %+v, %v; want %+v", state, err, savedState)
	}
	assertSavedGroup()
}
