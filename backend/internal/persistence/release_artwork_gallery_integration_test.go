//go:build integration

package persistence

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestReleaseArtworkGalleryProjectionPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	ctx := t.Context()
	local, provider := f.bindGalleryRelease(f.mbid, true)
	read := func(id uuid.UUID, want string) ReleaseArtworkGallery {
		t.Helper()
		result, err := f.repo.ReadReleaseArtworkGallery(ctx, id)
		if err != nil || result.ReleaseMBID != f.mbid || result.State != want {
			t.Fatalf("read gallery: %+v, %v; want state %q", result, err, want)
		}
		return result
	}
	if _, err := f.repo.ReadReleaseArtworkGallery(ctx, uuid.New()); !errors.Is(err, ErrLibraryReleaseNotFound) {
		t.Fatalf("unknown release: %v", err)
	}
	read(local, "unlisted")
	if err := f.repo.SaveCoverArtArchiveGalleryCandidates(ctx, f.mbid, nil); err != nil {
		t.Fatal(err)
	}
	read(local, "empty")
	f.initialize(f.start(f.job()), "22", "11", "33")
	read(local, "pending")
	const epoch = int64(9007199254740993)
	f.exec(`INSERT INTO cover_art_original_request_budget(release_mbid,original_id,epoch,state,reason)
		VALUES (?,'22',?,'exhausted','request_limit'), (?,'11',1,'exhausted','private upstream detail')`, f.release, epoch, f.release)
	for _, id := range []string{"22", "11"} {
		prefix := CoverArtArchiveResume{ImageID: id, MIME: "image/png", ETag: `"strong"`, TotalSizeBytes: 20, Data: []byte{1, 2, 3}}
		if err := f.repo.SaveCoverArtArchiveResume(ctx, f.mbid, prefix); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`UPDATE cover_art_archive_resume SET updated_at=now()-interval '48 hours'
		WHERE release_mbid=? AND image_id='11'`, f.release)
	f.exec(`UPDATE cover_art_original_request_budget
		SET representation_mime='image/png', representation_etag='"strong"', representation_total_bytes=20, confirmed_prefix_bytes=10
		WHERE release_mbid=? AND original_id IN ('11','22')`, f.release)
	gallery := read(local, "partial")
	if !gallery.CanRetry || len(gallery.Images) != 3 {
		t.Fatalf("expected actionable all-missing gallery: %+v", gallery)
	}
	fresh, expired, pending := gallery.Images[0], gallery.Images[1], gallery.Images[2]
	if fresh.ImageID != "22" || fresh.State != "exhausted" || fresh.TotalBytes == nil || *fresh.TotalBytes != 20 ||
		fresh.SavedBytes != 3 || fresh.ExhaustedEpoch == nil || *fresh.ExhaustedEpoch != epoch ||
		fresh.Reason == nil || *fresh.Reason != "request_limit" {
		t.Fatalf("fresh checkpoint evidence: %+v", fresh)
	}
	if expired.ImageID != "11" || expired.State != "exhausted" || expired.SavedBytes != 0 ||
		expired.TotalBytes != nil || expired.Reason != nil || pending.ImageID != "33" || pending.State != "pending" {
		t.Fatalf("expired checkpoint exposed historical progress or unsafe reason: expired=%+v pending=%+v", expired, pending)
	}
	for _, noncanonical := range []string{strings.ToUpper(f.mbid), strings.ReplaceAll(f.mbid, "-", "")} {
		other, _ := f.bindGalleryRelease(noncanonical, true)
		got, err := f.repo.ReadReleaseArtworkGallery(ctx, other)
		if err != nil || got.ReleaseMBID != "" || got.State != "unlisted" || got.CanRetry || len(got.Images) != 0 {
			t.Fatalf("non-canonical binding %q aliased canonical evidence: %+v, %v", noncanonical, got, err)
		}
		if _, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, other, f.mbid,
			[]ReleaseArtworkRetryTarget{{ImageID: "22", Epoch: epoch}}); !errors.Is(err, ErrReleaseArtworkGalleryConflict) {
			t.Fatalf("non-canonical binding %q authorized canonical admission: %v", noncanonical, err)
		}
	}
	// Relinking makes a view from the previous edition stale, even if its
	// checkpoint and exhausted budget remain.
	newProvider := uuid.New()
	f.exec(`INSERT INTO provider_release(id,provider_id,provider_key,title)
		SELECT ?, provider_id, ?, 'New edition' FROM provider_release WHERE id=?`, newProvider, uuid.New(), provider)
	f.exec(testpostgres.MoveBindingSQL("release", "", `local_release_id=?`), newProvider, local)
	if _, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid,
		[]ReleaseArtworkRetryTarget{{ImageID: "22", Epoch: epoch}}); !errors.Is(err, ErrReleaseArtworkGalleryConflict) {
		t.Fatalf("stale binding admitted a reset: %v", err)
	}
	f.exec(testpostgres.MoveBindingSQL("release", "", `local_release_id=?`), provider, local)
	// The uppercase legacy binding's live association would pass an
	// edition-wide lookup, but the canonical local release lost its source.
	f.exec(`DELETE FROM track_source WHERE track_id IN (SELECT track_id FROM release_track WHERE release_id=?)`, local)
	if gallery := read(local, "partial"); gallery.CanRetry {
		t.Fatalf("allowed retry using another local release's source: %+v", gallery)
	}
	if _, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid,
		[]ReleaseArtworkRetryTarget{{ImageID: "22", Epoch: epoch}}); !errors.Is(err, ErrReleaseArtworkGalleryConflict) {
		t.Fatalf("admission borrowed source eligibility: %v", err)
	}
	for _, id := range []string{"22", "11", "33"} {
		if err := f.repo.UpsertCoverArtArchiveImage(ctx, f.mbid, id, []byte("valid image"), "image/png"); err != nil {
			t.Fatal(err)
		}
	}
	gallery = read(local, "complete")
	cached := gallery.Images[0]
	if cached.State != "available" || cached.SavedBytes != 11 || cached.TotalBytes == nil || *cached.TotalBytes != 11 ||
		cached.Reason != nil || cached.ExhaustedEpoch != nil || gallery.CanRetry {
		t.Fatalf("cache did not take priority over old budget: %+v", gallery)
	}
}

