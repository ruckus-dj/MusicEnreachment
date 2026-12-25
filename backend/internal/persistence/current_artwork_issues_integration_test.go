//go:build integration

package persistence

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type currentArtworkIssueTestRow struct {
	IssueID          uuid.UUID
	ReleaseID        uuid.UUID
	FailedAt         time.Time
	Reason           string
	ApplyOperationID uuid.UUID
}

func TestCurrentArtworkIssuesDeduplicateExactReleasesWithoutScanLimit(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	first, firstEdition := f.release()
	f.failure(first, firstEdition, f.now.Add(-time.Hour), true)
	issue := f.requireIssue(first, true)
	latestApply := f.failure(first, firstEdition, f.now, true)
	latest := f.requireIssue(first, true)
	if latest.IssueID == uuid.Nil || latest.IssueID != issue.IssueID || !latest.FailedAt.Equal(f.now) ||
		latest.Reason != string(ScanPipelineAutomaticAlbumCoverUnavailable) || latest.ApplyOperationID != latestApply {
		t.Fatalf("latest issue = %+v, previous = %+v", latest, issue)
	}
	for range 11 {
		release, edition := f.release()
		f.failure(release, edition, f.now, false)
	}
	issues := f.rows()
	if len(issues) != 12 {
		t.Fatalf("got %d current issues, want all 12 exact releases", len(issues))
	}
	byID := make(map[uuid.UUID]currentArtworkIssueTestRow, len(issues))
	for _, row := range issues {
		byID[row.IssueID] = row
	}
	manager := NewSetupManagerRepository(f.db)
	rows, total, count, err := manager.ListCurrentOperationsWithIssueCount(t.Context(), CurrentOperationsFilter{
		Status: "failed", Kind: "publication",
	})
	if err != nil || len(rows) != len(issues) || total != len(issues) || count != total {
		t.Fatalf("failed publication list = %d rows, total %d, issue count %d, err %v; want %d", len(rows), total, count, err, len(issues))
	}
	for _, row := range rows {
		want, ok := byID[row.ID]
		if !ok || row.Kind != currentArtworkIssueKind || row.Stage != want.Reason || row.DisplayState != "failed" ||
			row.TargetRef == nil || row.TargetRef.Kind != "release" || row.TargetRef.ReleaseID == nil ||
			*row.TargetRef.ReleaseID != want.ReleaseID || row.RiverJobID != nil || row.RetryScheduledAt != nil {
			t.Fatalf("invalid artwork operation projection: %+v, target %+v; want issue %+v", row, row.TargetRef, want)
		}
		delete(byID, row.ID)
	}
	var persisted int
	if err := f.db.NewRaw(`WITH artwork AS (`+currentArtworkIssuesSQL+`)
		SELECT count(*) FROM operation WHERE kind=? OR id IN (SELECT issue_id FROM artwork)`, currentArtworkIssueKind).
		Scan(t.Context(), &persisted); err != nil || persisted != 0 {
		t.Fatalf("synthetic artwork issues have %d persisted operation records, err %v; want none", persisted, err)
	}
}

