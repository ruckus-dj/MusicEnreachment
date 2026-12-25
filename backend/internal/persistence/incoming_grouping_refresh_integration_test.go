//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestIncomingGroupingRefreshPreservesFolderGroupsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	workDirectory := stagedFixtureWorkDirectory(t, ctx, db)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/incoming-folder-refresh")
	root.ProcessingMode = service.SourceProcessingModeStaged
	if _, err := db.NewUpdate().Model((*persistence.SourceRoot)(nil)).Set("processing_mode = ?", root.ProcessingMode).Where("id = ?", root.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	establishInventory(t, ctx, db, root)
	grouping := persistence.NewIncomingGroupingRepository(db)
	groupsService := service.NewIncomingGroups(grouping)
	client := openScanEnqueueRiver(t, db)

	// Locations are discovered before analysis, so each folder independently
	// becomes eligible only after its own metadata analysis settles.
	insertLocation := func(path string) persistence.SourceLocation {
		t.Helper()
		return insertAnalysisLocation(t, ctx, db, root.ID, path, 4096, probeMtime())
	}
	locationA, locationB := insertLocation("one/a.flac"), insertLocation("two/b.flac")
	pending, err := grouping.CurrentCaptures(ctx)
	if err != nil || len(pending) != 2 {
		t.Fatalf("unanalysed inventory: %v, %v", pending, err)
	}
	for _, c := range pending {
		if c.VariantID != nil || c.WorkID != c.LocationID || c.Variant() != nil || c.Ready {
			t.Fatal("path became confirmed content before analysis")
		}
	}
	observedAt := time.Now().UTC()
	settle := func(location persistence.SourceLocation, digestMarker byte, tagsObservedAt time.Time) uuid.UUID {
		t.Helper()
		work := normalizedWork(t, ctx, inventory, root, location,
			persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"},
			persistence.SourceAnalysisStepInput{Step: persistence.SourceStepMetadata, State: "pending"})
		operation := normalizedOperation(t, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, true, false, nil, true)
		if err := inventory.CreateNormalizedSourceAnalysisOperationAndEnqueue(ctx, operation, client, service.SourceAnalysisJobArgs{OperationID: operation.ID}, nil); err != nil {
			t.Fatal(err)
		}
		delivery := persistence.SourceAnalysisOperationDelivery{Attempt: operation.Attempt, JobID: *operation.RiverJobID}
		started, _, mode, err := inventory.StartNormalizedSourceAnalysisDelivery(ctx, operation.ID, delivery, "darwin", "arm64")
		if err != nil || started == nil || started.State != "running" || mode != service.SourceProcessingModeStaged {
			t.Fatalf("start staged analysis: operation=%+v mode=%q err=%v", started, mode, err)
		}
		claim := func(step persistence.SourceStepName) int {
			t.Helper()
			attempt, err := inventory.ClaimSourceAnalysisStep(ctx, persistence.SourceStepClaim{
				WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: *operation.RiverJobID, Step: step,
			})
			if err != nil {
				t.Fatal(err)
			}
			return attempt
		}
		// Metadata may already be claimed when staging starts, or be
		// claimed after SHA has established the content identity.
		var metadataAttempt int
		if location.ID == locationA.ID {
			metadataAttempt = claim(persistence.SourceStepMetadata)
		}
		fence := persistence.SourceAnalysisArtifactFence{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: *operation.RiverJobID}
		artifacts := persistence.NewSourceAnalysisArtifactRepository(db)
		artifactID := uuid.New()
		if _, err := artifacts.Acquire(ctx, artifactID, fence, workDirectory); err != nil {
			t.Fatal(err)
		}
		if _, err := artifacts.MarkReady(ctx, artifactID, fence, stagedFixtureVersion(location.SizeBytes)); err != nil {
			t.Fatal(err)
		}
		var digest [32]byte
		digest[0] = digestMarker
		if _, err := inventory.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{
			WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: *operation.RiverJobID,
			StepAttempt: claim(persistence.SourceStepSHA256), SHA256: digest[:], CalculatedAt: observedAt, Algorithm: "SHA-256",
		}); err != nil {
			t.Fatal(err)
		}
		if location.ID != locationA.ID {
			metadataAttempt = claim(persistence.SourceStepMetadata)
		}
		if _, err := inventory.ApplySourceMetadata(ctx, persistence.SourceMetadataApply{
			WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: *operation.RiverJobID,
			StepAttempt:  metadataAttempt,
			ObservedTags: json.RawMessage(`{"ARTIST":["Artist"],"ALBUM":["Album"],"DATE":["2000"],"MUSICBRAINZ_ALBUMID":["123e4567-e89b-12d3-a456-426614174000"]}`),
			Provenance:   json.RawMessage(`{"source":"test"}`), ObservedAt: tagsObservedAt,
		}); err != nil {
			t.Fatal(err)
		}
		if err := inventory.SettleNormalizedSourceAnalysisDelivery(ctx, operation.ID, delivery, "succeeded", "complete", ""); err != nil {
			t.Fatal(err)
		}
		var queued bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM incoming_matching_reconcile_event
			WHERE source_operation_id=? AND source_attempt=? AND reason='analysis_success')`,
			operation.ID, delivery.Attempt).Scan(ctx, &queued); err != nil || !queued {
			t.Fatalf("analysis reconciliation event queued=%t, %v", queued, err)
		}
		return work.ID
	}
	refresh := func() []persistence.IncomingGroupingGroup {
		t.Helper()
		if err := groupsService.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		groups, err := grouping.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return groups
	}
	workA := settle(locationA, 1, observedAt)
	first := refresh()
	if len(first) != 1 || len(first[0].Members) != 1 || len(first[0].Locations) != 1 || first[0].Locations[0].RelativePath != "one/a.flac" {
		t.Fatalf("first settled folder: %+v", first)
	}
	requestGeneration := func(groupID uuid.UUID) int64 {
		t.Helper()
		var generation int64
		if err := db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &generation); err != nil {
			t.Fatal(err)
		}
		return generation
	}
	generation := requestGeneration(first[0].ID)
	settle(locationB, 2, observedAt)
	two := refresh()
	assertRetained := func(groups []persistence.IncomingGroupingGroup) {
		t.Helper()
		for _, group := range groups {
			if group.ID == first[0].ID {
				if group.Revision != first[0].Revision || !reflect.DeepEqual(group.Members, first[0].Members) || !reflect.DeepEqual(group.Locations, first[0].Locations) {
					t.Fatalf("existing group changed: before=%+v after=%+v", first[0], group)
				}
				return
			}
		}
		t.Fatalf("existing group missing: %+v", groups)
	}
	if len(two) != 2 {
		t.Fatalf("same release across two folders must remain separate: %+v", two)
	}
	assertRetained(two)
	settle(insertLocation("one/new.flac"), 3, observedAt)
	three := refresh()
	if len(three) != 3 {
		t.Fatalf("new same-folder member must start a separate group: %+v", three)
	}
	assertRetained(three)
	foundNew := false
	for _, group := range three {
		if len(group.Locations) == 1 && group.Locations[0].RelativePath == "one/new.flac" && len(group.Members) == 1 && group.ID != first[0].ID {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatalf("new member has no distinct group: %+v", three)
	}

	// A byte-identical copy in a new folder has the same canonical variant.
	// Its older metadata does not change the selected shared result.
	settle(insertLocation("copy/a.flac"), 1, observedAt.Add(-time.Hour))
	withCopy := refresh()
	if len(withCopy) != 3 {
		t.Fatalf("duplicate copy produced another group: %+v", withCopy)
	}
	assertRetained(withCopy)
	if got := requestGeneration(first[0].ID); got != generation {
		t.Fatalf("unrelated analysis requested new matching for the first group: generation %d -> %d", generation, got)
	}

	// A temporary analysis failure retains the physical membership fence even
	// when every member of the original automatic group is unready.
	if _, err := db.NewRaw(`UPDATE source_analysis_step SET state='failed', safe_error='temporary' WHERE work_id=? AND step='metadata'`, workA).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	unready := refresh()
	var kept bool
	for _, group := range unready {
		if group.ID == first[0].ID {
			kept = len(group.Members) == 0 && reflect.DeepEqual(group.UnreadyMembers, first[0].Members) && reflect.DeepEqual(group.Locations, first[0].Locations)
		}
	}
	if !kept {
		t.Fatalf("all-unready group or its witnesses were lost: %+v", unready)
	}
	if _, err := db.NewRaw(`UPDATE source_analysis_step SET state='succeeded', safe_error=NULL WHERE work_id=? AND step='metadata'`, workA).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	assertRetained(refresh())
}
