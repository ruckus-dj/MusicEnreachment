//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// This worker-only test recreates a persisted pending apply request, changes
// group authority through the real manual-confirmation and unlink APIs, then
// delivers the old job. It intentionally does not exercise publisher admission.
func TestMatchingApplyWorkerDoesNotOverrideManualUnlinkPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixture := newIncomingMatchFixture(t, ctx, db)
	candidates := persistence.NewIncomingMatchCandidateRepository(db)
	evaluation := fixture.evaluation([]persistence.IncomingMatchCandidate{
		fixture.candidate(fixture.memberA, .95), fixture.candidate(fixture.memberB, .95),
	})
	evaluation.Groups[0].Evidence = matchingApplyEvidence(t, fixture, fixture.trackID)
	keys := make([]persistence.MatchingCanonicalKey, 0, len(fixture.releaseKeys))
	for _, key := range fixture.releaseKeys {
		keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: key})
	}
	canonical, err := persistence.NewProviderCacheRepository(db).ReadCanonicalMatchingData(ctx, persistence.MatchingCanonicalScope{
		ProviderSourceID: fixture.source, ConfigurationIdentity: evaluation.Provider.ConfigurationIdentity,
	}, keys, nil)
	if err != nil || len(canonical.Missing) != 0 {
		t.Fatalf("read fixture canonical dependencies: missing=%v err=%v", canonical.Missing, err)
	}
	evaluation.Groups[0].CanonicalDependencies = &canonical.Dependencies
	if err := candidates.Replace(ctx, evaluation); err != nil {
		t.Fatalf("persist unique matching evaluation: %v", err)
	}
	header, _, err := candidates.Get(ctx, fixture.group.ID)
	if err != nil || header == nil {
		t.Fatalf("read persisted evaluation: header=%+v err=%v", header, err)
	}

	// Manual confirmation consumes a complete typed proposal. Keep the unique
	// automatic decision in the evaluation; only add the fixture's review data.
	var releaseKey, recordingKey string
	if err := db.NewRaw(`SELECT r.provider_key,rec.provider_key FROM provider_release r
		JOIN provider_release_track tr ON tr.provider_id=r.provider_id AND tr.release_id=r.id
		JOIN provider_recording rec ON rec.provider_id=tr.provider_id AND rec.id=tr.recording_id
		WHERE r.id=? AND tr.id=?`, fixture.releaseID, fixture.trackID).Scan(ctx, &releaseKey, &recordingKey); err != nil {
		t.Fatalf("read provider keys for manual proposal: %v", err)
	}
	proposal, err := json.Marshal(map[string]any{
		"version": 1, "group_id": fixture.group.ID,
		"selected_release": map[string]any{"provider_release_id": fixture.releaseID, "release_id": releaseKey, "title": "Fixture Album", "tracklist_complete": true,
			"positions": []any{map[string]any{"track_id": fixture.trackID, "medium": 0, "position": 0, "recording_id": recordingKey, "displayed_number": "1", "title": "Fixture Track"}}},
		"releases": []any{map[string]any{"provider_release_id": fixture.releaseID, "release_id": releaseKey, "title": "Fixture Album", "tracklist_complete": true,
			"positions": []any{map[string]any{"track_id": fixture.trackID, "medium": 0, "position": 0, "recording_id": recordingKey, "displayed_number": "1", "title": "Fixture Track"}}}},
		"files": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var evidence map[string]json.RawMessage
	if err := json.Unmarshal(evaluation.Groups[0].Evidence, &evidence); err != nil {
		t.Fatal(err)
	}
	evidence["review_proposal"] = proposal
	evidenceJSON, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET evaluation_evidence=?::jsonb WHERE group_id=?`, string(evidenceJSON), fixture.group.ID).Exec(ctx); err != nil {
		t.Fatalf("persist review proposal: %v", err)
	}
	assignments := []persistence.MatchingManualAssignment{{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1}}

	// Persist a pending request and its target captured at automatic authority
	// revision zero. This is the worker boundary under test, not full publisher
	// admission.
	setup := persistence.NewSetupManagerRepository(db)
	parentID := uuid.New()
	finishedAt := time.Now().UTC()
	if err := setup.CreateOperation(ctx, &persistence.Operation{ID: parentID, Kind: "matching_evaluation_v1", State: "succeeded", Stage: "complete", InputSnapshot: json.RawMessage(`{}`), FinishedAt: &finishedAt}); err != nil {
		t.Fatalf("create original matching operation: %v", err)
	}
	const executionEpoch = int64(1)
	if _, err := db.NewRaw(`INSERT INTO matching_run(
		id, operation_id, plan_admission_key, plan_digest, immutable_plan, grouping_revision,
		grouping_epoch, provider_source_id, provider_configuration_identity,
		state, execution_epoch
	) SELECT ?, ?, ?, ?, '{}'::jsonb, revision, ?, ?, 'incoming-match-integration', 'succeeded', ? FROM incoming_grouping_state WHERE singleton=true`,
		parentID, parentID, "authority-test-"+parentID.String(), make([]byte, 32), fixture.groupingEpoch, fixture.source, executionEpoch).Exec(ctx); err != nil {
		t.Fatalf("persist original matching run: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation) VALUES (?,?,?,1)`, parentID, fixture.group.ID, fixture.group.Revision).Exec(ctx); err != nil {
		t.Fatalf("persist matching run target: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO incoming_matching_generation(group_id,high_water,current_run_id) VALUES (?,1,?)
		ON CONFLICT (group_id) DO UPDATE SET high_water=1,current_run_id=EXCLUDED.current_run_id`, fixture.group.ID, parentID).Exec(ctx); err != nil {
		t.Fatalf("persist current matching generation: %v", err)
	}
	operationID := uuid.New()
	intent, err := json.Marshal(struct {
		SchemaVersion      int       `json:"schema_version"`
		Mode               string    `json:"mode"`
		ApplyOperationID   uuid.UUID `json:"apply_operation_id"`
		ParentRunID        uuid.UUID `json:"parent_run_id"`
		GroupID            uuid.UUID `json:"group_id"`
		EvaluationRevision string    `json:"evaluation_revision"`
	}{persistence.CurrentArtistApplySchemaVersion, persistence.MatchingArtistCurrentResultKind, operationID, parentID, fixture.group.ID, header.EvaluationRevision})
	if err != nil {
		t.Fatal(err)
	}
	riverClient := openScanEnqueueRiver(t, db)
	operation := &persistence.Operation{ID: operationID, Kind: persistence.MatchingApplyOperationKind, State: "queued", Stage: "queued", InputSnapshot: intent}
	if err := setup.CreateOperationAndEnqueue(ctx, operation, riverClient, persistence.MatchingApplyOperationArgs{OperationID: operationID}, nil); err != nil {
		t.Fatalf("create durable apply operation and delivery: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO matching_apply_request(group_id,parent_run_id,evaluation_revision,apply_operation_id,schema_version)
		VALUES (?,?,?,?,?)`, fixture.group.ID, parentID, header.EvaluationRevision, operationID, persistence.CurrentArtistApplySchemaVersion).Exec(ctx); err != nil {
		t.Fatalf("persist apply request: %v", err)
	}
	jobID := *operation.RiverJobID
	if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID).Exec(ctx); err != nil {
		t.Fatalf("mark apply delivery running: %v", err)
	}

	preview, err := candidates.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments)
	if err != nil {
		t.Fatalf("preview manual confirmation: %v", err)
	}
	requestID := uuid.New()
	var linksBeforeStale int
	if err := db.NewRaw(`SELECT count(*) FROM track_source`).Scan(ctx, &linksBeforeStale); err != nil {
		t.Fatal(err)
	}
	ready, err := persistence.ReadMatchingControl(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_review_stale=true WHERE group_id=?`, fixture.group.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	stale, err := persistence.ReadMatchingControl(ctx, db)
	if err != nil || ready.Equal(stale) {
		t.Fatalf("control missed stale canonical review: %v", err)
	}
	if _, err := candidates.PreviewMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("preview of canonical-stale evaluation: %v", err)
	}
	if _, err := candidates.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, requestID); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("confirmation of canonical-stale evaluation: %v", err)
	}
	var staleReceipts int
	if err := db.NewRaw(`SELECT count(*) FROM manual_matching_receipt WHERE request_id=?`, requestID).Scan(ctx, &staleReceipts); err != nil || staleReceipts != 0 {
		t.Fatalf("canonical-stale confirmation wrote %d receipts: %v", staleReceipts, err)
	}
	var linksAfterStale int
	if err := db.NewRaw(`SELECT count(*) FROM track_source`).Scan(ctx, &linksAfterStale); err != nil || linksAfterStale != linksBeforeStale {
		t.Fatalf("canonical-stale confirmation changed links: before=%d after=%d err=%v", linksBeforeStale, linksAfterStale, err)
	}
	if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_review_stale=false WHERE group_id=?`, fixture.group.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	receipt, err := candidates.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, requestID)
	if err != nil {
		t.Fatalf("confirm manual assignment: %v", err)
	}
	grouping := persistence.NewIncomingGroupingRepository(db)
	groups := service.NewIncomingGroups(grouping)
	active, err := groups.Snapshot(ctx)
	if err != nil || active.Epoch != fixture.groupingEpoch || len(active.Groups) != 1 ||
		active.Groups[0].ID != fixture.group.ID || !slices.Equal(active.Groups[0].Members, []domain.IncomingMemberID{domain.MediaMember(fixture.memberB)}) ||
		active.Groups[0].Revision == fixture.group.Revision {
		t.Fatalf("Incoming after saving one link = %+v err=%v; want only the unmatched member in the original group", active.Groups, err)
	}
	raw, err := grouping.List(ctx)
	if err != nil || len(raw) != 1 || !slices.Equal(raw[0].Members, fixture.group.Members) || raw[0].Revision != fixture.group.Revision {
		t.Fatalf("raw grouping after saving one link = %+v err=%v; want the unchanged partition", raw, err)
	}
	if count, err := groups.Count(ctx); err != nil || count != len(active.Groups) {
		t.Fatalf("Incoming count = %d err=%v; want %d visible group", count, err, len(active.Groups))
	}
	var sourceID domain.MediaVariantID
	if err := db.NewRaw(`SELECT media_variant_id FROM source_work_variant_identity WHERE work_id=?`, fixture.workA).Scan(ctx, &sourceID); err != nil {
		t.Fatal(err)
	}
	var positionID, associationID uuid.UUID
	if err := db.NewRaw(`SELECT rt.id, ts.id
		FROM release_track rt JOIN track_source ts ON ts.track_id=rt.track_id
		WHERE rt.release_id=? AND rt.medium=0 AND rt.position=0 AND ts.media_variant_id=?`,
		receipt.LocalReleaseID, sourceID).Scan(ctx, &positionID, &associationID); err != nil {
		t.Fatalf("read confirmed position and source: %v", err)
	}
	expected := persistence.MatchingConfirmedSource{
		FileMemberID: fixture.memberA, PositionID: positionID,
		TrackSourceID: associationID, MediaVariantID: sourceID,
	}
	if !slices.Equal(receipt.ConfirmedSources, []persistence.MatchingConfirmedSource{expected}) ||
		!slices.Equal(receipt.OmittedMemberIDs, []domain.MediaVariantID{fixture.memberB}) {
		t.Fatalf("manual receipt = %+v; want one exact link and the omitted member", receipt)
	}
	receiptSource := persistence.MatchingReceiptPublicationSource{
		Kind: persistence.MatchingReceiptKindManual, RequestID: requestID, TrackSourceID: associationID,
	}
	if err := setup.ReadMatchingReceiptPublicationSource(ctx, receipt.LocalReleaseID, positionID, sourceID, receiptSource); err != nil {
		t.Fatalf("read manual receipt publication source: %v", err)
	}
	malformed := receiptSource
	malformed.RequestID = uuid.New()
	malformedRow, err := db.NewRaw(`INSERT INTO manual_matching_receipt(request_id,group_id,local_release_id,original_local_release_id,intent_hash,preview_digest,response)
		SELECT ?,group_id,local_release_id,original_local_release_id,intent_hash,preview_digest,response #- '{confirmed_sources,0,file_member_id}'
		FROM manual_matching_receipt WHERE request_id=?`,
		malformed.RequestID, requestID).Exec(ctx)
	if err != nil {
		t.Fatalf("seed malformed copy of saved receipt: %v", err)
	}
	if rows, err := malformedRow.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("seeded %d malformed receipts, err=%v; want one", rows, err)
	}
	if err := setup.ReadMatchingReceiptPublicationSource(ctx, receipt.LocalReleaseID, positionID, sourceID, malformed); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("malformed manual receipt = %v; want publication admission conflict", err)
	}
	foreignRelease := receipt.LocalReleaseID
	foreignRelease[0] ^= 0xff
	if err := setup.ReadMatchingReceiptPublicationSource(ctx, foreignRelease, positionID, sourceID, receiptSource); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("manual selector with foreign release = %v; want publication admission conflict", err)
	}
	foreignSource := receiptSource
	foreignSource.TrackSourceID = uuid.New()
	if err := setup.ReadMatchingReceiptPublicationSource(ctx, receipt.LocalReleaseID, positionID, sourceID, foreignSource); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("foreign manual track source selector = %v; want publication admission conflict", err)
	}
	wrongKind := receiptSource
	wrongKind.Kind = persistence.MatchingReceiptKindLocal
	if err := setup.ReadMatchingReceiptPublicationSource(ctx, receipt.LocalReleaseID, positionID, sourceID, wrongKind); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("Local selector for manual receipt = %v; want publication admission conflict", err)
	}
	var authority persistence.IncomingGroupMatchingAuthority
	if err := db.NewRaw(`SELECT group_id,mode,revision FROM incoming_group_matching_authority WHERE group_id=?`, fixture.group.ID).Scan(ctx, &authority); err != nil {
		t.Fatal(err)
	}
	if authority.Mode != "manual" || authority.Revision != 1 {
		t.Fatalf("manual authority after confirmation = %+v", authority)
	}
	// A replacement work can own the live variant while the saved association
	// still pins metadata that belonged to a retired work.
	detachedMetadataID := uuid.New()
	if _, err := db.NewInsert().Model(&persistence.SourceMetadataResult{
		ID: detachedMetadataID, WinningResultID: detachedMetadataID, ObservedTags: json.RawMessage(`{}`),
		Provenance: json.RawMessage(`{}`), ObservedAt: time.Now().UTC(), AppliedOperationID: uuid.New(),
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE track_source SET source_metadata_result_id=? WHERE id=?`,
		detachedMetadataID, receiptSource.TrackSourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := candidates.UnlinkIncomingGroupMatching(ctx, fixture.group.ID, active.Groups[0].Revision, authority.Revision, []domain.MediaVariantID{sourceID}, uuid.New()); err != nil {
		t.Fatalf("unlink manual association: %v", err)
	}
	assertTrackSourceCount(t, ctx, db, sourceID, 0)
	var retained bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_metadata_result WHERE id=?)`, detachedMetadataID).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("metadata without any reference after unlink: exists=%v err=%v", retained, err)
	}
	restored, err := groups.Snapshot(ctx)
	if err != nil || len(restored.Groups) != 1 || restored.Groups[0].ID != fixture.group.ID ||
		!slices.Equal(restored.Groups[0].Members, fixture.group.Members) || restored.Groups[0].Revision != fixture.group.Revision {
		t.Fatalf("Incoming after unlink = %+v err=%v; want both original members again", restored.Groups, err)
	}
	if err := setup.ReadMatchingReceiptPublicationSource(ctx, receipt.LocalReleaseID, positionID, sourceID, receiptSource); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("unlinked manual association = %v; want publication admission conflict", err)
	}
	replacementSource := receiptSource
	replacementSource.TrackSourceID = uuid.New()
	replacementRow, err := db.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
		SELECT ?,track_id,?,false,true,'manual','{}'::jsonb FROM release_track WHERE id=?`,
		replacementSource.TrackSourceID, sourceID, positionID).Exec(ctx)
	if err != nil {
		t.Fatalf("reattach the same variant with a new association: %v", err)
	}
	if rows, err := replacementRow.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("reattached %d associations, err=%v; want one", rows, err)
	}
	for _, selector := range []persistence.MatchingReceiptPublicationSource{receiptSource, replacementSource} {
		if err := setup.ReadMatchingReceiptPublicationSource(ctx, receipt.LocalReleaseID, positionID, sourceID, selector); !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			t.Fatalf("saved receipt after reattachment = %v; want publication admission conflict", err)
		}
	}
	if _, err := db.NewRaw(`DELETE FROM track_source WHERE id=?`, replacementSource.TrackSourceID).Exec(ctx); err != nil {
		t.Fatalf("remove replacement association before stale job delivery: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET canonical_review_stale=true WHERE group_id=?`, fixture.group.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	replayed, err := candidates.ConfirmMatchingManual(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseID, assignments, preview.PreviewDigest, requestID)
	if err != nil || !slices.Equal(replayed.ConfirmedSources, receipt.ConfirmedSources) {
		t.Fatalf("replay after unlink = %+v, err=%v; want the original receipt", replayed, err)
	}
	// Give the pending delivery an exact current result identity. Its
	// automatic decision predates the manual promotion and unlink.
	input, err := json.Marshal(persistence.CurrentArtistInputV1{
		ReleaseIDs: fixture.releaseKeys, ActiveGroupRevision: fixture.group.Revision,
		TargetSHA256: strings.Repeat("a", 64), EffectiveGraphSHA256: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET result_kind=?, calc_order=nextval('incoming_match_calculation_start_seq'),
		current_artist_input=?::jsonb, fence_version=3, target_run_id=?, provider_fences=NULL,
		provider_snapshot_revision=NULL,cache_key=NULL,cache_revision=NULL,canonical_dependencies=NULL,
		canonical_review_stale=false WHERE group_id=?`,
		persistence.MatchingArtistCurrentResultKind, string(input), parentID, fixture.group.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	type matchingApplyCounts struct {
		LocalArtists, LocalReleases, LocalRecordings, LocalTracks             int
		ProviderArtists, ProviderReleases, ProviderRecordings, ProviderTracks int
		ReleaseTracks, TrackSources                                           int
	}
	persistedCounts := func() matchingApplyCounts {
		t.Helper()
		var counts matchingApplyCounts
		err := db.NewRaw(`SELECT
            (SELECT count(*) FROM local_artist) AS local_artists,
            (SELECT count(*) FROM local_release) AS local_releases,
            (SELECT count(*) FROM local_recording) AS local_recordings,
            (SELECT count(*) FROM local_track) AS local_tracks,
            (SELECT count(*) FROM provider_local_artist WHERE provider_id=?0) AS provider_artists,
            (SELECT count(*) FROM provider_local_release WHERE provider_id=?0) AS provider_releases,
            (SELECT count(*) FROM provider_local_recording WHERE provider_id=?0) AS provider_recordings,
            (SELECT count(*) FROM provider_local_track WHERE provider_id=?0) AS provider_tracks,
            (SELECT count(*) FROM release_track rt JOIN provider_local_release plr ON plr.local_release_id=rt.release_id WHERE plr.provider_id=?0) AS release_tracks,
            (SELECT count(*) FROM track_source ts JOIN provider_local_track plt ON plt.local_track_id=ts.track_id WHERE plt.provider_id=?0) AS track_sources`, fixture.provider).Scan(ctx, &counts)
		if err != nil {
			t.Fatalf("count apply rows: %v", err)
		}
		return counts
	}
	beforeCounts := persistedCounts()
	var linksBefore int
	if err := db.NewRaw(`SELECT count(*) FROM track_source WHERE media_variant_id=?`, sourceID).Scan(ctx, &linksBefore); err != nil || linksBefore != 0 {
		t.Fatalf("manual unlink left %d source links (err=%v), want none", linksBefore, err)
	}
	worker := jobs.NewMatchingApplyWorker(setup, service.NewOperations(setup))
	job := &river.Job[persistence.MatchingApplyOperationArgs]{JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1}, Args: persistence.MatchingApplyOperationArgs{OperationID: operationID}}
	if err := worker.Work(ctx, job); err != nil {
		t.Fatalf("deliver current apply after manual unlink: %v", err)
	}
	completed, err := setup.GetOperation(ctx, operationID)
	if err != nil || completed.State != "succeeded" || completed.Stage != "review_required" {
		t.Fatalf("old apply operation = %+v, err=%v; want review required", completed, err)
	}
	var applyReceipts int
	if err := db.NewRaw(`SELECT count(*) FROM matching_apply_receipt WHERE apply_operation_id=? AND outcome='review_required'`, operationID).Scan(ctx, &applyReceipts); err != nil || applyReceipts != 1 {
		t.Fatalf("apply receipts=%d err=%v, want one review-required receipt", applyReceipts, err)
	}
	var linksAfter int
	if err := db.NewRaw(`SELECT count(*) FROM track_source WHERE media_variant_id=?`, sourceID).Scan(ctx, &linksAfter); err != nil || linksAfter != 0 {
		t.Fatalf("old apply restored %d source links (err=%v), want none", linksAfter, err)
	}
	if afterCounts := persistedCounts(); afterCounts != beforeCounts {
		t.Fatalf("old apply changed materialized counts: before=%+v after=%+v", beforeCounts, afterCounts)
	}

	job.Attempt = 2
	if err := worker.Work(ctx, job); err != nil {
		t.Fatalf("redeliver completed apply: %v", err)
	}
	if replayCounts := persistedCounts(); replayCounts != beforeCounts {
		t.Fatalf("redelivered apply changed materialized counts: before=%+v after=%+v", beforeCounts, replayCounts)
	}
}