func TestCurrentArtworkIssuesTrackOnlyNewerOwnedRetry(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	release, edition := f.release()
	originalApply := f.failure(release, edition, f.now, true)
	original := f.requireIssue(release, true)
	track, position := uuid.New(), uuid.New()
	f.exec(`INSERT INTO local_track(id) VALUES (?)`, track)
	f.exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`, position, release, track)
	apply, delivery := uuid.New(), uuid.New()
	group := f.matchingDecision(apply, edition)
	f.exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('publication_auto_complete_albums','true')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	f.exec(`INSERT INTO publication_namespace_state(singleton,output_epoch) VALUES (true,?) ON CONFLICT (singleton) DO NOTHING`, uuid.New())
	args := AutomaticAlbumFirstCoverArgs{ApplyOperationID: apply, Delivery: delivery, ReleaseID: release, EditionID: edition, PositionID: position}
	job := f.coverJob(args, f.now.Add(time.Minute))
	scope := string(mustJSON([]PublicationAutoAlbumPosition{{PositionID: position, WorkIDs: []uuid.UUID{uuid.New()}}}))
	oldDelivery := uuid.New()
	f.exec(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope)
		SELECT ?,?,output_epoch,?,?::jsonb FROM publication_namespace_state WHERE singleton`, apply, oldDelivery, release, scope)
	f.exec(`INSERT INTO publication_automatic_album_cover_demand(apply_operation_id,album_delivery,position_id,edition_id,job_id)
		VALUES (?,?,?,?,?)`, apply, oldDelivery, position, edition, job)
	f.requireIssue(release, true) // Stale delivery.
	f.exec(`UPDATE publication_automatic_album SET album_delivery=? WHERE apply_operation_id=?`, delivery, apply)
	f.exec(`UPDATE river_job SET args=jsonb_set(args,'{edition_id}',to_jsonb(?::text)) WHERE id=?`, uuid.New(), job)
	f.requireIssue(release, true) // Stale edition in job arguments.
	f.exec(`UPDATE river_job SET args=?::jsonb,created_at=? WHERE id=?`, string(mustJSON(args)), f.now.Add(-time.Minute), job)
	f.requireIssue(release, true) // Not newer.
	f.exec(`UPDATE river_job SET created_at=? WHERE id=?`, f.now.Add(time.Minute), job)
	f.requireIssue(release, false) // An exact owned legacy row still suppresses the issue.
	f.exec(`UPDATE river_job SET queue='maintenance' WHERE id=?`, job)
	f.requireIssue(release, true) // Matching arguments on an unrelated queue do not own the retry.
	f.exec(`UPDATE river_job SET queue=? WHERE id=?`, LibraryFirstCoversQueue, job)
	f.requireIssue(release, false) // A new queue delivery has the same exact ownership requirements.
	f.exec(`UPDATE incoming_matching_generation SET committed_current_artist_order=2 WHERE group_id=?`, group)
	f.requireIssue(release, true) // The grant belongs to a superseded calculation.
	f.exec(`UPDATE incoming_matching_generation SET committed_current_artist_order=1 WHERE group_id=?`, group)
	f.exec(`UPDATE river_job SET state='completed',finalized_at=? WHERE id=?`, f.now.Add(2*time.Minute), job)
	f.requireIssue(release, true) // A completed no-op does not prove a usable cover.
	f.exec(`UPDATE river_job SET state='discarded' WHERE id=?`, job)
	f.exec(`DELETE FROM publication_automatic_album WHERE apply_operation_id=?`, apply)
	f.exec(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id,completed_at,failed,artwork_failure_reason,artwork_failure_release_id)
		VALUES (?,?,?,true,?,?)`, apply, job, f.now.Add(2*time.Minute), ScanPipelineAutomaticAlbumCoverUnavailable, release)
	latest := f.requireIssue(release, true)
	if latest.IssueID != original.IssueID || !latest.FailedAt.Equal(f.now.Add(2*time.Minute)) {
		t.Fatalf("retry exhaustion did not update existing issue: %+v -> %+v", original, latest)
	}
	f.exec(`DELETE FROM scan_pipeline_album WHERE apply_operation_id=?`, originalApply)
	f.requireIssue(release, true)
}

func TestCurrentArtworkIssuesRequireCurrentReadiness(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	release, edition := f.release()
	f.failure(release, edition, f.now, false) // Retain stand failures after River history is pruned.
	otherEdition := uuid.New()
	data := []byte("observed image bytes")
	digest := sha256.Sum256(data)
	f.exec(`INSERT INTO release_publication_cover(release_id,mode,pending_generation,pending_bytes,pending_mime,pending_sha256,pending_size)
		VALUES (?,'manual',?,?,'image/png',?,?)`, release, uuid.New(), data, digest[:], len(data))
	f.requireIssue(release, true)
	f.exec(`UPDATE release_publication_cover SET mode='automatic',selected_generation=pending_generation,selected_bytes=pending_bytes,
		selected_mime=pending_mime,selected_sha256=pending_sha256,selected_size=pending_size,
		pending_generation=NULL,pending_bytes=NULL,pending_mime=NULL,pending_sha256=NULL,pending_size=NULL WHERE release_id=?`, release)
	f.exec(`INSERT INTO publication_cover_derivative(original_sha256,transform_version,state,png_bytes,png_sha256,png_size)
		VALUES (?,?,'ready',?,?,?)`, digest[:], PublicationCoverTransformVersion, data, digest[:], len(data))
	f.front(otherEdition, data)
	f.requireIssue(release, true) // Selected derivative does not prove the current provider edition.
	f.front(edition, []byte("a different current front"))
	f.requireIssue(release, true)
	f.exec(`DELETE FROM cover_art_archive_release WHERE release_mbid=?`, edition)
	f.front(edition, data)
	f.requireIssue(release, false)
	f.exec(`DELETE FROM cover_art_archive_release WHERE release_mbid=?`, edition)
	f.requireIssue(release, true) // Unknown provider result is not absence.
	f.exec(`UPDATE release_publication_cover SET mode='manual' WHERE release_id=?`, release)
	f.requireIssue(release, false) // An effective manual cover is authoritative once its derivative is ready.
}

func TestCurrentArtworkIssuesUseExactFailureEditionWhenCaptured(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	release, edition := f.release()
	f.failure(release, uuid.New(), f.now, true)
	f.requireIssue(release, false)
	f.failure(release, edition, f.now.Add(-time.Minute), true)
	if issue := f.requireIssue(release, true); !issue.FailedAt.Equal(f.now.Add(-time.Minute)) {
		t.Fatalf("wrong-edition failure masked a current failure: %+v", issue)
	}
	apply := f.failure(release, uuid.Nil, f.now.Add(time.Minute), false)
	f.matchingDecision(apply, uuid.New())
	if issue := f.requireIssue(release, true); !issue.FailedAt.Equal(f.now.Add(-time.Minute)) {
		t.Fatalf("wrong-edition matching receipt masked a current failure after River pruning: %+v", issue)
	}
}

func TestCurrentArtworkIssuesVerifyNoCoverAndSavedSourceEvidence(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	release, edition := f.release()
	f.failure(release, edition, f.now, true)
	f.exec(`INSERT INTO cover_art_archive_release(release_mbid,front_status,front_checked_at,front_absence_providers,front_error)
		VALUES (?,'absent',now(),'["apple_music","caa"]','temporary failure')`, edition)
	f.requireIssue(release, true)
	f.exec(`UPDATE cover_art_archive_release SET front_error=NULL,front_checked_at=now()-interval '8 days' WHERE release_mbid=?`, edition)
	f.requireIssue(release, true)
	f.exec(`UPDATE cover_art_archive_release SET front_checked_at=now(),front_absence_providers=NULL WHERE release_mbid=?`, edition)
	f.requireIssue(release, true)
	f.exec(`UPDATE cover_art_archive_release SET front_absence_providers='["caa"]' WHERE release_mbid=?`, edition)
	f.requireIssue(release, true)
	f.exec(`UPDATE cover_art_archive_release SET front_absence_providers='["apple_music","caa"]' WHERE release_mbid=?`, edition)
	f.requireIssue(release, false)

	track, variant, metadata, generation := uuid.New(), domain.MediaVariantID{1}, uuid.New(), uuid.New()
	data := []byte("saved source cover")
	digest := sha256.Sum256(data)
	f.exec(`INSERT INTO local_track(id) VALUES (?)`, track)
	f.exec(`WITH fixture_position AS (
		INSERT INTO release_track(release_id,track_id,position) VALUES (?,?,0) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`, release, track)
	f.exec(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,1,now(),'sha256')`, variant)
	f.exec(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,decision_origin)
		VALUES (?,?,?,true,true,'automatic','matching')`, uuid.New(), track, variant)
	f.requireIssue(release, true) // No observation for the selected source.
	f.exec(`INSERT INTO media_metadata_result(id,observed_tags,provenance,observed_at,winning_result_id,applied_operation_id,
		cover_observed,cover_data,cover_mime,cover_sha256,cover_size_bytes)
		VALUES (?,'{}','{}',now(),?,?,true,?,'image/png',?,?)`, metadata, uuid.New(), uuid.New(), data, digest[:], len(data))
	f.exec(`UPDATE track_source SET source_metadata_result_id=? WHERE track_id=?`, metadata, track)
	f.requireIssue(release, true)
	f.exec(`INSERT INTO publication_cover_derivative(original_sha256,transform_version,state,png_bytes,png_sha256,png_size)
		VALUES (?,?,'ready',?,?,?)`, digest[:], PublicationCoverTransformVersion, data, digest[:], len(data))
	decision := AutomaticSourceCoverDecision{Version: 1, EditionMBID: edition, SelectedGeneration: generation,
		MetadataResultID: metadata, CandidateSetSHA256: releaseCoverRankingFactsSHA256([]releaseCoverRankingFact{{
			ID: metadata, SHA256: digest[:], MIME: "image/png", Size: int64(len(data)),
		}}),
	}
	f.exec(`INSERT INTO release_publication_cover(release_id,selected_generation,selected_bytes,selected_mime,selected_sha256,selected_size,automatic_source_cover)
		VALUES (?,?,?,'image/png',?,?,?::jsonb)`, release, generation, data, digest[:], len(data), string(mustJSON(decision)))
	f.requireIssue(release, false)
	f.exec(`UPDATE release_publication_cover SET automatic_source_cover=jsonb_set(automatic_source_cover,'{edition_mbid}',to_jsonb(?::text))
		WHERE release_id=?`, uuid.New(), release)
	f.requireIssue(release, true)
	f.exec(`UPDATE release_publication_cover SET automatic_source_cover=?::jsonb WHERE release_id=?`, string(mustJSON(decision)), release)
	f.exec(`UPDATE media_metadata_result SET cover_size_bytes=cover_size_bytes+1,cover_data=cover_data || '\x00'::bytea WHERE id=?`, metadata)
	f.requireIssue(release, true) // Winner identity and digest alone do not prove the ranking is still current.
}

type currentArtworkIssueFixture struct {
	t        *testing.T
	db       *bun.DB
	provider uuid.UUID
	artist   uuid.UUID
	now      time.Time
}

func newCurrentArtworkIssueFixture(t *testing.T) currentArtworkIssueFixture {
	t.Helper()
	f := currentArtworkIssueFixture{t: t, db: testpostgres.OpenMigratedWithRiver(t), artist: uuid.New(), now: time.Now().UTC().Truncate(time.Microsecond)}
	if err := f.db.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')
		ON CONFLICT (code) DO UPDATE SET code=EXCLUDED.code RETURNING id`, uuid.New()).Scan(t.Context(), &f.provider); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, f.artist)
	return f
}

