//go:build integration

package persistence_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

func verifyCurrentFallbackAutoAlbum(t *testing.T, db *bun.DB, fixture *incomingMatchFixture, runID uuid.UUID, revision string, secondTrack uuid.UUID, partial bool) {
	t.Helper()
	ctx := t.Context()
	repository := persistence.NewSetupManagerRepository(db)
	repository.SetRiverInserter(openScanEnqueueRiver(t, db))
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('publication_auto_complete_albums','true'),('matching_pair_threshold','0.8')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`UPDATE incoming_match_evaluation SET evaluation_evidence=jsonb_set(evaluation_evidence,'{layout_pair_threshold}','"0.8"')
		WHERE group_id=?`, fixture.group.ID)
	wantPositions := 2
	if !partial {
		wantPositions = 1
		// Record a position-only decision against the same edition. A live
		// attachment on its other track must not broaden the accepted scope.
		exec(`UPDATE incoming_match_evaluation SET evaluation_evidence=
			jsonb_set(evaluation_evidence,
				'{evaluation_decision,assignments}',jsonb_build_array(evaluation_evidence #> '{evaluation_decision,assignments,0}'))
			WHERE group_id=?`, fixture.group.ID)
	}
	exec(`INSERT INTO incoming_matching_generation(group_id,high_water,current_run_id,committed_current_artist_order)
		SELECT group_id,1,?,calc_order FROM incoming_match_evaluation WHERE group_id=?
		ON CONFLICT (group_id) DO UPDATE SET high_water=1,current_run_id=EXCLUDED.current_run_id,
			committed_current_artist_order=EXCLUDED.committed_current_artist_order`, runID, fixture.group.ID)
	exec(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation)
		VALUES (?,?,?,1)`, runID, fixture.group.ID, fixture.group.Revision)
	applyID := uuid.New()
	makeSnapshot := func(mode string) json.RawMessage {
		t.Helper()
		value, err := json.Marshal(map[string]any{
			"schema_version": 3, "mode": mode, "apply_operation_id": applyID,
			"parent_run_id": runID, "group_id": fixture.group.ID, "evaluation_revision": revision,
		})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	now := time.Now().UTC()
	if err := repository.CreateOperation(ctx, &persistence.Operation{
		ID: applyID, Kind: persistence.MatchingApplyOperationKind, State: "succeeded", Stage: "applied",
		InputSnapshot: makeSnapshot(persistence.MatchingArtistCurrentResultKind), FinishedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO matching_apply_request(apply_operation_id,group_id,parent_run_id,evaluation_revision,schema_version)
		VALUES (?,?,?,?,3)`, applyID, fixture.group.ID, runID, revision)
	exec(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome) VALUES (?,?,'applied')`, applyID, fixture.group.ID)
	request := func() {
		t.Helper()
		if err := persistence.RequestCurrentFallbackAutoAlbumForTest(ctx, repository, applyID, runID, fixture.group.ID); err != nil {
			t.Fatal(err)
		}
	}
	requireNoGrant := func() {
		t.Helper()
		request()
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &count); err != nil || count != 0 {
			t.Fatalf("unexpected automatic album grant: count=%d err=%v", count, err)
		}
	}
	requireNoGrant() // The receipt belongs to the wrong apply intent mode.
	exec(`UPDATE operation SET input_snapshot=?::jsonb WHERE id=?`, string(makeSnapshot(persistence.MatchingFallbackCurrentResultKind)), applyID)
	exec(`UPDATE matching_apply_request SET evaluation_revision=? WHERE apply_operation_id=?`, revision+"-other", applyID)
	requireNoGrant() // The exact apply must target the current result revision.
	exec(`UPDATE matching_apply_request SET evaluation_revision=? WHERE apply_operation_id=?`, revision, applyID)
	request()
	var delivery uuid.UUID
	if err := db.NewRaw(`SELECT album_delivery FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &delivery); err != nil {
		t.Fatalf("accepted positions did not create an album grant: %v", err)
	}
	if partial {
		candidates := persistence.NewIncomingMatchCandidateRepository(db)
		preview, err := candidates.PreviewMatchingManual(ctx, fixture.group.ID, revision, fixture.releaseID, nil)
		if err != nil || len(preview.Members) != 1 || len(preview.OmittedMemberIDs) != 1 ||
			preview.OmittedMemberIDs[0] == fixture.memberA || preview.OmittedMemberIDs[0] == fixture.memberB {
			t.Fatalf("manual preview did not expose just the unassigned file: %+v, %v", preview, err)
		}
		exec(`UPDATE incoming_grouping_state SET needs_refresh=true WHERE singleton`)
		if _, err := repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, delivery); !errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) {
			t.Fatalf("delivery must defer while grouping is stale: %v", err)
		}
		// Rebuilding the incoming group can replace its current result.
		exec(`UPDATE incoming_match_evaluation SET evaluation_revision='newer-evaluation' WHERE group_id=?`, fixture.group.ID)
		exec(`UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton`)
	}
	album, err := repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, delivery)
	if err != nil || album == nil || len(album.Scope) != wantPositions {
		t.Fatalf("expected %d positions in current grant: %+v err=%v", wantPositions, album, err)
	}
	if err := persistence.ValidateCurrentFallbackAutoAlbumForTest(ctx, repository, album); err != nil {
		t.Fatalf("admit current complete album: %v", err)
	}
	exec(`UPDATE matching_apply_request SET evaluation_revision=? WHERE apply_operation_id=?`, revision+"-other", applyID)
	if stale, err := repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, delivery); err != nil || stale != nil {
		t.Fatalf("planner read retained a grant for another result revision: %+v err=%v", stale, err)
	}
	if err := persistence.ValidateCurrentFallbackAutoAlbumForTest(ctx, repository, album); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("admission retained a grant for another result revision: %v", err)
	}
	exec(`UPDATE matching_apply_request SET evaluation_revision=? WHERE apply_operation_id=?`, revision, applyID)
	// A change to another position must not revoke the accepted first position.
	exec(`UPDATE provider_source_release_track SET position=2 WHERE provider_source_id=? AND track_id=?`, fixture.source, secondTrack)
	exec(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{normalized_tracks,1,position}','2')
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, fixture.releaseKeys[0])
	if err := persistence.ValidateCurrentFallbackAutoAlbumForTest(ctx, repository, album); err != nil {
		t.Fatalf("unrelated layout change revoked the first position: %v", err)
	}
	if partial {
		if err := persistence.ValidateCurrentFallbackAutoAlbumPositionForTest(ctx, repository, album, album.Scope[1]); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			t.Fatalf("admission allowed moved position: %v", err)
		}
	}
	exec(`UPDATE provider_source_release_track SET position=1 WHERE provider_source_id=? AND track_id=?`, fixture.source, secondTrack)
	exec(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{normalized_tracks,1,position}','1')
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, fixture.releaseKeys[0])
	exec(`DELETE FROM track_source WHERE id=?`, album.Scope[0].Sources[0].TrackSourceID)
	if err := persistence.ValidateCurrentFallbackAutoAlbumForTest(ctx, repository, album); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("admission allowed a removed association: %v", err)
	}
}