func TestReleaseArtworkGalleryFailureIsScopedToCurrentClaimAndEpoch(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	ctx := t.Context()
	local, _ := f.bindGalleryRelease(f.mbid, true)
	const id = "11"
	f.initialize(f.start(f.job()), id)
	f.exec(`INSERT INTO cover_art_original_request_budget(release_mbid,original_id,request_count)
		VALUES (?,?,28)`, f.release, id)
	read := func() ReleaseArtworkGalleryImage {
		t.Helper()
		view, err := f.repo.ReadReleaseArtworkGallery(ctx, local)
		if err != nil || len(view.Images) != 1 {
			t.Fatalf("read gallery = %+v, %v", view, err)
		}
		return view.Images[0]
	}
	observed := CoverArtOriginalFailure{Reason: "http_status", Stage: "http_request", HTTPStatus: new(503)}
	settle := func(token uuid.UUID, wantApplied bool) {
		t.Helper()
		applied, err := f.repo.FinishCoverArtOriginalRequestObservedFailure(ctx, f.release, id, token, nil, false, nil, nil, &observed)
		if err != nil || applied != wantApplied {
			t.Fatalf("settled observation = %t, %v, want %t", applied, err, wantApplied)
		}
	}
	// Nullable legacy rows do not turn an old charge into a wire observation.
	if got := read(); got.RequestCount != 28 || got.LastFailure != nil {
		t.Fatalf("legacy budget = %+v", got)
	}
	settle(f.reserve(id), true)
	if got := read(); got.LastFailure == nil || *got.LastFailure.HTTPStatus != 503 || got.RequestCount != 29 {
		t.Fatalf("live settlement = %+v", got)
	}
	redirect := f.reserve(id)
	if got := read(); got.LastFailure != nil {
		t.Fatalf("active claim borrowed an earlier observation: %+v", got)
	}
	if err := f.repo.FinishCoverArtOriginalRequest(ctx, f.release, id, redirect, CoverArtOriginalRequestRedirect); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.LastFailure == nil || got.RequestCount != 29 {
		t.Fatalf("refund altered last consumed debit: %+v", got)
	}
	expired := f.reserve(id)
	f.exec(`UPDATE cover_art_original_request_budget SET claim_expires_at = now()-interval '1 minute'
		WHERE release_mbid=? AND original_id=?`, f.release, id)
	settle(expired, false)
	if got := read(); got.LastFailure != nil {
		t.Fatalf("expired claim leaked earlier or late observation: %+v", got)
	}
	if err := f.repo.ReserveCoverArtOriginalRequest(ctx, f.release, id, uuid.New()); !errors.Is(err, ErrCoverArtOriginalRequestExhausted) {
		t.Fatalf("ambiguous expiry was not charged: %v", err)
	}
	stopped := read()
	if stopped.LastFailure != nil || stopped.Reason == nil || *stopped.Reason != "request_limit" || stopped.RequestCount != 30 {
		t.Fatalf("expiry fabricated a failure or changed the stop reason: %+v", stopped)
	}
	accepted, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid, []ReleaseArtworkRetryTarget{{id, 1}})
	if err != nil || !slices.Equal(accepted, []ReleaseArtworkRetryTarget{{id, 2}}) {
		t.Fatalf("retry admission = %+v, %v", accepted, err)
	}
	settle(expired, false)
	if got := read(); got.LastFailure != nil || got.RequestCount != 0 || got.State != "pending" {
		t.Fatalf("new epoch leaked a previous observation: %+v", got)
	}
	settle(f.reserve(id), true)
	token := f.reserve(id)
	applied, err := f.repo.SaveClaimedCoverArtArchiveImageData(ctx, f.release, id, token, []byte("valid image"), "image/png", nil)
	if err != nil || !applied {
		t.Fatalf("successful settlement = %t, %v", applied, err)
	}
	var cleared bool
	if err := f.db.NewRaw(`SELECT last_failure_reason IS NULL FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id=?`,
		f.release, id).Scan(ctx, &cleared); err != nil || !cleared {
		t.Fatalf("success retained an old observation: %t, %v", cleared, err)
	}
}

