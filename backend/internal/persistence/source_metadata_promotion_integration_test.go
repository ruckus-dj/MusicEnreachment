//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	localcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/local"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	localprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/tagencoding"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCanonicalMetadataAfterSHAWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(db)
	client := openScanEnqueueRiver(t, db)
	digest := make([]byte, 32)
	digest[0] = 0xa1
	root := createInventoryRoot(t, ctx, repository, "/srv/metadata-promotion")
	location := insertAnalysisLocation(t, ctx, db, root.ID, "track.flac", 4096, probeMtime())
	establishInventory(t, ctx, db, root)
	work := normalizedWork(t, ctx, repository, root, location,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepMetadata, State: "pending"},
	)
	fixture := newAnalysisStepFixture(t, ctx, db, repository, client, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, false, nil)
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	shaAttempt := fixture.claim(persistence.SourceStepSHA256)
	if _, err := repository.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{
		WorkID: work.ID, OperationID: fixture.operation.ID, OperationAttempt: fixture.operation.Attempt,
		JobID: *fixture.operation.RiverJobID, StepAttempt: shaAttempt, SHA256: digest, CalculatedAt: stamp, Algorithm: "SHA-256",
	}); err != nil {
		t.Fatalf("apply SHA-256: %v", err)
	}
	metadataAttempt := fixture.claim(persistence.SourceStepMetadata)
	const (
		rawArtist      = "ÝîòLinX"
		readableArtist = "ЭотLinX"
		rawAlbum       = "Ìè Ìè Ìè"
		readableAlbum  = "Ми Ми Ми"
	)
	rawTags := map[string][]string{"ARTIST": {rawArtist}, "ALBUM": {rawAlbum}}
	observed, err := json.Marshal(rawTags)
	if err != nil {
		t.Fatal(err)
	}
	result, err := repository.ApplySourceMetadata(ctx, persistence.SourceMetadataApply{
		WorkID: work.ID, OperationID: fixture.operation.ID, OperationAttempt: fixture.operation.Attempt,
		JobID: *fixture.operation.RiverJobID, StepAttempt: metadataAttempt,
		ObservedTags: observed,
		Provenance:   json.RawMessage(`{"reader":"promotion"}`), ObservedAt: stamp,
	})
	if err != nil {
		t.Fatalf("apply canonical metadata: %v", err)
	}
	if !slices.Equal(result.SourceSHA256, digest) {
		t.Fatalf("canonical metadata has digest %x", result.SourceSHA256)
	}
	if len(result.TagEncoding) == 0 {
		t.Fatal("canonical metadata lost the detected encoding overlay")
	}
	var selectedID uuid.UUID
	if err := db.NewRaw(`SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id=? AND step='metadata'`, work.ID).Scan(ctx, &selectedID); err != nil || selectedID != result.ID {
		t.Fatalf("canonical selected ID = %s, %v; want %s", selectedID, err, result.ID)
	}
	var promoted persistence.SourceMetadataResult
	if err := db.NewRaw(`SELECT * FROM media_metadata_result WHERE source_sha256=?`, digest).Scan(ctx, &promoted); err != nil {
		t.Fatalf("read promoted metadata: %v", err)
	}
	if promoted.ID != result.ID || !sameJSON(promoted.ObservedTags, result.ObservedTags) || promoted.WinningResultID != result.ID || !sameJSON(promoted.TagEncoding, result.TagEncoding) || len(promoted.TagEncoding) == 0 {
		t.Fatalf("promoted metadata = %+v; want canonical identity and payload %+v", promoted, result)
	}
	if err := db.NewRaw(`SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id=? AND step='metadata'`, work.ID).Scan(ctx, &selectedID); err != nil || selectedID != result.ID {
		t.Fatalf("promoted selection = %s, %v; want %s", selectedID, err, result.ID)
	}

	if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, fixture.operation.ID, "succeeded", "metadata", ""); err != nil {
		t.Fatal(err)
	}
	if err := persistence.NewSetupManagerRepository(db).DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result SET applied_operation_id=NULL WHERE id=?`, result.ID); err != nil {
		t.Fatal(err)
	}
	seedMatchingAudio(t, db, work.ID)
	grouping := persistence.NewIncomingGroupingRepository(db)
	groups := service.NewIncomingGroups(grouping)
	if err := groups.RefreshIfNeeded(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := groups.Snapshot(ctx)
	if err != nil || len(snapshot.Groups) != 1 {
		t.Fatalf("expected one visible group: %+v, %v", snapshot, err)
	}
	group := snapshot.Groups[0]
	assertMatchingTags := func(stage, artist, album string, withoutReport bool) {
		t.Helper()
		view, err := groups.Snapshot(ctx)
		if err != nil || len(view.Groups) != 1 || len(view.Files) != 1 ||
			view.Groups[0].ID != group.ID || view.Groups[0].Revision != group.Revision {
			t.Fatalf("%s: encoding repair changed grouping: %+v, %v", stage, view, err)
		}
		regrouped, err := service.GroupIncomingFiles(view.Files)
		if err != nil || len(regrouped) != 1 || regrouped[0].ID != group.ID {
			t.Fatalf("%s: encoding repair changed the computed group key: %+v, %v", stage, regrouped, err)
		}
		captures, err := grouping.CurrentCaptures(ctx)
		if err != nil || len(captures) != 1 {
			t.Fatalf("%s: expected one current capture: %v", stage, err)
		}
		file := view.Files[0]
		if withoutReport {
			// Compare the same observation before any repair was saved.
			captures[0].TagEncoding = nil
			file.DisplayTags = nil
		}
		want := map[string][]string{"ARTIST": {artist}, "ALBUM": {album}}
		display := file.DisplayTags
		if display == nil {
			display = file.Tags
		}
		if !reflect.DeepEqual(display, want) ||
			!reflect.DeepEqual(file.Tags, rawTags) || !sameJSON(captures[0].Tags, observed) {
			t.Fatalf("%s: display = %v, original = %v", stage, display, file.Tags)
		}

		reconcile, err := grouping.MatchingReconcileSnapshot(ctx)
		if err != nil || len(reconcile.Groups) != 1 {
			t.Fatalf("%s: expected one reconciliation group: %v", stage, err)
		}
		if withoutReport {
			reconcile.Groups[0].MemberCaptures[captures[0].MemberID()] = captures
		}
		plan, err := service.PlanIncomingMatchingReconcile(reconcile)
		if err != nil || len(plan.Artists) != 0 || len(plan.Fallbacks) != 1 || plan.Fallbacks[0].GroupID != group.ID {
			t.Fatalf("%s: expected album-bearing group to defer artist search: %+v, %v", stage, plan, err)
		}
		fallback := plan.Fallbacks
		if len(fallback) != 1 || fallback[0].GroupID != group.ID ||
			len(fallback[0].Plan.Stages) == 0 || fallback[0].Plan.Stages[0].Kind != "album" {
			t.Fatalf("%s: expected album-first fallback: %+v, %v", stage, fallback, err)
		}
		query := fallback[0].Plan.Stages[0].Query
		if !strings.Contains(query, `release:"`+album+`"`) ||
			!strings.Contains(query, `artistname:"`+artist+`"`) ||
			(artist != rawArtist && strings.Contains(query, rawArtist)) ||
			(album != rawAlbum && strings.Contains(query, rawAlbum)) {
			t.Fatalf("%s: album query %q, want album %q and artist %q", stage, query, album, artist)
		}

		members, err := service.MatchingLayoutRetrievalMembers(captures)
		if err != nil || len(members) != 1 {
			t.Fatalf("%s: expected one retrieval member: %v", stage, err)
		}
		retrievalTags, err := tagencoding.CatalogTags(members[0])
		if err != nil || !reflect.DeepEqual(retrievalTags, want) || !sameJSON(members[0].Tags, observed) {
			t.Fatalf("%s: retrieval tags = %v, %v; want %v", stage, retrievalTags, err, want)
		}
		pairs, err := service.BuildLayoutMatchingInputs(context.Background(), captures, persistence.ProviderMatchingSnapshot{
			Releases: []catalogdb.MatchingRelease{{
				ProviderKey: "edition", Name: readableAlbum,
				Credits: []catalogdb.MatchingReleaseCredit{{Name: readableArtist}},
				Tracks:  []catalogdb.MatchingReleaseTrack{{RecordingTitle: "Track"}},
			}},
		}, matching.TrialThreshold)
		if err != nil || len(pairs) != 1 {
			t.Fatalf("%s: expected one scoring pair: %v", stage, err)
		}
		input := pairs[0].ReleaseScoreInput
		if !slices.Equal(input.ReleaseArtist.Source, want["ARTIST"]) ||
			!slices.Equal(input.ReleaseTitle.Source, want["ALBUM"]) {
			t.Fatalf("%s: scoring tags = %v / %v; want %v", stage, input.ReleaseArtist.Source, input.ReleaseTitle.Source, want)
		}
	}
	assertMatchingTags("raw", rawArtist, rawAlbum, true)
	assertMatchingTags("automatic", readableArtist, rawAlbum, false)

	corrections := persistence.NewIncomingTagEncodingRepository(db)
	preview, err := corrections.Preview(ctx, group.ID)
	if err != nil || len(preview.Members) != 1 || !preview.Members[0].Stored ||
		len(preview.Members[0].Report.Automatic.Entries) != 1 || len(preview.Members[0].Report.Candidates) != 1 {
		t.Fatalf("expected saved automatic repair: %+v, %v", preview, err)
	}
	repair := preview.Members[0].Report.Automatic.Entries[0]
	if repair.Key != "ARTIST" || repair.Original != rawArtist || repair.Replacement != readableArtist {
		t.Fatalf("expected automatic repair of mixed-script artist, got %+v", repair)
	}
	confirmed, err := corrections.Confirm(ctx, group.ID, persistence.IncomingTagEncodingConfirmation{
		Generation: preview.Generation, GroupRevision: preview.GroupRevision,
		Digest: preview.Digest, CorrectionRevision: preview.CorrectionRevision,
		Members: []persistence.IncomingTagEncodingCorrection{{
			VariantID: preview.Members[0].VariantID, MetadataResultID: selectedID, CandidateIndexes: []int{0},
		}},
	})
	if err != nil {
		t.Fatalf("confirm encoding candidate: %v", err)
	}
	assertMatchingTags("confirmed", readableArtist, readableAlbum, false)
	undo := persistence.IncomingTagEncodingConfirmation{
		Generation: confirmed.Generation, GroupRevision: confirmed.GroupRevision,
		Digest: confirmed.Digest, CorrectionRevision: confirmed.CorrectionRevision,
		Members: []persistence.IncomingTagEncodingCorrection{{
			VariantID: preview.Members[0].VariantID, MetadataResultID: selectedID, Undo: true,
		}},
	}
	requestGeneration := func() int64 {
		t.Helper()
		var generation int64
		if err := db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, group.ID).Scan(ctx, &generation); err != nil {
			t.Fatal(err)
		}
		return generation
	}
	// Model the persisted composition after a split and the authority
	// left by an unlinked manual match. Use the actual return and ACK.
	if _, err := db.ExecContext(ctx, `UPDATE incoming_group SET manual=true WHERE id=?`, group.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, group.ID); err != nil {
		t.Fatal(err)
	}
	previous := requestGeneration()
	returned, err := persistence.NewIncomingMatchCandidateRepository(db).ReturnIncomingGroupMatchingToAutomatic(ctx, group.ID, group.Revision, 1, uuid.New())
	if err != nil || returned.RequestedGeneration != previous+1 || returned.AuthorityRevision != 2 {
		t.Fatalf("return corrected group: %+v %v", returned, err)
	}
	if err := repository.AcknowledgeCurrentRequest(ctx, group.ID, returned.RequestedGeneration); err != nil {
		t.Fatal(err)
	}
	// Drive the registered jobs through the worker. A settled generation must
	// consume a periodic Local miss and a subsequent edit independently.
	cache := persistence.NewProviderCacheRepository(db)
	candidates := persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(client)
	calculator := service.NewMatchingLocalCatalogSnapshotService(localcatalog.Catalog{
		Repository: persistence.NewMatchingLocalCatalogRepository(db),
	})
	reconcile := service.NewIncomingMatchingReconciliation(groups, grouping, currentFallbackProviderFixture{},
		persistence.NewSetupManagerRepository(db), client, repository).WithLocalFallback(candidates, calculator)
	worker := jobs.NewIncomingMatchingReconcileWorker(repository, reconcile)
	deliver := func(scheduled bool) time.Time {
		t.Helper()
		requests, err := repository.ReadPendingCurrentRequests(ctx)
		if err != nil || len(requests) != 1 || requests[0].GroupID != group.ID || !requests[0].LocalOnly ||
			requests[0].RequestedGeneration != returned.RequestedGeneration ||
			(requests[0].ScheduledCatalog == "local") != scheduled || (requests[0].ScheduledSearchID != uuid.Nil) != scheduled {
			t.Fatalf("returned group scheduled=%t: %+v, %v", scheduled, requests, err)
		}
		if err := repository.DispatchNewMatchingReconciliations(ctx, client); err != nil {
			t.Fatal(err)
		}
		var event uuid.UUID
		var job int64
		if err := db.NewRaw(`SELECT id,registered_job_id FROM incoming_matching_reconcile_event
			WHERE reason='current' AND state='dispatched'`).Scan(ctx, &event, &job); err != nil {
			t.Fatal(err)
		}
		if err := worker.Work(ctx, &river.Job[persistence.IncomingMatchingReconcileJobArgs]{
			JobRow: &rivertype.JobRow{ID: job, Attempt: 1}, Args: persistence.IncomingMatchingReconcileJobArgs{EventID: event},
		}); err != nil {
			t.Fatal(err)
		}
		var success time.Time
		if err := db.NewRaw(`SELECT s.last_success_at FROM catalog_search_schedule s
			JOIN incoming_matching_generation m USING(group_id)
			JOIN incoming_matching_reconcile_event e ON e.id=? AND e.state='done'
			WHERE s.group_id=? AND s.code='local' AND s.delivery_id IS NULL AND s.retry_after IS NULL
			AND m.requested_generation=? AND m.reconciled_generation=m.requested_generation
			AND m.pending_local_editions='{}' AND m.current_run_id IS NULL AND m.catalog_apply_receipt IS NULL
			AND m.failed_local_comparisons='{}' AND m.local_catalog_result->>'generation'=m.requested_generation::text
			AND m.local_catalog_result#>>'{evidence,evaluation_decision,outcome}'='infeasible'`,
			event, group.ID, returned.RequestedGeneration).Scan(ctx, &success); err != nil || success.IsZero() {
			t.Fatalf("Local delivery scheduled=%t: %v, %v", scheduled, success, err)
		}
		return success
	}
	var tick time.Time
	if err := db.NewRaw(`UPDATE catalog_search_schedule SET first_seen_at=now()-interval '31 days'
		WHERE group_id=? AND code='local' RETURNING now()`, group.ID).Scan(ctx, &tick); err != nil {
		t.Fatal(err)
	}
	if err := cache.ScheduleIncomingCatalogSearch(ctx, "local", nil, tick); err != nil {
		t.Fatal(err)
	}
	checked := deliver(true)
	native := persistence.NewLocalProviderRepository(db, localprovider.NewRepository(db))
	if err := native.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		artist, err := native.Save(ctx, tx, persistence.LocalProviderItem{Kind: "artist", Name: "ZZZZ"}, true)
		if err != nil {
			return err
		}
		credits := []catalogdb.Credit{{ArtistID: artist, Name: "ZZZZ"}}
		recording, err := native.Save(ctx, tx, persistence.LocalProviderItem{Kind: "recording", Title: "ZZZZ", Credits: credits}, true)
		if err != nil {
			return err
		}
		_, err = native.Save(ctx, tx, persistence.LocalProviderItem{Kind: "release", Title: "ZZZZ", Credits: credits,
			Tracks: []persistence.LocalProviderTrack{{ID: uuid.New(), RecordingID: recording}}}, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !deliver(false).Equal(checked) {
		t.Fatal("Local edit advanced the periodic search clock")
	}
	before := requestGeneration()
	other := createInventoryRoot(t, ctx, repository, "/srv/unrelated-encoding-source")
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(?,?)`, int32(0x4d545256), int32(4)); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, `SELECT id FROM source_root WHERE id=? FOR UPDATE`, other.ID); err != nil {
		t.Fatal(err)
	}
	confirmCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	updated, err := corrections.Confirm(confirmCtx, group.ID, undo)
	if err != nil || len(updated.Members) != 1 || !updated.Members[0].Stored ||
		len(updated.Members[0].Report.Automatic.Entries) != 0 ||
		updated.CorrectionRevision == confirmed.CorrectionRevision {
		t.Fatalf("expected saved undo without a repair: %+v, %v", updated, err)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := requestGeneration(); got != before+1 {
		t.Fatalf("one correction requested generation %d, want %d", got, before+1)
	}
	if _, err := corrections.Confirm(ctx, group.ID, undo); !errors.Is(err, persistence.ErrIncomingTagEncodingConflict) {
		t.Fatalf("stale undo must be rejected: %v", err)
	}
	undo.Digest, undo.CorrectionRevision = updated.Digest, updated.CorrectionRevision
	if _, err := corrections.Confirm(ctx, group.ID, undo); err != nil {
		t.Fatalf("validate no-op correction: %v", err)
	}
	if got := requestGeneration(); got != before+1 {
		t.Fatalf("replayed no-op requested generation %d, want %d", got, before+1)
	}
	var raw string
	if err := db.NewRaw(`SELECT observed_tags::text FROM media_metadata_result WHERE id=?`, selectedID).Scan(ctx, &raw); err != nil ||
		!sameJSON(json.RawMessage(raw), result.ObservedTags) {
		t.Fatalf("correction rewrote raw tags: %q, %v", raw, err)
	}
	assertMatchingTags("undo", rawArtist, rawAlbum, false)
	t.Run("losing digestless capture retains its correction", func(t *testing.T) {
		assertLosingDigestlessMetadataCarriesUserRevision(t, db)
	})
}

func assertLosingDigestlessMetadataCarriesUserRevision(t *testing.T, db *bun.DB) {
	t.Helper()
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(db)
	client := openScanEnqueueRiver(t, db)
	digest := make([]byte, 32)
	digest[0] = 0xb2
	root := createInventoryRoot(t, ctx, repository, t.TempDir())
	location := insertAnalysisLocation(t, ctx, db, root.ID, "track.flac", 4096, probeMtime())
	establishInventory(t, ctx, db, root)
	work := normalizedWork(t, ctx, repository, root, location,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepMetadata, State: "pending"},
	)
	fixture := newAnalysisStepFixture(t, ctx, db, repository, client, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, false, nil)
	// Seed a previously selected observation directly. New results require SHA.
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	observed := json.RawMessage(`{"ARTIST":["Same Artist"]}`)
	result := &persistence.SourceMetadataResult{
		ID: uuid.New(), AppliedOperationID: fixture.operation.ID, ObservedTags: observed,
		Provenance: json.RawMessage(`{"reader":"digestless"}`), Properties: json.RawMessage(`{}`), ObservedAt: stamp,
	}
	result.WinningResultID = result.ID
	if _, err := db.NewInsert().Model(result).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',success_metadata_result_id=?,success_reuse_origin='executed',
		execution_operation_id=NULL,execution_operation_attempt=NULL,execution_job_id=NULL,last_operation_id=?
		WHERE work_id=? AND step='metadata'`, result.ID, fixture.operation.ID, work.ID); err != nil {
		t.Fatal(err)
	}
	revision, err := json.Marshal(tagencoding.Report{
		Version:      tagencoding.ReportVersion,
		Automatic:    tagencoding.Overlay{Version: tagencoding.OverlayVersion, Entries: []tagencoding.Entry{}},
		Candidates:   []tagencoding.Candidate{},
		UserRevision: uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("encode explicit tag report: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE media_metadata_result SET tag_encoding=?::jsonb WHERE id=?`, string(revision), result.ID).Exec(ctx); err != nil {
		t.Fatalf("store digestless user revision: %v", err)
	}

	cover := []byte{0x89, 0x50, 0x4e, 0x47}
	coverDigest := sha256.Sum256(cover)
	coverMIME := "image/png"
	coverSize := int64(len(cover))
	canonicalID := uuid.New()
	canonical := &persistence.SourceMetadataResult{
		ID: canonicalID, SourceSHA256: digest, ObservedTags: observed,
		Provenance:    json.RawMessage(`{"reader":"canonical"}`),
		CoverObserved: true, CoverData: cover, CoverMIME: &coverMIME,
		CoverSHA256: coverDigest[:], CoverSizeBytes: &coverSize,
		Properties: json.RawMessage(`{}`), ObservedAt: stamp.Add(time.Second),
		WinningResultID: canonicalID, AppliedOperationID: uuid.New(),
	}
	if _, err := db.NewInsert().Model(canonical).Exec(ctx); err != nil {
		t.Fatalf("insert winning canonical metadata: %v", err)
	}

	// The canonical consumer is on another root. Only the carried user
	// revision changes for it, not the winning capture or its location.
	peer := createInventoryRoot(t, ctx, repository, t.TempDir())
	file := insertAnalysisLocation(t, ctx, db, peer.ID, "peer.flac", 4096, probeMtime())
	establishInventory(t, ctx, db, peer)
	other := normalizedWork(t, ctx, repository, peer, file,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepMetadata, State: "pending"})
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',success_metadata_result_id=?,
		success_reuse_origin='executed',last_operation_id=? WHERE work_id=? AND step='metadata'`, canonicalID, canonical.AppliedOperationID, other.ID); err != nil {
		t.Fatal(err)
	}
	member := domain.MediaMember(domain.MediaVariantID(digest))
	groupID := uuid.New()
	if err := persistence.NewIncomingGroupingRepository(db).Refresh(ctx, func(_ []persistence.IncomingGroupingCapture, groups []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
		return append(groups, persistence.IncomingGroupingGroup{
			ID: groupID, Revision: "consumer", Members: []domain.IncomingMemberID{member},
			Locations: []persistence.IncomingGroupingMemberLocation{{
				VariantID: member, RootID: peer.ID, LocationID: file.ID, WorkID: other.ID,
				ConfiguredPath: other.ConfiguredPath, InventoryPath: other.InventoryPath,
				RelativePath: file.RelativePath, Mtime: file.Mtime, SizeBytes: file.SizeBytes,
			}},
		}), nil
	}); err != nil {
		t.Fatal(err)
	}
	shaAttempt := fixture.claim(persistence.SourceStepSHA256)
	if _, err := repository.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{
		WorkID: work.ID, OperationID: fixture.operation.ID, OperationAttempt: fixture.operation.Attempt,
		JobID: *fixture.operation.RiverJobID, StepAttempt: shaAttempt, SHA256: digest, CalculatedAt: stamp, Algorithm: "SHA-256",
	}); err != nil {
		t.Fatalf("apply SHA-256 for losing digestless metadata: %v", err)
	}
	var requested int64
	if err := db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &requested); err != nil || requested != 2 {
		t.Fatalf("carried correction did not reach other root: %d %v", requested, err)
	}
	var promoted persistence.SourceMetadataResult
	if err := db.NewRaw(`SELECT * FROM media_metadata_result WHERE id=?`, canonicalID).Scan(ctx, &promoted); err != nil {
		t.Fatalf("read winning canonical metadata: %v", err)
	}
	if !sameJSON(promoted.TagEncoding, revision) {
		t.Fatalf("winning canonical tag encoding = %s; want carried %s", promoted.TagEncoding, revision)
	}
	if !sameJSON(promoted.ObservedTags, observed) {
		t.Fatalf("winning canonical observed tags = %s; want %s", promoted.ObservedTags, observed)
	}
	if !promoted.CoverObserved || !sameJSON(promoted.Properties, json.RawMessage(`{}`)) || promoted.CoverSizeBytes == nil || *promoted.CoverSizeBytes != coverSize {
		t.Fatalf("winning canonical facts = %+v; want preserved cover observation", promoted)
	}
	var selectedID uuid.UUID
	if err := db.NewRaw(`SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id=? AND step='metadata'`, work.ID).Scan(ctx, &selectedID); err != nil || selectedID != canonicalID {
		t.Fatalf("selected metadata = %s, %v; want %s", selectedID, err, canonicalID)
	}
	var losingCount int
	if err := db.NewRaw(`SELECT count(*) FROM media_metadata_result WHERE id=?`, result.ID).Scan(ctx, &losingCount); err != nil || losingCount != 0 {
		t.Fatalf("losing digestless row count = %d, %v; want removed", losingCount, err)
	}
}
