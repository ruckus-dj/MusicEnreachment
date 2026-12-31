//go:build integration

package persistence_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestUnchangedScanRecoversOnlyRotatedCurrentMatching(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	grouping := persistence.NewIncomingGroupingRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/recovery-local")
	foreignRoot := createInventoryRoot(t, ctx, inventory, "/srv/recovery-foreign")
	mtime := probeMtime()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	type groupFixture struct {
		name, mode, capturedConfig string
		root                       *persistence.SourceRoot
		id                         uuid.UUID
		candidate                  persistence.SourceScanCandidateInput
	}
	fixtures := []groupFixture{
		{name: "rotated", mode: "automatic", capturedConfig: "old", root: root},
		{name: "same-config", mode: "automatic", capturedConfig: "new", root: root},
		{name: "manual", mode: "manual", capturedConfig: "old", root: root},
		{name: "newer-request", mode: "automatic", capturedConfig: "old", root: root},
		{name: "foreign", mode: "automatic", capturedConfig: "old", root: foreignRoot},
	}
	var localCandidates, foreignCandidates []persistence.SourceScanCandidateInput
	for i := range fixtures {
		f := &fixtures[i]
		f.id = uuid.New()
		f.candidate = enumerationCandidate(f.name+"/a.flac", 42, mtime)
		if f.root.ID == root.ID {
			localCandidates = append(localCandidates, f.candidate)
		} else {
			foreignCandidates = append(foreignCandidates, f.candidate)
		}
	}
	scan := func(root *persistence.SourceRoot, candidates []persistence.SourceScanCandidateInput) *persistence.Operation {
		t.Helper()
		op := newSourceScanOperation(t, ctx, db, root, "running")
		if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID, candidates); err != nil {
			t.Fatal(err)
		}
		if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(op, root, nil)); err != nil {
			t.Fatal(err)
		}
		if err := inventory.FinishSourceScanDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID, "succeeded", "finished", ""); err != nil {
			t.Fatal(err)
		}
		return op
	}
	localCandidates = append(localCandidates, enumerationCandidate("rotated/saved.flac", 42, mtime))
	scan(root, localCandidates)
	scan(foreignRoot, foreignCandidates)
	groups := make([]persistence.IncomingGroupingGroup, 0, len(fixtures))
	for _, f := range fixtures {
		member := persistence.IncomingGroupingMemberLocation{
			RootID: f.root.ID, ConfiguredPath: f.root.ConfiguredPath, InventoryPath: f.root.ConfiguredPath,
			RelativePath: f.candidate.RelativePath, SizeBytes: 42, Mtime: mtime,
		}
		if err := db.NewRaw(`SELECT location.id,work.id FROM source_location location
			JOIN source_analysis_work work ON work.current_location_id=location.id
			WHERE location.source_root_id=? AND location.relative_path=?`, f.root.ID, f.candidate.RelativePath).
			Scan(ctx, &member.LocationID, &member.WorkID); err != nil {
			t.Fatal(err)
		}
		digest := seedSuccessfulSHA(t, db, &persistence.SourceAnalysisWork{ID: member.WorkID, LocationID: member.LocationID, SizeBytes: member.SizeBytes})
		member.VariantID = domain.MediaMember(digest)
		groups = append(groups, persistence.IncomingGroupingGroup{
			ID: f.id, Revision: f.name, Members: []domain.IncomingMemberID{member.VariantID},
			Locations: []persistence.IncomingGroupingMemberLocation{member},
		})
	}
	// A second saved witness can disappear while the primary remains
	// eligible for credential rotation.
	copyLocation := groups[0].Locations[0]
	copyLocation.RelativePath = "rotated/saved.flac"
	if err := db.NewRaw(`SELECT current_location_id,id FROM source_analysis_work
		WHERE source_root_id=? AND relative_path=?`, root.ID, copyLocation.RelativePath).
		Scan(ctx, &copyLocation.LocationID, &copyLocation.WorkID); err != nil {
		t.Fatal(err)
	}
	groups[0].Locations = append(groups[0].Locations, copyLocation)
	if err := grouping.Refresh(ctx, func([]persistence.IncomingGroupingCapture, []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
		return groups, nil
	}); err != nil {
		t.Fatal(err)
	}

	providerID, sourceID := uuid.New(), uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES(?,'musicbrainz') ON CONFLICT(code) DO NOTHING`, providerID)
	if err := db.NewRaw(`SELECT id FROM provider WHERE code='musicbrainz'`).Scan(ctx, &providerID); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES(?,?,'rotation-test','https://musicbrainz.invalid/ws/2','old')`, sourceID, providerID)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES('musicbrainz_config_identity','old')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	for _, f := range fixtures {
		runID, operationID := uuid.New(), uuid.New()
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES(?,'matching_evaluation_v1','queued','waiting_provider','{}')`, operationID)
		exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
			grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state,fence_version)
			VALUES(?,?,?,?,?::jsonb,1,1,?,?,'queued',2)`,
			runID, operationID, runID.String(), make([]byte, 32), fmt.Sprintf(`{"mode":%q}`, f.mode), sourceID, f.capturedConfig)
		exec(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation,reconciliation_generation)
			VALUES(?,?,?,1,1)`, runID, f.id, f.name)
		exec(`UPDATE incoming_matching_generation SET current_run_id=?,high_water=1,
			requested_generation=1,reconciled_generation=1 WHERE group_id=?`, runID, f.id)
	}
	// This request is newer than the run's captured request and must not be bumped.
	exec(`UPDATE incoming_matching_generation SET requested_generation=2 WHERE group_id=?`, fixtures[3].id)
	exec(`DELETE FROM incoming_matching_reconcile_event WHERE reason='current'`)
	// Rotate credentials at the same provider origin without invoking a wake.
	exec(`UPDATE provider_source SET configuration_identity='new' WHERE id=?`, sourceID)
	exec(`UPDATE app_setting SET setting_value='new' WHERE setting_name='musicbrainz_config_identity'`)
	var wakes int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE reason='current'`).Scan(ctx, &wakes); err != nil || wakes != 0 {
		t.Fatalf("rotation unexpectedly woke matching: wakes=%d err=%v", wakes, err)
	}
	warm := scan(root, localCandidates)
	if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &wakes); err != nil || wakes != 1 {
		t.Fatalf("recovered request must wake matching: wakes=%d err=%v", wakes, err)
	}
	for i, f := range fixtures {
		var requested, reconciled int64
		if err := db.NewRaw(`SELECT requested_generation,reconciled_generation FROM incoming_matching_generation WHERE group_id=?`, f.id).
			Scan(ctx, &requested, &reconciled); err != nil {
			t.Fatal(err)
		}
		want := int64(1)
		if i == 0 || i == 3 {
			want = 2
		}
		if requested != want || reconciled != 1 {
			t.Errorf("%s generations = (%d,%d), want (%d,1)", f.name, requested, reconciled, want)
		}
		if i == 1 || i == 2 || i == 4 {
			var count int
			if err := db.NewRaw(`SELECT count(*) FROM scan_pipeline_match_request WHERE scan_operation_id=? AND scan_attempt=? AND group_id=?`,
				warm.ID, warm.Attempt, f.id).Scan(ctx, &count); err != nil || count != 0 {
				t.Errorf("%s unexpectedly attributed: links=%d err=%v", f.name, count, err)
			}
		}
	}
	var links int
	var linkedGroup uuid.UUID
	var linkedGeneration int64
	if err := db.NewRaw(`SELECT count(*) FROM scan_pipeline_match_request WHERE scan_operation_id=? AND scan_attempt=? AND group_id=? AND generation=2`,
		warm.ID, warm.Attempt, fixtures[0].id).Scan(ctx, &links); err != nil || links != 1 {
		t.Fatalf("rotated request link count=%d err=%v", links, err)
	}
	if err := db.NewRaw(`SELECT group_id,generation FROM scan_pipeline_match_request WHERE scan_operation_id=? AND scan_attempt=? AND group_id=?`,
		warm.ID, warm.Attempt, fixtures[0].id).Scan(ctx, &linkedGroup, &linkedGeneration); err != nil || linkedGroup != fixtures[0].id || linkedGeneration != 2 {
		t.Fatalf("rotated link group=%s generation=%d err=%v", linkedGroup, linkedGeneration, err)
	}
	if err := inventory.AcknowledgeCurrentRequest(ctx, fixtures[0].id, 1); err != nil {
		t.Fatal(err)
	}
	var requested, reconciled int64
	if err := db.NewRaw(`SELECT requested_generation,reconciled_generation FROM incoming_matching_generation WHERE group_id=?`, fixtures[0].id).
		Scan(ctx, &requested, &reconciled); err != nil || requested != 2 || reconciled != 1 {
		t.Fatalf("late old acknowledgement hid recovered request: requested=%d reconciled=%d err=%v", requested, reconciled, err)
	}
	scan(root, localCandidates)
	if err := db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, fixtures[0].id).Scan(ctx, &requested); err != nil || requested != 2 {
		t.Fatalf("second scan bumped recovered request: generation=%d err=%v", requested, err)
	}

	// Change the inventory and rotate credentials together. The first group
	// qualifies twice, the second only via rotation. A nested folder must
	// not increment the outstanding request of its parent.
	if err := inventory.AcknowledgeCurrentRequest(ctx, fixtures[0].id, 2); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE provider_source SET configuration_identity='third' WHERE id=?`, sourceID)
	exec(`UPDATE app_setting SET setting_value='third' WHERE setting_name='musicbrainz_config_identity'`)
	exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, fixtures[2].id)
	exec(`UPDATE incoming_group SET manual=true WHERE id=?`, fixtures[1].id)
	exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'automatic',2)`, fixtures[1].id)
	exec(`UPDATE matching_run_target SET authority_revision=2 WHERE group_id=?`, fixtures[1].id)
	changed := scan(root, append(localCandidates[:len(localCandidates)-1],
		enumerationCandidate("rotated/b.flac", 42, mtime),
		enumerationCandidate("rotated/c.flac", 42, mtime),
		enumerationCandidate("manual/b.flac", 42, mtime),
		enumerationCandidate("newer-request/sub/b.flac", 42, mtime)))
	if err := grouping.RefreshIfNeeded(ctx, func(_ []persistence.IncomingGroupingCapture, current []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
		return current, nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int64{3, 2, 1, 2, 1} {
		var got int64
		var linked bool
		if err := db.NewRaw(`SELECT requested_generation, EXISTS (
			SELECT FROM scan_pipeline_match_request r WHERE r.scan_operation_id=? AND r.group_id=g.group_id
				AND r.generation=g.requested_generation AND NOT r.manual)
			FROM incoming_matching_generation g WHERE g.group_id=?`, changed.ID, fixtures[i].id).
			Scan(ctx, &got, &linked); err != nil || got != want || i < 2 && !linked {
			t.Fatalf("changed scan %s: generation=%d want=%d linked=%t err=%v", fixtures[i].name, got, want, linked, err)
		}
	}
}