func TestReleaseArtworkGalleryRetryAtomicPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	ctx := t.Context()
	local, _ := f.bindGalleryRelease(f.mbid, true)
	ordinary := f.start(f.job())
	f.initialize(ordinary, "11", "22", "33", "44")
	f.selectImage(ordinary, "11")
	prefix := CoverArtArchiveResume{ImageID: "11", MIME: "image/png", ETag: `"strong"`, TotalSizeBytes: 20, Data: []byte{1, 2, 3}}
	if err := f.repo.SaveCoverArtArchiveResume(ctx, f.mbid, prefix); err != nil {
		t.Fatal(err)
	}
	before, found, err := f.repo.ReadCoverArtArchiveResume(ctx, f.mbid, "11", prefix.MIME)
	if err != nil || !found {
		t.Fatalf("read checkpoint: %+v, %t, %v", before, found, err)
	}
	old := f.reserve("11")
	f.reserve("22") // Live claim cannot be reset.
	f.reserve("33")
	const observedEpoch int64 = 9007199254740993 // Not exactly representable in a JS number.
	f.exec(`UPDATE cover_art_original_request_budget SET state='exhausted', request_count=30, no_progress_streak=5,
		claim_expires_at=NULL, retry_at=now()+interval '1 minute', reason='request_limit'
		WHERE release_mbid=? AND original_id IN ('11','33')`, f.release)
	f.exec(`UPDATE cover_art_original_request_budget SET epoch=?, last_failure_reason='http_deadline',
		last_failure_stage='processing_response', last_failure_http_status=206
		WHERE release_mbid=? AND original_id='11'`, observedEpoch, f.release)
	if err := f.repo.UpsertCoverArtArchiveImage(ctx, f.mbid, "33", []byte("valid image"), "image/png"); err != nil {
		t.Fatal(err)
	}
	targets := []ReleaseArtworkRetryTarget{{"11", observedEpoch - 1}, {"11", observedEpoch}, {"22", 1}, {"33", 1}, {"44", 1}, {"99", 1}}
	checkBudget := func(epoch int64, count, streak int, state string, cleared bool) {
		t.Helper()
		var gotEpoch, highWater int64
		var gotCount, gotStreak int
		var gotState string
		var gotCleared bool
		err := f.db.NewRaw(`SELECT b.epoch, b.request_count, b.no_progress_streak, b.state,
			b.claim_token IS NULL AND b.claim_expires_at IS NULL AND b.retry_at IS NULL AND b.reason IS NULL
			AND b.last_failure_reason IS NULL AND b.last_failure_stage IS NULL AND b.last_failure_http_status IS NULL,
			p.confirmed_prefix_bytes
			FROM cover_art_original_request_budget b JOIN cover_art_original_request_progress p USING (release_mbid, original_id)
			WHERE b.release_mbid=? AND b.original_id='11'`, f.release).
			Scan(ctx, &gotEpoch, &gotCount, &gotStreak, &gotState, &gotCleared, &highWater)
		if err != nil || gotEpoch != epoch || gotCount != count || gotStreak != streak || gotState != state ||
			gotCleared != cleared || highWater != int64(len(prefix.Data)) {
			t.Fatalf("budget epoch=%d count=%d streak=%d state=%s cleared=%t high-water=%d error=%v",
				gotEpoch, gotCount, gotStreak, gotState, gotCleared, highWater, err)
		}
	}
	fault := errors.New("stop after River insert")
	if got, err := f.repo.RetryReleaseArtworkGallery(ctx, failAfterArtistPhotoInsert{RiverInserter: f.client, err: fault},
		local, f.mbid, targets); got != nil || !errors.Is(err, fault) {
		t.Fatalf("rollback: %+v, %v", got, err)
	}
	checkBudget(observedEpoch, 30, 5, "exhausted", false)
	var leaked bool
	if err := f.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM river_job WHERE args->>'release_mbid'=? AND jsonb_exists(args, 'gallery_retry')
	)`, f.mbid).Scan(ctx, &leaked); err != nil || leaked {
		t.Fatalf("rollback leaked a River job: %t, %v", leaked, err)
	}
	type result struct {
		admitted []ReleaseArtworkRetryTarget
		err      error
	}
	begin, results := make(chan struct{}), make(chan result, 2)
	for range 2 {
		go func() {
			<-begin
			admitted, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid, targets)
			results <- result{admitted, err}
		}()
	}
	close(begin)
	var all []ReleaseArtworkRetryTarget
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		all = append(all, got.admitted...)
	}
	if want := []ReleaseArtworkRetryTarget{{"11", observedEpoch + 1}}; !slices.Equal(all, want) {
		t.Fatalf("duplicate clicks reset anything but the exact exhausted target once: %+v", all)
	}
	checkBudget(observedEpoch+1, 0, 0, "pending", true)
	after, found, err := f.repo.ReadCoverArtArchiveResume(ctx, f.mbid, "11", prefix.MIME)
	if err != nil || !found || after.Generation != before.Generation || !after.UpdatedAt.Equal(before.UpdatedAt) ||
		!slices.Equal(after.Data, before.Data) {
		t.Fatalf("reset mutated the checkpoint: %+v, %t, %v", after, found, err)
	}

	batch := f.start(f.batchJob())
	f.selectImage(batch, "11")
	selected := OnSelectedReleaseArtworkTurn(ctx, batch, "11")
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "11", old); !errors.Is(err, ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("spent token was admitted after reset: %v", err)
	}
	token := f.reserve("11") // Ordinary activity shares the exact ledger.
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "11", uuid.New()); !errors.Is(err, ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("batch could overlap an active original claim: %v", err)
	}
	if err := f.repo.FinishCoverArtOriginalRequest(ctx, f.release, "11", old, CoverArtOriginalRequestNotDispatched); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "11", uuid.New()); !errors.Is(err, ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("old callback changed the new claimant: %v", err)
	}
	if err := f.repo.FinishCoverArtOriginalRequest(ctx, f.release, "11", token, CoverArtOriginalRequestNotDispatched); err != nil {
		t.Fatal(err)
	}
	turn, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, batch, "11")
	if err != nil || turn.Image == nil || turn.Image.ID != "11" {
		t.Fatalf("continuation escaped accepted scope: %+v, %v", turn, err)
	}
	f.exec(`DELETE FROM river_job WHERE id IN (?,?)`, batch.JobID, ordinary.JobID)
	if err := f.repo.EnqueueReleaseArtwork(ctx, f.client, LibraryEditionArtworkArgs{ReleaseMBID: f.mbid}, ReleaseArtworkInsertOpts(4)); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.RecoverLibraryArtworkDeliveries(ctx, batch.JobID, f.client); err != nil {
		t.Fatal(err)
	}
	replacement := f.batchJob()
	if replacement == batch.JobID {
		t.Fatal("missing explicit job was not replaced")
	}
	var cursor int
	var args []byte
	err = f.db.NewRaw(`SELECT d.gallery_cursor, j.args::text FROM library_artwork_delivery d JOIN river_job j ON j.id=d.river_job_id
		WHERE j.id=?`, replacement).Scan(ctx, &cursor, &args)
	var decoded LibraryEditionArtworkArgs
	if err != nil || json.Unmarshal(args, &decoded) != nil || cursor != 0 || !slices.Equal(decoded.GalleryRetry, all) ||
		decoded.FrontOnly || decoded.GalleryRetryReleaseID == nil || *decoded.GalleryRetryReleaseID != local {
		t.Fatalf("replacement lost exact batch handoff: cursor %d args=%s error=%v", cursor, args, err)
	}
	// If another epoch is exhausted before the original batch finishes, an
	// old click still cannot reset it. A fresh click must not inherit that
	// older batch's missing-job cursor, even for the same numbered image.
	f.exec(`DELETE FROM river_job WHERE id=?`, replacement)
	f.exec(`UPDATE cover_art_original_request_budget SET state='exhausted'
		WHERE release_mbid=? AND original_id='11'`, f.release)
	if accepted, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid,
		[]ReleaseArtworkRetryTarget{{"11", observedEpoch}}); err != nil || len(accepted) != 0 {
		t.Fatalf("old click reset a re-exhausted newer epoch: %+v, %v", accepted, err)
	}
	accepted, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid, all)
	if want := []ReleaseArtworkRetryTarget{{"11", observedEpoch + 2}}; err != nil || !slices.Equal(accepted, want) {
		t.Fatalf("fresh click did not reset the current exhausted epoch: %+v, %v", accepted, err)
	}
	newBatch := f.batchJob()
	if err := f.db.NewRaw(`SELECT gallery_cursor FROM library_artwork_delivery WHERE river_job_id=?`, newBatch).
		Scan(ctx, &cursor); err != nil || cursor != -1 {
		t.Fatalf("new epoch inherited old batch cursor: %d, %v", cursor, err)
	}
	if err := f.repo.RecoverLibraryArtworkDeliveries(ctx, replacement, f.client); err != nil {
		t.Fatal(err)
	}
	var oldBatch int64
	if err := f.db.NewRaw(`SELECT id FROM river_job WHERE args->>'release_mbid'=?
		AND jsonb_exists(args, 'gallery_retry') AND id<>?`, f.mbid, newBatch).Scan(ctx, &oldBatch); err != nil {
		t.Fatalf("new admission absorbed the old delivery: %v", err)
	}
	oldTurn, err := f.repo.ReadReleaseArtworkTurn(ctx, f.mbid, f.start(oldBatch))
	if err != nil || !oldTurn.Done || oldTurn.Image != nil || oldTurn.Complete {
		t.Fatalf("recovered batch selected a superseding epoch: %+v, %v", oldTurn, err)
	}
}

func TestReleaseArtworkGalleryRetrySelectionPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	ctx := t.Context()
	local, _ := f.bindGalleryRelease(f.mbid, true)
	ordinary := f.start(f.job())
	f.initialize(ordinary, "11", "22", "33")
	f.exec(`INSERT INTO cover_art_original_request_budget(release_mbid,original_id,state)
		VALUES (?,'11','exhausted'), (?,'22','exhausted'), (?,'33','exhausted')`, f.release, f.release, f.release)
	accepted, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid,
		[]ReleaseArtworkRetryTarget{{"22", 1}, {"11", 1}, {"33", 1}})
	if want := []ReleaseArtworkRetryTarget{{"11", 2}, {"22", 2}, {"33", 2}}; err != nil || !slices.Equal(accepted, want) {
		t.Fatalf("admission did not use listed order: %+v, %v", accepted, err)
	}
	batch := f.start(f.batchJob())
	f.selectImage(batch, "11")
	if err := f.repo.SaveCoverArtArchiveGalleryCandidates(ctx, f.mbid, []CoverArtArchiveImage{{ID: "22"}, {ID: "33"}, {ID: "99"}}); err != nil {
		t.Fatal(err)
	}
	denyDebit := func(exec ReleaseArtworkExecution, target string) {
		t.Helper()
		ctx := OnSelectedReleaseArtworkTurn(ctx, exec, target)
		if err := f.repo.ReserveCoverArtOriginalRequest(ctx, f.release, target, uuid.New()); !errors.Is(err, ErrReleaseArtworkTargetStale) {
			t.Fatalf("stale target %s obtained a reservation: %v", target, err)
		}
		var count int
		err := f.db.NewRaw(`SELECT b.request_count FROM cover_art_original_request_budget b
			WHERE b.release_mbid=? AND b.original_id=?`, f.release, target).Scan(ctx, &count)
		if err != nil || count != 0 {
			t.Fatalf("stale target %s was debited: %d, %v", target, count, err)
		}
	}
	denyDebit(batch, "11")
	if _, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, batch, "11"); err != nil {
		t.Fatal(err)
	}
	batch = f.start(batch.JobID)
	f.selectImage(batch, "22")
	f.exec(`UPDATE cover_art_original_request_budget SET epoch=epoch+1
		WHERE release_mbid=? AND original_id='22'`, f.release)
	denyDebit(batch, "22")
	if _, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, batch, "22"); err != nil {
		t.Fatal(err)
	}
	batch = f.start(batch.JobID)
	f.selectImage(batch, "33")
	selected := OnSelectedReleaseArtworkTurn(ctx, batch, "33")
	token := uuid.New()
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "33", token); err != nil {
		t.Fatal(err)
	}
	if applied, err := f.repo.SaveClaimedCoverArtArchiveImageData(selected, f.release, "33", token,
		[]byte("valid image"), "image/png", nil); err != nil || !applied {
		t.Fatalf("save current target: %t, %v", applied, err)
	}
	turn, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, batch, "33")
	if err != nil || !turn.Done || turn.Complete || turn.Image != nil {
		t.Fatalf("scoped work escaped its batch or falsely completed the latest listing: %+v, %v", turn, err)
	}
}

func TestReleaseArtworkGalleryRetryParksForExactOwnerPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	client := openPublicationRiver(t, db)
	for _, scenario := range []struct {
		name        string
		selected    bool
		moveBinding bool
		disableCAA  bool
	}{
		{name: "source detached before selection"},
		{name: "source detached after selection", selected: true},
		{name: "owner relinked after selection while another release has the edition", selected: true, moveBinding: true},
		// Only this case changes the database-wide provider policy.
		{name: "CAA disabled before selection", disableCAA: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := seedReleaseArtworkContinuation(t, db, client)
			ctx := t.Context()
			local, originalBinding := f.bindGalleryRelease(f.mbid, true)
			ordinary := f.start(f.job())
			f.initialize(ordinary, "11")
			f.exec(`INSERT INTO cover_art_original_request_budget(release_mbid,original_id,state)
				VALUES (?,'11','exhausted')`, f.release)
			targets := []ReleaseArtworkRetryTarget{{"11", 1}}
			disable := func() {
				f.exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('media_provider_policy','{"covers":["apple_music"]}')
					ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
			}
			enable := func() {
				f.exec(`UPDATE app_setting SET setting_value='{"covers":["caa"]}' WHERE setting_name='media_provider_policy'`)
			}
			if scenario.disableCAA {
				disable()
				if gallery, err := f.repo.ReadReleaseArtworkGallery(ctx, local); err != nil || gallery.CanRetry {
					t.Fatalf("disabled archive offered a retry: %+v, %v", gallery, err)
				}
				if got, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid, targets); got != nil || !errors.Is(err, ErrReleaseArtworkGalleryConflict) {
					t.Fatalf("disabled archive admitted a retry: %+v, %v", got, err)
				}
				enable()
			}
			accepted, err := f.repo.RetryReleaseArtworkGallery(ctx, f.client, local, f.mbid, targets)
			if err != nil || !slices.Equal(accepted, []ReleaseArtworkRetryTarget{{"11", 2}}) {
				t.Fatalf("admit exact batch: %+v, %v", accepted, err)
			}
			batch := f.start(f.batchJob())
			var imageID string
			if scenario.selected {
				imageID = f.selectImage(batch, "11")
			}
			var restore func()
			if scenario.disableCAA {
				disable()
				restore = enable
			} else if scenario.moveBinding {
				other, otherBinding := f.bindGalleryRelease(uuid.NewString(), true)
				f.exec(`DELETE FROM provider_local_release WHERE local_release_id=?`, other)
				f.exec(`UPDATE provider_local_release SET local_release_id=? WHERE local_release_id=?`, other, local)
				f.exec(testpostgres.BindingSQL("release", `SELECT provider_id,id,?,'manual',NULL FROM provider_release WHERE id=?`), local, otherBinding)
				eligible, err := f.repo.CoverArtArchiveGalleryEligible(ctx, f.mbid)
				if err != nil || !eligible {
					t.Fatalf("fixture requires edition-wide eligibility even after relink: %t, %v", eligible, err)
				}
				restore = func() {
					f.exec(`DELETE FROM provider_local_release WHERE local_release_id=?`, local)
					f.exec(`UPDATE provider_local_release SET local_release_id=? WHERE provider_release_id=?`, local, originalBinding)
				}
			} else {
				restore = f.detachGallerySource(local)
			}
			if scenario.selected {
				selected := OnSelectedReleaseArtworkTurn(ctx, batch, imageID)
				if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, imageID, uuid.New()); !errors.Is(err, ErrReleaseArtworkRetryIneligible) {
					t.Fatalf("reservation used vanished exact eligibility: %v", err)
				}
			} else {
				turn, err := f.repo.ReadReleaseArtworkTurn(ctx, f.mbid, batch)
				if err != nil || turn.Image != nil || turn.Done || turn.WakeAfter <= 0 {
					t.Fatalf("ineligible batch did not park without selecting: %+v, %v", turn, err)
				}
			}
			var parked ReleaseArtworkTurn
			if scenario.selected {
				if scenario.moveBinding {
					// Even a restoration before the handoff must not consume
					// a turn that the reservation fence refused.
					restore()
					restore = func() {}
				}
				parked, err = f.repo.ParkReleaseArtworkRetry(ctx, f.mbid, batch, imageID)
			} else {
				parked, err = f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, batch, "")
			}
			if err != nil || parked.Image != nil || parked.Done || parked.Complete ||
				parked.WakeAt.IsZero() || parked.WakeAfter <= 0 || parked.WakeAfter > releaseArtworkRetryEligibilityDelay {
				t.Fatalf("ineligible batch did not commit a bounded wake: %+v, %v", parked, err)
			}
			var count, cursor int
			var epoch int64
			var owed, sameWake bool
			err = f.db.NewRaw(`SELECT b.request_count, b.epoch, d.continuation_owed, d.next_wake_at=?, d.gallery_cursor
				FROM cover_art_original_request_budget b CROSS JOIN library_artwork_delivery d
				WHERE b.release_mbid=? AND b.original_id='11' AND d.river_job_id=?`, parked.WakeAt, f.release, batch.JobID).
				Scan(ctx, &count, &epoch, &owed, &sameWake, &cursor)
			if err != nil || count != 0 || epoch != 2 || !owed || !sameWake || cursor != -1 {
				t.Fatalf("park changed epoch/debits or lost handoff: count=%d epoch=%d owed=%t due=%t cursor=%d error=%v",
					count, epoch, owed, sameWake, cursor, err)
			}
			restore()
			f.exec(`UPDATE library_artwork_delivery SET next_wake_at=clock_timestamp()-interval '1 second' WHERE river_job_id=?`, batch.JobID)
			batch = f.start(batch.JobID)
			f.selectImage(batch, "11")
			selected := OnSelectedReleaseArtworkTurn(ctx, batch, "11")
			token := uuid.New()
			if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "11", token); err != nil {
				t.Fatalf("same batch could not resume epoch 2: %v", err)
			}
			// A loss after authorization cannot retract the wire decision, but
			// it must fence terminal cache writes and leave the debit intact.
			f.detachGallerySource(local)
			applied, err := f.repo.SaveClaimedCoverArtArchiveImageData(selected, f.release, "11", token,
				[]byte("valid image"), "image/png", nil)
			if applied || !errors.Is(err, ErrReleaseArtworkRetryIneligible) {
				t.Fatalf("settled after losing its owner: %t, %v", applied, err)
			}
			err = f.db.NewRaw(`SELECT request_count,epoch FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id='11'`, f.release).Scan(ctx, &count, &epoch)
			if err != nil || count != 1 || epoch != 2 {
				t.Fatalf("lost owner changed charged ledger: count=%d epoch=%d error=%v", count, epoch, err)
			}
			if err := f.repo.FinishCoverArtOriginalRequest(selected, f.release, "11", token, CoverArtOriginalRequestRedirect); err != nil {
				t.Fatalf("a verified redirect could not release its own claim: %v", err)
			}
			err = f.db.NewRaw(`SELECT request_count,epoch FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id='11'`, f.release).Scan(ctx, &count, &epoch)
			if err != nil || count != 0 || epoch != 2 {
				t.Fatalf("refund did not restore allowance: count=%d epoch=%d error=%v", count, epoch, err)
			}
		})
	}
}

func (f releaseArtworkContinuationFixture) detachGallerySource(releaseID uuid.UUID) func() {
	f.t.Helper()
	var id uuid.UUID
	var trackID uuid.UUID
	var variantID domain.MediaVariantID
	err := f.db.NewRaw(`DELETE FROM track_source WHERE track_id IN (
		SELECT track_id FROM release_track WHERE release_id=?
	) RETURNING id, track_id, media_variant_id`, releaseID).Scan(f.t.Context(), &id, &trackID, &variantID)
	if err != nil {
		f.t.Fatal(err)
	}
	return func() {
		f.exec(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method)
			VALUES (?,?,?,false,true,'manual')`, id, trackID, variantID)
	}
}

