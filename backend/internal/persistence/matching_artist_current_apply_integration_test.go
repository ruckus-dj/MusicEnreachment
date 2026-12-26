//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestApplyCurrentArtistDecisionUsesLiveValuesPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("all assigned", func(t *testing.T) { testCurrentArtistApply(t, false, false) })
	t.Run("unassigned member", func(t *testing.T) { testCurrentArtistApply(t, true, false) })
}

func TestApplyCurrentFallbackDecisionUsesExactRankedEditionPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("all assigned", func(t *testing.T) { testCurrentArtistApply(t, false, true) })
	t.Run("unassigned member", func(t *testing.T) { testCurrentArtistApply(t, true, true) })
}

func testCurrentArtistApply(t *testing.T, partial, fallback bool) {
	t.Helper()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	const firstRecording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const secondRecording = "aaaaaaaa-dddd-4ddd-8ddd-dddddddddddd"
	paths := []string{"album/one.flac", "album/two.flac"}
	if partial || !fallback {
		paths = append(paths, "album/leftover.flac")
	}
	if partial && fallback {
		paths = append(paths, "album/hidden.flac")
	}
	fixture := newIncomingMatchFixtureWithPaths(t, ctx, db, paths)
	repository := persistence.NewIncomingMatchCandidateRepository(db)
	setup := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	evaluation := fixture.evaluation(nil)
	var omitted, hidden domain.MediaVariantID
	if partial || !fallback {
		captures, err := persistence.NewIncomingGroupingRepository(db).CurrentCaptures(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, capture := range captures {
			switch capture.RelativePath {
			case paths[2]:
				omitted = *capture.VariantID
			case "album/hidden.flac":
				hidden = *capture.VariantID
			default:
				continue
			}
			evaluation.Groups[0].Members = append(evaluation.Groups[0].Members, persistence.IncomingMatchMemberFence{
				FileMemberID: *capture.VariantID, WorkID: capture.WorkID,
			})
		}
		if omitted == (domain.MediaVariantID{}) || partial && fallback && hidden == (domain.MediaVariantID{}) {
			t.Fatal("missing leftover fixture capture")
		}
	}
	if err := repository.Replace(ctx, evaluation); err != nil {
		t.Fatalf("replace evaluation: %v", err)
	}
	header, _ := mustIncomingMatchResult(t, ctx, repository, fixture.group.ID)
	releaseKey := fixture.releaseKeys[0]
	lookup := json.RawMessage(`{"id":"` + releaseKey + `","title":"Fixture Album",
		"release-group":{"id":"eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeef","primary-type":"Album"},"artist-credit":[
		{"name":"Fixture Artist","artist":{"id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","name":"Fixture Artist"}}],"media":[{"position":1,
		"track-count":2,"track-offset":0,"tracks":[
			{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","position":1,"title":"Fixture Track","number":"1","recording":{"id":"` + firstRecording + `","title":"Embedded"}},
			{"id":"cccccccc-bbbb-4bbb-8bbb-bbbbbbbbbbbb","position":2,"title":"Second Position","number":"2","recording":{"id":"` + secondRecording + `","title":"Second Embedded"}}]}]}`)
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: lookup}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := cache.BeginRefresh(ctx, fixture.source, "release-lookup:"+releaseKey, evaluation.Provider.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: lookup, Graph: graph}); err != nil {
		t.Fatal(err)
	}
	var secondTrack uuid.UUID
	if err := db.NewRaw(`SELECT track_id FROM provider_source_release_track WHERE provider_source_id=? AND release_id=? AND position=1`,
		fixture.source, fixture.releaseID).Scan(ctx, &secondTrack); err != nil {
		t.Fatal(err)
	}
	decision := service.MatchingEvaluationDecision{
		Version: persistence.MatchingDecisionVersion, GroupID: fixture.group.ID, Outcome: service.MatchingDecisionOutcomeUnique,
		SelectedRelease: &service.MatchingDecisionSelectedRelease{ProviderReleaseID: fixture.releaseID, ProviderReleaseKey: fixture.releaseKeys[0]},
		Assignments: []service.MatchingDecisionAssignment{
			{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1},
			{FileMemberID: fixture.memberB, ProviderTrackID: secondTrack, Medium: 1, Position: 2},
		},
	}
	envelope := map[string]any{"evaluation_decision": decision}
	evidence, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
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
		ReleaseIDs: fixture.releaseKeys, ActiveGroupRevision: fixture.group.Revision,
		TargetSHA256: strings.Repeat("a", 64), EffectiveGraphSHA256: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE incoming_match_evaluation SET result_kind=?, calc_order=nextval('incoming_match_calculation_start_seq'),
		current_artist_input=?::jsonb, fence_version=3, target_run_id=?, provider_fences=NULL,
		provider_snapshot_revision=NULL,cache_key=NULL,cache_revision=NULL,evaluation_evidence=?::jsonb WHERE group_id=?`,
		persistence.MatchingArtistCurrentResultKind, string(input), runID, string(evidence), fixture.group.ID)
	var otherGroup uuid.UUID
	var otherVariant domain.MediaVariantID
	if !partial && !fallback {
		// Model two independently evaluated incoming groups targeting the same
		// provider position, with distinct canonical media variants.
		otherGroup = uuid.New()
		exec(`INSERT INTO incoming_group(id,revision) VALUES (?,'second-group')`, otherGroup)
		exec(`WITH moved AS (
			UPDATE incoming_group_member SET group_id=? WHERE group_id=? AND variant_id=? RETURNING group_id,variant_id)
			UPDATE incoming_group_member_location l SET group_id=m.group_id FROM moved m WHERE l.variant_id=m.variant_id`,
			otherGroup, fixture.group.ID, omitted)
		if err := db.NewRaw(`SELECT identity.media_variant_id FROM incoming_group_location_execution location
			JOIN source_work_variant_identity identity ON identity.work_id=location.work_id WHERE location.group_id=?`, otherGroup).Scan(ctx, &otherVariant); err != nil {
			t.Fatal(err)
		}
		secondDecision := decision
		secondDecision.GroupID = otherGroup
		secondDecision.Assignments = []service.MatchingDecisionAssignment{{FileMemberID: omitted, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1}}
		secondEvidence, err := json.Marshal(map[string]any{"evaluation_decision": secondDecision})
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO incoming_match_evaluation(group_id,group_revision,groups_revision,grouping_epoch,
			provider_source_id,provider_id,provider_configuration_identity,provider_namespace,provider_endpoint,
			evaluation_revision,evaluation_evidence,fence_version,target_run_id,result_kind,calc_order,current_artist_input)
			SELECT ?,'second-group',groups_revision,grouping_epoch,provider_source_id,provider_id,
			provider_configuration_identity,provider_namespace,provider_endpoint,'second-evaluation',?::jsonb,
			fence_version,target_run_id,result_kind,nextval('incoming_match_calculation_start_seq'),
			jsonb_set(current_artist_input,'{active_group_revision}','"second-group"'::jsonb)
			FROM incoming_match_evaluation WHERE group_id=?`, otherGroup, string(secondEvidence), fixture.group.ID)
		exec(`WITH moved AS (
			UPDATE incoming_match_evaluation_member SET group_id=? WHERE group_id=? AND file_member_id=? RETURNING group_id,file_member_id)
			UPDATE incoming_match_evaluation_location l SET group_id=m.group_id FROM moved m
			WHERE l.group_id=? AND l.file_member_id=m.file_member_id`, otherGroup, fixture.group.ID, omitted, fixture.group.ID)
	}
	var fallbackInput persistence.CurrentFallbackInputV1
	setFallbackInput := func() {
		t.Helper()
		wire, err := json.Marshal(fallbackInput)
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE incoming_match_evaluation SET result_kind=?,current_artist_input=NULL,current_fallback_input=?::jsonb WHERE group_id=?`,
			persistence.MatchingFallbackCurrentResultKind, string(wire), fixture.group.ID)
	}
	if fallback {
		index := 0
		fallbackInput = persistence.CurrentFallbackInputV1{
			Completion: "exhausted", ActiveGroupRevision: fixture.group.Revision, TargetSHA256: strings.Repeat("a", 64),
			PlanSHA256: strings.Repeat("b", 64), SelectedStageIndex: &index,
			ScoredStages: []persistence.CurrentFallbackScoredStageV1{
				{StageIndex: 0, RankedReleaseIDs: fixture.releaseKeys, StageFactSHA256: strings.Repeat("c", 64),
					RankInputsSHA256: strings.Repeat("d", 64), EffectiveGraphSHA256: strings.Repeat("e", 64)},
			},
			TerminalInventory: &persistence.CurrentFallbackInventoryV1{StageIndex: 0, ReleaseIDs: fixture.releaseKeys},
		}
		setFallbackInput()
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`DELETE FROM provider_response_cache WHERE provider_source_id=?`, fixture.source)
	// No cache, seal, or phase authorizes the write. Only the current selected
	// layout and effective direct recording data are consumed.
	for _, recording := range []string{firstRecording, secondRecording} {
		exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete)
			VALUES (?,?,'recording',?,'New Direct Title','{"title":"New Direct Title","artist-credit":[]}',
				'{"__direct_recording_lookup":{"authority":3,"fetch_order":2},"artist-credit":{"authority":3,"fetch_order":2},
				"name":{"authority":3,"fetch_order":2},"title":{"authority":3,"fetch_order":2}}',3,2,true)
			ON CONFLICT (provider_source_id,entity_kind,provider_key)
			DO UPDATE SET name=EXCLUDED.name,fields=EXCLUDED.fields,field_evidence=EXCLUDED.field_evidence,complete=true`,
			fixture.source, fixture.provider, recording)
	}
	exec(`DELETE FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, fixture.releaseKeys[1])
	exec(`UPDATE incoming_group SET revision='refreshed-revision' WHERE id=?`, fixture.group.ID)
	mode := persistence.MatchingArtistCurrentResultKind
	if fallback {
		mode = persistence.MatchingFallbackCurrentResultKind
	}
	applyCtx := ctx
	apply := func(revision string) (string, error) {
		return setup.MaterializeCurrentArtistOperationForTest(applyCtx, runID, fixture.group.ID, mode, revision)
	}
	requireReview := func(outcome string, err error) {
		t.Helper()
		if err != nil || outcome != "review_required" {
			t.Fatalf("want review_required, got %q, %v", outcome, err)
		}
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM provider_local_release WHERE provider_id=?`, fixture.provider).Scan(ctx, &count); err != nil || count != 0 {
			t.Fatalf("obsolete apply wrote releases: %d %v", count, err)
		}
	}
	requireReview(apply("obsolete-result"))
	if fallback {
		// The selected MBID is still in the manual terminal inventory, but not
		// an automatic choice in any stage except its exact scored rank scope.
		fallbackInput.ScoredStages[0].RankedReleaseIDs = fixture.releaseKeys[1:]
		setFallbackInput()
		requireReview(apply(header.EvaluationRevision))
		fallbackInput.ScoredStages[0].RankedReleaseIDs = fixture.releaseKeys
		setFallbackInput()
	}
	// A genuinely newer persisted result must survive an old apply attempt.
	exec(`UPDATE incoming_match_evaluation SET evaluation_revision='newer-result' WHERE group_id=?`, fixture.group.ID)
	requireReview(apply(header.EvaluationRevision))
	var revision string
	if err := db.NewRaw(`SELECT evaluation_revision FROM incoming_match_evaluation WHERE group_id=?`, fixture.group.ID).Scan(ctx, &revision); err != nil || revision != "newer-result" {
		t.Fatalf("newer result was overwritten: revision=%q err=%v", revision, err)
	}
	exec(`UPDATE incoming_match_evaluation SET evaluation_revision=? WHERE group_id=?`, header.EvaluationRevision, fixture.group.ID)
	exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, fixture.group.ID)
	requireReview(apply(header.EvaluationRevision))
	// A revision-only change before apply start does not invalidate the current
	// automatic authority. Its lock is held from the new read through commit.
	exec(`UPDATE incoming_group_matching_authority SET mode='automatic',revision=2 WHERE group_id=?`, fixture.group.ID)
	var linkedVariant domain.MediaVariantID
	if err := db.NewRaw(`SELECT identity.media_variant_id FROM incoming_group_location_execution location
		JOIN source_work_variant_identity identity ON identity.work_id=location.work_id
		WHERE location.group_id=? AND location.variant_id=? LIMIT 1`, fixture.group.ID, fixture.memberA).Scan(ctx, &linkedVariant); err != nil {
		t.Fatal(err)
	}
	manualTrack, manualSource := uuid.New(), uuid.New()
	exec(`INSERT INTO local_track(id,title) VALUES (?,'Competing manual track')`, manualTrack)
	exec(`INSERT INTO track_source(id,track_id,media_variant_id,decision_method) VALUES (?,?,?,'manual')`, manualSource, manualTrack, linkedVariant)
	requireReview(apply(header.EvaluationRevision))
	var stillManual bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_source WHERE id=? AND track_id=? AND media_variant_id=? AND decision_method='manual')`,
		manualSource, manualTrack, linkedVariant).Scan(ctx, &stillManual); err != nil || !stillManual {
		t.Fatalf("competing manual attachment was overwritten: exists=%v err=%v", stillManual, err)
	}
	exec(`DELETE FROM track_source WHERE id=?`, manualSource)
	exec(`DELETE FROM local_track WHERE id=?`, manualTrack)
	exec(`UPDATE incoming_group_member SET ready=false WHERE group_id=? AND variant_id=?`, fixture.group.ID, fixture.memberA)
	requireReview(apply(header.EvaluationRevision))
	exec(`UPDATE incoming_group_member SET ready=true WHERE group_id=? AND variant_id=?`, fixture.group.ID, fixture.memberA)
	setSecondPosition := func(position int) {
		exec(`UPDATE provider_source_release_track SET position=? WHERE provider_source_id=? AND track_id=?`, position, fixture.source, secondTrack)
		exec(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{normalized_tracks,1,position}',to_jsonb(?::integer))
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, position, fixture.source, fixture.releaseKeys[0])
	}
	setSecondPosition(2)
	requireReview(apply(header.EvaluationRevision))
	setSecondPosition(1)
	if partial {
		exec(`UPDATE incoming_match_evaluation SET evaluation_evidence=jsonb_set(evaluation_evidence,'{evaluation_decision,version}','1') WHERE group_id=?`, fixture.group.ID)
		requireReview(apply(header.EvaluationRevision))
		exec(`UPDATE incoming_match_evaluation SET evaluation_evidence=?::jsonb WHERE group_id=?`, string(evidence), fixture.group.ID)

		// Abort after attachment to exercise the transaction boundary.
		tables := []string{"local_artist", "local_release", "local_recording", "local_track",
			"provider_local_artist", "provider_local_release", "provider_local_recording", "provider_local_track",
			"release_track", "track_source", "incoming_group", "incoming_group_member", "incoming_group_member_location",
			"incoming_group_matching_authority", "incoming_matching_generation", "incoming_grouping_state", "incoming_matching_reconcile_event",
			"incoming_match_evaluation", "incoming_match_evaluation_member", "incoming_match_evaluation_location",
			"publication_reconciliation_request", "publication_reconciliation_dirty_scope", "scan_pipeline_publication"}
		snapshot := func() map[string]string {
			t.Helper()
			result := make(map[string]string, len(tables))
			for _, table := range tables {
				var value string
				if err := db.NewRaw(fmt.Sprintf(`SELECT COALESCE(jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)::text), '[]'::jsonb)::text FROM %s row_data`, table)).Scan(ctx, &value); err != nil {
					t.Fatalf("snapshot %s: %v", table, err)
				}
				result[table] = value
			}
			return result
		}
		before := snapshot()
		exec(`CREATE FUNCTION test_current_artist_remainder_failure() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF cardinality(NEW.review_member_ids) > 0 THEN
					IF (SELECT count(*) FROM track_source) < 2 THEN
						RAISE EXCEPTION 'remainder reached before source attachments';
					END IF;
					RAISE EXCEPTION 'injected current artist remainder failure';
				END IF;
				RETURN NEW;
			END $$`)
		exec(`CREATE TRIGGER test_current_artist_remainder_failure BEFORE INSERT ON incoming_matching_generation
			FOR EACH ROW EXECUTE FUNCTION test_current_artist_remainder_failure()`)
		if _, err := apply(header.EvaluationRevision); err == nil || !strings.Contains(err.Error(), "injected current artist remainder failure") {
			t.Fatalf("expected injected remainder failure after attachments, got %v", err)
		}
		after := snapshot()
		for _, table := range tables {
			if before[table] != after[table] {
				t.Errorf("failed apply changed %s: before=%s after=%s", table, before[table], after[table])
			}
		}
		exec(`DROP TRIGGER test_current_artist_remainder_failure ON incoming_matching_generation`)
		exec(`DROP FUNCTION test_current_artist_remainder_failure()`)
	}

	captures, err := persistence.NewIncomingGroupingRepository(db).CurrentCaptures(ctx)
	if err != nil {
		t.Fatal(err)
	}
	winners := make(map[domain.MediaVariantID]uuid.UUID)
	for _, capture := range captures {
		if capture.MediaVariantID != nil && capture.CaptureAnalysisID != nil {
			winners[*capture.MediaVariantID] = *capture.CaptureAnalysisID
		}
	}
	var consumers matchingBindingConsumers
	if !partial && !fallback {
		consumers = seedMatchingBindingConsumers(t, db, fixture, false)
		consumers.requireRollback(t, func() error {
			_, err := apply(header.EvaluationRevision)
			return err
		})

		holder, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		if _, err := holder.ExecContext(ctx, `SELECT source_sha256 FROM media_variant WHERE source_sha256=? FOR NO KEY UPDATE`, linkedVariant); err != nil {
			t.Fatal(err)
		}
		blockedCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_, err = setup.MaterializeCurrentArtistOperationForTest(blockedCtx, runID, fixture.group.ID, mode, header.EvaluationRevision)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("apply should wait for the canonical variant even with no track_source link: %v", err)
		}
		if err := holder.Rollback(); err != nil {
			t.Fatal(err)
		}

		root := createInventoryRoot(t, ctx, persistence.NewSourceInventoryRepository(db), "/srv/unrelated-apply-root")
		otherGroup := uuid.New()
		exec(`INSERT INTO incoming_group(id,revision) VALUES (?,'unrelated')`, otherGroup)
		unrelated, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unrelated.Rollback() }()
		if _, err := unrelated.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(?,?)`, int32(0x4d545256), int32(4)); err != nil {
			t.Fatal(err)
		}
		if _, err := unrelated.ExecContext(ctx, `SELECT id FROM source_root WHERE id=? FOR UPDATE`, root.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := unrelated.ExecContext(ctx, `SELECT id FROM incoming_group WHERE id=? FOR NO KEY UPDATE`, otherGroup); err != nil {
			t.Fatal(err)
		}
		currentCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		applyCtx = currentCtx
	}
	if outcome, err := apply(header.EvaluationRevision); err != nil || outcome != "applied" {
		t.Fatalf("apply first group: %q, %v", outcome, err)
	}
	if !partial && !fallback {
		consumers.requireRequests(t, len(decision.Assignments), "automatic_matching")
	}
	var rows []struct {
		Title      string
		Recording  string
		Winner     uuid.UUID
		VariantID  domain.MediaVariantID
		Provenance string
	}
	if err := db.NewRaw(`SELECT t.title,r.title AS recording,s.source_metadata_result_id AS winner,s.media_variant_id AS variant_id,
		r.metadata->'automatic_matching'->'field_evidence'->'title'->>'fetch_order' AS provenance
		FROM provider_local_release release JOIN release_track p ON p.release_id=release.local_release_id
		JOIN local_track t ON t.id=p.track_id JOIN local_recording r ON r.id=p.recording_id
		JOIN track_source s ON s.track_id=p.track_id
		WHERE release.provider_id=? AND release.provider_release_id=? ORDER BY p.position`, fixture.provider, fixture.releaseID).Scan(ctx, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Title != "Fixture Track" || rows[1].Title != "Second Position" {
		t.Fatalf("unexpected materialized positions: %+v", rows)
	}
	for _, row := range rows {
		if row.Recording != "New Direct Title" || winners[row.VariantID] == uuid.Nil || row.Winner != winners[row.VariantID] || row.Provenance != "2" {
			t.Fatalf("current source, recording or provenance was not written: %+v", row)
		}
	}
	if otherGroup != uuid.Nil {
		if linkedVariant == otherVariant || rows[0].VariantID != linkedVariant {
			t.Fatalf("first position and second group must use distinct canonical variants: first=%s second=%s first row=%s", linkedVariant, otherVariant, rows[0].VariantID)
		}
		if outcome, err := setup.MaterializeCurrentArtistOperationForTest(ctx, runID, otherGroup, mode, "second-evaluation"); err != nil || outcome != "applied" {
			t.Fatalf("apply second automatic group to the same position: %q, %v", outcome, err)
		}
		var count int
		if err := db.NewRaw(`SELECT count(DISTINCT s.media_variant_id) FROM provider_local_release release
			JOIN release_track p ON p.release_id=release.local_release_id
			JOIN track_source s ON s.track_id=p.track_id
			WHERE release.provider_id=? AND release.provider_release_id=? AND p.position=0
			AND s.media_variant_id IN (?,?)`, fixture.provider, fixture.releaseID, linkedVariant, otherVariant).Scan(ctx, &count); err != nil || count != 2 {
			t.Fatalf("same position must retain both variant links: count=%d err=%v", count, err)
		}
	}
	if partial {
		// Refreshing an already linked member changes the raw group revision.
		exec(`UPDATE incoming_group SET revision='linked-member-refreshed' WHERE id=?`, fixture.group.ID)
		wantDormant := 2
		if fallback {
			// A separate link hides just one of the two free members.
			exec(`INSERT INTO local_track(id,title) VALUES (?,'Other manual track')`, manualTrack)
			exec(`INSERT INTO track_source(id,track_id,media_variant_id,decision_method)
				SELECT ?,?,media_variant_id,'manual' FROM incoming_group_member_media WHERE group_id=? AND variant_id=?`,
				manualSource, manualTrack, fixture.group.ID, hidden)
			wantDormant++
		}
		activity, err := persistence.ReadIncomingMembershipActivity(ctx, db, fixture.group.ID)
		if err != nil || !activity.ReviewOnly || len(activity.ActiveReady) != 1 || activity.ActiveReady[0] != omitted ||
			len(activity.ActiveLocations) != 1 || activity.ActiveLocations[0].RelativePath != paths[2] || len(activity.DormantMembers) != wantDormant {
			t.Fatalf("unexpected active remainder: %+v err=%v", activity, err)
		}
		if active, err := persistence.NewSourceInventoryRepository(db).CurrentGroupHasActiveMembership(ctx, fixture.group.ID); err != nil || active {
			t.Fatalf("remainder eligible for another automatic search: %v, %v", active, err)
		}
	}
	if fallback {
		verifyCurrentFallbackAutoAlbum(t, db, fixture, runID, header.EvaluationRevision, secondTrack, partial)
	}
}