func (f currentArtworkIssueFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f currentArtworkIssueFixture) rows() []currentArtworkIssueTestRow {
	f.t.Helper()
	var rows []currentArtworkIssueTestRow
	if err := f.db.NewRaw(`WITH current_artwork_issues AS (`+currentArtworkIssuesSQL+`)
		SELECT * FROM current_artwork_issues`).Scan(f.t.Context(), &rows); err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f currentArtworkIssueFixture) requireIssue(release uuid.UUID, want bool) currentArtworkIssueTestRow {
	f.t.Helper()
	var match currentArtworkIssueTestRow
	var count int
	for _, row := range f.rows() {
		if row.ReleaseID == release {
			count++
			match = row
		}
	}
	if count > 1 || (count == 1) != want {
		f.t.Fatalf("found %d issues for release %s; want one: %t", count, release, want)
	}
	return match
}

func (f currentArtworkIssueFixture) release() (uuid.UUID, uuid.UUID) {
	f.t.Helper()
	release, edition, providerRelease := uuid.New(), uuid.New(), uuid.New()
	f.exec(`WITH inserted AS (INSERT INTO local_release(id) VALUES (?) RETURNING id)
		INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
		SELECT id,0,?,'Artist','' FROM inserted`, release, f.artist)
	f.exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Edition')`, providerRelease, f.provider, edition)
	f.exec(testpostgres.ManualBindingSQL("release", 1), f.provider, providerRelease, release)
	return release, edition
}