func TestCoverArtArchiveGalleryRequiresBoundSource(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	withoutSource := uuid.NewString()
	f.bindGalleryRelease(f.mbid, true)
	f.bindGalleryRelease(withoutSource, false)
	for key, want := range map[string]bool{f.mbid: true, withoutSource: false, uuid.NewString(): false} {
		if got, err := f.repo.CoverArtArchiveGalleryEligible(t.Context(), key); err != nil || got != want {
			t.Fatalf("gallery eligibility for %s = %t, %v; want %t", key, got, err, want)
		}
	}
}

func (f releaseArtworkContinuationFixture) bindGalleryRelease(key string, withSource bool) (uuid.UUID, uuid.UUID) {
	f.t.Helper()
	local, providerRelease := uuid.New(), uuid.New()
	f.exec(`WITH artist AS (
		INSERT INTO local_artist(id,name) VALUES (?,'Artist') RETURNING id
	), release AS (
		INSERT INTO local_release(id,title) VALUES (?,'Gallery release') RETURNING id
	) INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
		SELECT release.id,0,artist.id,'Artist','' FROM release,artist`, uuid.New(), local)
	f.exec(testpostgres.ResolvedBindingSQL("release", `WITH provider_row AS (
		INSERT INTO provider(id,code) VALUES (?,'musicbrainz') ON CONFLICT (code) DO UPDATE SET code=EXCLUDED.code RETURNING id
	), provider_edition AS (
		INSERT INTO provider_release(id,provider_id,provider_key,title)
		SELECT ?, id, ?, 'Gallery edition' FROM provider_row RETURNING id,provider_id,binding_provider_key
	), binding_destination AS (
		SELECT provider_id,id AS entity_id,?::uuid AS local_id,'manual'::text AS method,
			NULL::text AS decision_origin,binding_provider_key FROM provider_edition
	)`), uuid.New(), providerRelease, key, local)
	if withSource {
		f.exec(`WITH track AS (
			INSERT INTO local_track(id,title) VALUES (?,'Track') RETURNING id
		), position AS (
			INSERT INTO release_track(id,release_id,track_id,position) SELECT ?,?,id,0 FROM track RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM position
			ON CONFLICT (release_id,medium) DO NOTHING
		), variant AS (
			INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256') RETURNING source_sha256 AS id
		) INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method)
			SELECT ?,track.id,variant.id,false,true,'manual' FROM track,variant`,
			uuid.New(), uuid.New(), local, domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), uuid.New())
	}
	return local, providerRelease
}

func (f releaseArtworkContinuationFixture) batchJob() int64 {
	f.t.Helper()
	var ids []int64
	if err := f.db.NewRaw(`SELECT id FROM river_job WHERE args->>'release_mbid'=?
		AND jsonb_exists(args, 'gallery_retry')`, f.mbid).Scan(f.t.Context(), &ids); err != nil || len(ids) != 1 {
		f.t.Fatalf("expected exactly one explicit delivery; ids=%v, error=%v", ids, err)
	}
	return ids[0]
}
