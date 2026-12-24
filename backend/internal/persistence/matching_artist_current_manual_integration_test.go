//go:build integration

package persistence_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestManualCurrentArtistPreviewConfirmsOnlyCurrentChoicesPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("with publishable source", func(t *testing.T) { testManualCurrentArtistConfirmation(t, false) })
	t.Run("without usable source work", func(t *testing.T) { testManualCurrentArtistConfirmation(t, true) })
}

func testManualCurrentArtistConfirmation(t *testing.T, detachSource bool) {
	t.Helper()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	fixture := newIncomingMatchFixture(t, ctx, db)
	repository := persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(openScanEnqueueRiver(t, db))
	setup := persistence.NewSetupManagerRepository(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	evaluation := fixture.evaluation(nil)
	if err := repository.Replace(ctx, evaluation); err != nil {
		t.Fatal(err)
	}
	header, _ := mustIncomingMatchResult(t, ctx, repository, fixture.group.ID)
	runID := uuid.New()
	now := time.Now().UTC()
	if err := setup.CreateOperation(ctx, &persistence.Operation{ID: runID, Kind: "matching_evaluation_v1", State: "succeeded", Stage: "complete", InputSnapshot: json.RawMessage(`{}`), FinishedAt: &now}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
		VALUES (?,?,?,?,'{}',?,?,?,?,'succeeded')`, runID, runID, runID.String(), make([]byte, 32),
		fixture.groupingEpoch, fixture.groupingEpoch, fixture.source, evaluation.Provider.ConfigurationIdentity)
	input, err := json.Marshal(persistence.CurrentArtistInputV1{
		ReleaseIDs: fixture.releaseKeys[:1], ActiveGroupRevision: fixture.group.Revision,
		TargetSHA256: strings.Repeat("a", 64), EffectiveGraphSHA256: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE incoming_match_evaluation SET result_kind=?,calc_order=nextval('incoming_match_calculation_start_seq'),
		current_artist_input=?::jsonb,fence_version=3,target_run_id=?,provider_fences=NULL,
		provider_snapshot_revision=NULL,cache_key=NULL,cache_revision=NULL,evaluation_evidence='{}' WHERE group_id=?`,
		persistence.MatchingArtistCurrentResultKind, string(input), runID, fixture.group.ID)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`DELETE FROM provider_response_cache WHERE provider_source_id=?`, fixture.source)
	exec(`UPDATE incoming_group SET revision='refreshed-revision' WHERE id=?`, fixture.group.ID)
	const recording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete)
		VALUES (?,?,'recording',?,'First Direct Title','{"title":"First Direct Title","artist-credit":[]}',
			'{"__direct_recording_lookup":{"authority":3,"fetch_order":2},"artist-credit":{"authority":3,"fetch_order":2},
			"name":{"authority":3,"fetch_order":2},"title":{"authority":3,"fetch_order":2}}',3,2,true)
		ON CONFLICT (provider_source_id,entity_kind,provider_key)
		DO UPDATE SET name=EXCLUDED.name,fields=EXCLUDED.fields,field_evidence=EXCLUDED.field_evidence,complete=true`,
		fixture.source, fixture.provider, recording)

	title := "Explicit Track Title"
	assignment := persistence.MatchingManualAssignment{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1, TitleOverride: &title}
	preview := func(release uuid.UUID, choice persistence.MatchingManualAssignment) (persistence.MatchingManualPreview, error) {
		return repository.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, release, []persistence.MatchingManualAssignment{choice})
	}
	var otherRelease uuid.UUID
	if err := db.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, fixture.provider, fixture.releaseKeys[1]).Scan(ctx, &otherRelease); err != nil {
		t.Fatal(err)
	}
	_, err = preview(otherRelease, assignment)
	if !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("out-of-scope release: %v", err)
	}
	invalid := assignment
	invalid.Position = 2
	if _, err := preview(fixture.releaseID, invalid); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("invalid position: %v", err)
	}
	invalid = assignment
	invalid.FileMemberID = domain.MediaVariantID{99}
	if _, err := preview(fixture.releaseID, invalid); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("out-of-scope member: %v", err)
	}
	before, err := preview(fixture.releaseID, assignment)
	if err != nil || len(before.SelectedRelease.Positions) != 1 || before.SelectedRelease.Positions[0].TrackID != fixture.trackID ||
		!reflect.DeepEqual(before.OmittedMemberIDs, []domain.MediaVariantID{fixture.memberB}) {
		t.Fatalf("preview from live edition without old fences: %+v %v", before, err)
	}
	position := before.SelectedRelease.Positions[0]
	if position.Medium != 1 || position.Position != 1 {
		t.Fatalf("preview position = (%d, %d), want (1, 1)", position.Medium, position.Position)
	}
	assignment.Medium, assignment.Position = position.Medium, position.Position

	request := uuid.New()
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('publication_auto_complete_albums','true')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	confirm := func(digest string) (persistence.MatchingManualPreview, error) {
		return repository.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, []persistence.MatchingManualAssignment{assignment}, digest, request)
	}
	// Recording title is consumed during materialization even though the
	// displayed position title and every explicit user choice stay unchanged.
	exec(`UPDATE provider_source_entity SET name='New Direct Title', fields=jsonb_set(fields,'{title}','"New Direct Title"')
		WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, fixture.source, recording)
	if _, err := confirm(before.PreviewDigest); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("changed consumed recording value accepted old preview: %v", err)
	}
	after, err := preview(fixture.releaseID, assignment)
	if err != nil || after.PreviewDigest == before.PreviewDigest {
		t.Fatalf("new preview did not bind consumed recording value: %+v %v", after, err)
	}
	// Metadata-only provenance refresh neither invalidates the effective input
	// nor makes the confirmation depend on a particular wire response.
	exec(`UPDATE provider_source_entity SET field_evidence=jsonb_set(field_evidence,'{title,fetch_order}','3')
		WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, fixture.source, recording)
	if detachSource {
		// Invalidate the work after the exact association has been confirmed
		// but before deriving the automatic first-publication scope.
		exec(`CREATE FUNCTION test_detach_confirmed_work() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				UPDATE source_analysis_work work SET current_location_id=NULL, invalidated_at=now()
				FROM source_work_variant_identity identity, jsonb_array_elements(NEW.response->'confirmed_sources') source
				WHERE identity.work_id=work.id AND identity.media_variant_id=decode(source->>'media_variant_id','hex');
				RETURN NEW;
			END $$`)
		exec(`CREATE TRIGGER test_detach_confirmed_work AFTER INSERT ON manual_matching_receipt
			FOR EACH ROW EXECUTE FUNCTION test_detach_confirmed_work()`)
	}
	result, err := confirm(after.PreviewDigest)
	if err != nil || len(result.ConfirmedSources) != 1 || result.ConfirmedSources[0].FileMemberID != fixture.memberA {
		t.Fatalf("confirm explicit current choice: %+v %v", result, err)
	}
	if err := setup.DeleteSucceededBefore(ctx, now.Add(time.Second)); err != nil {
		t.Fatalf("clean completed evaluation: %v", err)
	}
	db = testpostgres.Reopen(t, db)
	setup = persistence.NewSetupManagerRepository(db)
	if _, err := setup.GetOperation(ctx, runID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("evaluation operation still present after cleanup: %v", err)
	}
	repository = persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(openScanEnqueueRiver(t, db))
	var trackTitle, recordingTitle string
	if err := db.NewRaw(`SELECT track.title,recording.title FROM release_track placement
		JOIN local_track track ON track.id=placement.track_id
		JOIN local_recording recording ON recording.id=placement.recording_id
		WHERE placement.id=?`, result.ConfirmedSources[0].PositionID).Scan(ctx, &trackTitle, &recordingTitle); err != nil ||
		trackTitle != title || recordingTitle != "New Direct Title" {
		t.Fatalf("materialized exact title and current recording: %q, %q, %v", trackTitle, recordingTitle, err)
	}
	replayed, err := confirm(after.PreviewDigest)
	if err != nil || !reflect.DeepEqual(result, replayed) {
		t.Fatalf("confirmation replay after member became inactive: %+v %v", replayed, err)
	}
	if !detachSource {
		verifyManualAutoPublicationGrant(t, db, request, result.LocalReleaseID, result.ConfirmedSources[0], persistence.MatchingReceiptKindManual)
		return
	}
	snapshot, err := persistence.NewIncomingGroupingRepository(db).MatchingReconcileSnapshot(ctx)
	if err != nil || len(snapshot.Groups) != 1 {
		t.Fatalf("reconcile after work retirement: %+v, %v", snapshot, err)
	}
	active := snapshot.Groups[0]
	if active.Group.ID != fixture.group.ID || !slices.Equal(active.Group.Members, []domain.IncomingMemberID{domain.MediaMember(fixture.memberB)}) || len(active.MemberCaptures) != 1 || len(active.MemberCaptures[domain.MediaMember(fixture.memberB)]) == 0 {
		t.Fatalf("linked member became active after work retirement: %+v", active)
	}
	outcomes, err := setup.ListRecentAutomaticPublicationOutcomes(ctx)
	if err != nil || len(outcomes) != 1 || outcomes[0].State != "blocked" ||
		outcomes[0].Reason != string(persistence.ScanPipelineAutomaticAlbumManualSourceRequired) ||
		outcomes[0].PositionID != result.ConfirmedSources[0].PositionID || outcomes[0].PublicationOperationID != nil {
		t.Fatalf("missing source work did not record exactly one blocked outcome after replay: %+v, %v", outcomes, err)
	}
	var grants int
	if err := db.NewRaw(`SELECT count(*) FROM publication_automatic_album WHERE manual_receipt_request_id=?`,
		request).Scan(ctx, &grants); err != nil || grants != 0 {
		t.Fatalf("missing work queued a publication grant: %d, %v", grants, err)
	}
}