func (f currentArtworkIssueFixture) failure(release, edition uuid.UUID, when time.Time, retainJob bool) uuid.UUID {
	f.t.Helper()
	apply, delivery := uuid.New(), uuid.New()
	var job int64
	if retainJob {
		job = f.coverJob(AutomaticAlbumFirstCoverArgs{ApplyOperationID: apply, Delivery: delivery,
			ReleaseID: release, EditionID: edition, PositionID: uuid.New()}, when.Add(-time.Minute))
		f.exec(`UPDATE river_job SET state='discarded',finalized_at=? WHERE id=?`, when, job)
	}
	f.exec(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id,completed_at,failed,artwork_failure_reason,artwork_failure_release_id)
		VALUES (?,?,?,true,?,?)`, apply, job, when, ScanPipelineAutomaticAlbumCoverUnavailable, release)
	return apply
}

func (f currentArtworkIssueFixture) matchingDecision(apply, edition uuid.UUID) uuid.UUID {
	f.t.Helper()
	group, run, source := uuid.New(), uuid.New(), uuid.New()
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES
		(?,'matching_evaluation_v1','succeeded','complete','{}',?),
		(?,'matching_apply_v1','succeeded','applied','{}',?)`, run, f.now, apply, f.now)
	f.exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'test','test','test')`, source, f.provider)
	f.exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
		VALUES (?,?,?,?,'{}',1,1,?,'test','succeeded')`, run, run, run.String(), make([]byte, 32), source)
	f.exec(`INSERT INTO incoming_group(id,revision) VALUES (?,'test')`, group)
	f.exec(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation)
		VALUES (?,?,'test',1)`, run, group)
	f.exec(`INSERT INTO incoming_matching_generation(group_id,committed_current_artist_order) VALUES (?,1)`, group)
	f.exec(`INSERT INTO incoming_match_evaluation(group_id,group_revision,groups_revision,grouping_epoch,
		provider_source_id,provider_id,provider_configuration_identity,evaluation_revision,evaluation_evidence,
		fence_version,target_run_id,result_kind,calc_order,current_artist_input)
		VALUES (?,'test','test',1,?,?,'test','test',
			jsonb_build_object('evaluation_decision',jsonb_build_object('outcome','unique',
				'selected_release',jsonb_build_object('provider_release_key',?::text))),
			3,?,'artist_current_v1',1,jsonb_build_object('recovery',false,'release_ids','[]'::jsonb,'active_group_revision','test',
				'target_sha256',repeat('a',64),'effective_graph_sha256',repeat('b',64)))`, group, source, f.provider, edition, run)
	f.exec(`INSERT INTO matching_apply_request(group_id,parent_run_id,evaluation_revision,apply_operation_id,schema_version)
		VALUES (?,?,'test',?,3)`, group, run, apply)
	f.exec(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome) VALUES (?,?,'applied')`, apply, group)
	return group
}

func (f currentArtworkIssueFixture) coverJob(args AutomaticAlbumFirstCoverArgs, when time.Time) int64 {
	f.t.Helper()
	var id int64
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,queue,args,max_attempts,state,created_at)
		VALUES (?,?,?::jsonb,5,'available',?) RETURNING id`, args.Kind(), LibraryReleaseCoversQueue,
		string(mustJSON(args)), when).Scan(f.t.Context(), &id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f currentArtworkIssueFixture) front(edition uuid.UUID, data []byte) {
	f.t.Helper()
	digest := sha256.Sum256(data)
	f.exec(`INSERT INTO cover_art_archive_release(release_mbid,front_status,front_checked_at,front_data,front_sha256,front_mime,front_size_bytes)
		VALUES (?,'present',now(),?,?,'image/png',?)`, edition, data, digest[:], len(data))
}
