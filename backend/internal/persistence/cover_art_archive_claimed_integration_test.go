//go:build integration

package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCoverArtOriginalRequestGuardsCheckpointGeneration(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repository := NewLibraryRepository(db)
	release := uuid.New()
	prefix := CoverArtArchiveResume{ImageID: "42", MIME: "image/png", ETag: `"A"`, TotalSizeBytes: 16, Data: []byte("aaaa")}
	sibling := prefix
	sibling.MIME = "image/jpeg"
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release.String(), sibling))
	siblingWitness := requireCoverArtCheckpoint(t, repository, release, sibling).Witness()
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release.String(), prefix))
	old := requireCoverArtCheckpoint(t, repository, release, prefix).Witness()

	stale, live := uuid.New(), uuid.New()
	requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, prefix.ImageID, stale))
	var siblingHighWater int
	if err := db.NewRaw(`SELECT confirmed_prefix_bytes FROM cover_art_original_request_progress
		WHERE release_mbid=? AND original_id=? AND mime=? AND etag=? AND total_size_bytes=?`,
		release, sibling.ImageID, sibling.MIME, sibling.ETag, sibling.TotalSizeBytes).Scan(ctx, &siblingHighWater); err != nil ||
		siblingHighWater != len(sibling.Data) {
		t.Fatalf("initial budget lost sibling high-water: got %d, err=%v", siblingHighWater, err)
	}
	coverArtTestExec(t, db, `UPDATE cover_art_original_request_budget SET claim_expires_at = clock_timestamp() - interval '1 minute'
		WHERE release_mbid=?`, release)
	requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, prefix.ImageID, live))
	applied, err := repository.FinishCoverArtOriginalRequestFailure(ctx, release, prefix.ImageID, stale, &old, true, nil)
	if err != nil || applied || requireCoverArtCheckpoint(t, repository, release, prefix).Witness() != old {
		t.Fatalf("stale claim changed checkpoint: applied=%v, err=%v", applied, err)
	}

	// A shorter write only refreshes TTL; it must still invalidate the old
	// generation. A delayed failure must neither delete it nor replace its bytes.
	shorter := prefix
	shorter.Data = []byte("a")
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release.String(), shorter))
	refreshed := requireCoverArtCheckpoint(t, repository, release, prefix)
	if refreshed.Generation == old.Generation || !bytes.Equal(refreshed.Data, prefix.Data) {
		t.Fatalf("TTL refresh did not retain bytes with a new generation: %+v", refreshed)
	}
	shorter.ETag = `"B"`
	applied, err = repository.FinishCoverArtOriginalRequestFailure(ctx, release, prefix.ImageID, live, &old, true, &shorter)
	if err != nil || !applied || requireCoverArtCheckpoint(t, repository, release, prefix).Witness() != refreshed.Witness() {
		t.Fatalf("superseded generation changed checkpoint: applied=%v, err=%v", applied, err)
	}

	// Returning to the exact same bytes and representation is not the same
	// generation. A changed representation and recreation cannot re-use it.
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release.String(), shorter))
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release.String(), prefix))
	recreated := requireCoverArtCheckpoint(t, repository, release, prefix).Witness()
	if recreated.Generation == refreshed.Generation {
		t.Fatal("ABA resurrected the old generation")
	}
	refreshedWitness := refreshed.Witness()
	for _, observed := range []*CoverArtArchiveResumeWitness{&refreshedWitness, nil} {
		token := uuid.New()
		requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, prefix.ImageID, token))
		applied, err := repository.FinishCoverArtOriginalRequestFailure(ctx, release, prefix.ImageID, token, observed, true, nil)
		if err != nil || !applied || requireCoverArtCheckpoint(t, repository, release, prefix).Witness() != recreated {
			t.Fatalf("stale or absent evidence changed checkpoint: applied=%v, err=%v", applied, err)
		}
	}

	// An exact invalidation and replacement is atomic, but it does not erase
	// previously saved high-water or affect the sibling key.
	token := uuid.New()
	requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, prefix.ImageID, token))
	shorter.ETag = prefix.ETag
	coverArtTestExec(t, db, `CREATE FUNCTION expire_claim_during_resume_save() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			UPDATE cover_art_original_request_budget SET claim_expires_at=clock_timestamp()-interval '1 second'
			WHERE release_mbid=NEW.release_mbid AND original_id=NEW.image_id;
			RETURN NEW;
		END $$`)
	coverArtTestExec(t, db, `CREATE TRIGGER expire_claim AFTER INSERT ON cover_art_archive_resume
		FOR EACH ROW EXECUTE FUNCTION expire_claim_during_resume_save()`)
	applied, err = repository.FinishCoverArtOriginalRequestFailure(ctx, release, prefix.ImageID, token, &recreated, true, &shorter)
	if err != nil || applied || requireCoverArtCheckpoint(t, repository, release, prefix).Witness() != recreated {
		t.Fatalf("expiry did not roll back invalidation and replacement: applied=%v, err=%v", applied, err)
	}
	coverArtTestExec(t, db, `DROP TRIGGER expire_claim ON cover_art_archive_resume`)
	applied, err = repository.FinishCoverArtOriginalRequestFailure(ctx, release, prefix.ImageID, token, &recreated, true, &shorter)
	if err != nil || !applied {
		t.Fatalf("exact invalidate and replace: applied=%v, err=%v", applied, err)
	}
	replacement := requireCoverArtCheckpoint(t, repository, release, prefix)
	var highWater, misses int
	if err := db.NewRaw(`SELECT confirmed_prefix_bytes, no_progress_streak FROM cover_art_original_request_budget
		WHERE release_mbid=? AND original_id=?`, release, prefix.ImageID).Scan(ctx, &highWater, &misses); err != nil {
		t.Fatal(err)
	}
	if replacement.Generation == recreated.Generation || !bytes.Equal(replacement.Data, shorter.Data) ||
		highWater != len(prefix.Data) || misses != 5 || requireCoverArtCheckpoint(t, repository, release, sibling).Witness() != siblingWitness {
		t.Fatalf("replacement=%+v, high-water=%d, misses=%d; sibling must stay intact", replacement, highWater, misses)
	}
}

func TestCoverArtOriginalRequestClaimedFrontAtomicAcceptance(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	ctx := t.Context()
	edition := seedCoverArtWakeDemand(f)
	repository := NewLibraryRepository(f.db).WithAutomaticFirstCoverWakes(coverArtTestWake{})
	prefix := CoverArtArchiveResume{ImageID: "42", MIME: "image/png", ETag: `"A"`, TotalSizeBytes: 16, Data: []byte("prefix")}
	sibling := prefix
	sibling.MIME = "image/jpeg"
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, edition.String(), sibling))
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, edition.String(), prefix))
	observed := requireCoverArtCheckpoint(t, repository, edition, prefix).Witness()
	token := uuid.New()
	requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, edition, prefix.ImageID, uuid.New()))
	f.exec(`UPDATE cover_art_original_request_budget SET request_count=29, no_progress_streak=4, claim_expires_at=NULL
		WHERE release_mbid=? AND original_id=?`, edition, prefix.ImageID)
	requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, edition, prefix.ImageID, token))

	// Expire the claim after the bytea and wake writes, during checkpoint
	// deletion. The final lease recheck must roll all four writes back.
	f.exec(`CREATE FUNCTION expire_claim_during_resume_delete() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			UPDATE cover_art_original_request_budget SET claim_expires_at=clock_timestamp()-interval '1 second'
			WHERE release_mbid=OLD.release_mbid AND original_id=OLD.image_id;
			RETURN OLD;
		END $$`)
	f.exec(`CREATE TRIGGER expire_claim AFTER DELETE ON cover_art_archive_resume
		FOR EACH ROW EXECUTE FUNCTION expire_claim_during_resume_delete()`)
	full := []byte("full verified image")
	got, err := repository.SaveClaimedCoverArtArchiveFront(ctx, edition, prefix.ImageID, token, full, prefix.MIME, &observed)
	if err != nil || got {
		t.Fatalf("expired during acceptance: applied=%v, err=%v", got, err)
	}
	front, err := repository.ReadCoverArtArchiveFront(ctx, edition.String())
	if err != nil || front.Found || requireCoverArtCheckpoint(t, repository, edition, prefix).Witness() != observed {
		t.Fatalf("expired transaction changed front or prefix: %+v, %v", front, err)
	}
	_, err = repository.ReadCoverArtArchiveImage(ctx, edition.String(), prefix.ImageID)
	if !errors.Is(err, ErrCoverArtArchiveImageNotFound) {
		t.Fatalf("expired transaction saved bytea: %v", err)
	}
	requireCoverArtWakeCount(t, f.db, 0)
	f.exec(`DROP TRIGGER expire_claim ON cover_art_archive_resume`)

	got, err = repository.SaveClaimedCoverArtArchiveFront(ctx, edition, prefix.ImageID, token, full, prefix.MIME, &observed)
	if err != nil || !got {
		t.Fatalf("last allowed acceptance: applied=%v, err=%v", got, err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, edition.String())
	if err != nil || !front.Found || !bytes.Equal(front.Data, full) {
		t.Fatalf("committed front = %+v, %v", front, err)
	}
	var observedStored bool
	if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM cover_art_archive_resume
		WHERE release_mbid=? AND image_id=? AND mime=?)`, edition, prefix.ImageID, prefix.MIME).
		Scan(ctx, &observedStored); err != nil || observedStored {
		t.Fatalf("observed checkpoint survived acceptance: found=%v, err=%v", observedStored, err)
	}
	requireCoverArtCheckpoint(t, repository, edition, sibling)
	requireCoverArtWakeCount(t, f.db, 1)
	if err := repository.ReserveCoverArtOriginalRequest(ctx, edition, prefix.ImageID, uuid.New()); !errors.Is(err, ErrCoverArtOriginalRequestSucceeded) {
		t.Fatalf("last success did not win over limits: %v", err)
	}
}

func TestCoverArtOriginalRequestClaimedGalleryRejectsWrongKeyAndImmutableBytes(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := NewLibraryRepository(db)
	ctx, release, token := t.Context(), uuid.New(), uuid.New()
	prefix := CoverArtArchiveResume{ImageID: "42", MIME: "image/png", ETag: `"A"`, TotalSizeBytes: 16, Data: []byte("prefix")}
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release.String(), prefix))
	observed := requireCoverArtCheckpoint(t, repository, release, prefix).Witness()
	requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, prefix.ImageID, token))
	existing := []byte("old image")
	requireCoverArtSave(t, repository.SaveCoverArtArchiveImageData(ctx, release.String(), prefix.ImageID, existing, prefix.MIME, true))
	got, err := repository.SaveClaimedCoverArtArchiveImageData(ctx, release, prefix.ImageID, token, []byte("different"), prefix.MIME, &observed)
	if err != nil || got {
		t.Fatalf("immutable original was accepted: applied=%v, err=%v", got, err)
	}
	wrongKey := observed
	wrongKey.ImageID = "43"
	got, err = repository.SaveClaimedCoverArtArchiveImageData(ctx, release, prefix.ImageID, token, existing, prefix.MIME, &wrongKey)
	if err == nil || got {
		t.Fatalf("cross-image witness was accepted: applied=%v, err=%v", got, err)
	}
	wrongKey = observed
	wrongKey.MIME = "image/jpeg"
	got, err = repository.FinishCoverArtOriginalRequestFailure(ctx, release, prefix.ImageID, token, &wrongKey, true, &prefix)
	if err == nil || got {
		t.Fatalf("cross-MIME partial witness was accepted: applied=%v, err=%v", got, err)
	}
	if requireCoverArtCheckpoint(t, repository, release, prefix).Witness() != observed {
		t.Fatal("rejected save changed the checkpoint")
	}
	otherRelease := uuid.New()
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, otherRelease.String(), prefix))
	foreign := requireCoverArtCheckpoint(t, repository, otherRelease, prefix).Witness()
	got, err = repository.SaveClaimedCoverArtArchiveImageData(ctx, release, prefix.ImageID, token, existing, prefix.MIME, &foreign)
	if err != nil || !got || requireCoverArtCheckpoint(t, repository, release, prefix).Witness() != observed {
		t.Fatalf("matching immutable acceptance must not delete cross-release checkpoint: applied=%v, err=%v", got, err)
	}
	if requireCoverArtCheckpoint(t, repository, otherRelease, prefix).Witness() != foreign {
		t.Fatal("acceptance deleted foreign checkpoint")
	}
}

func TestCoverArtArchiveGalleryCompletionRechecksReplacement(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := NewLibraryRepository(db)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := uuid.NewString()
	requireCoverArtSave(t, repository.SaveCoverArtArchiveGalleryCandidates(ctx, release, nil))
	tx, err := db.BeginTx(ctx, nil)
	requireCoverArtSave(t, err)
	defer tx.Rollback()
	var pid int
	requireCoverArtSave(t, tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid))
	requireCoverArtSave(t, saveCoverArtArchiveGalleryCandidates(ctx, tx, release, []CoverArtArchiveImage{{ID: "42"}}))

	done := make(chan error, 1)
	go func() { done <- repository.CompleteCoverArtArchiveGallery(ctx, release) }()
	waitCoverFactWakeBlocked(t, ctx, db, pid, done)
	requireCoverArtSave(t, tx.Commit())
	if err := <-done; err == nil {
		t.Fatal("completion accepted a replacement listing with a missing download")
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, release)
	if err != nil || state.GalleryStatus != CoverArtArchiveUnchecked || len(state.Images) != 1 || state.Images[0].Cached {
		t.Fatalf("replacement listing = %+v, %v", state, err)
	}
}

func TestCoverArtArchiveResumeConcurrentRepresentations(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := NewLibraryRepository(db)
	for _, tt := range []struct {
		name, winnerETag, wantData string
	}{
		{"longer same representation", `"A"`, "longer"},
		{"preserve changed representation", `"B"`, "new"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			release := uuid.NewString()
			prefix := CoverArtArchiveResume{ImageID: "42", MIME: "image/png", ETag: `"A"`, TotalSizeBytes: 16, Data: []byte("old")}
			requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release, prefix))
			tx, err := db.BeginTx(ctx, nil)
			requireCoverArtSave(t, err)
			defer tx.Rollback()
			var pid int
			requireCoverArtSave(t, tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid))
			_, err = tx.NewRaw(`UPDATE cover_art_archive_resume SET etag=?, data=?, generation=gen_random_uuid()
				WHERE release_mbid=? AND image_id=? AND mime=?`, tt.winnerETag, []byte("new"), release, prefix.ImageID, prefix.MIME).Exec(ctx)
			requireCoverArtSave(t, err)

			prefix.Data = []byte("longer")
			done := make(chan error, 1)
			go func() { done <- repository.SaveCoverArtArchiveResume(ctx, release, prefix) }()
			waitCoverFactWakeBlocked(t, ctx, db, pid, done)
			requireCoverArtSave(t, tx.Commit())
			requireCoverArtSave(t, <-done)
			saved, found, err := repository.ReadCoverArtArchiveResume(ctx, release, prefix.ImageID, prefix.MIME)
			if err != nil || !found || saved.ETag != tt.winnerETag || string(saved.Data) != tt.wantData {
				t.Fatalf("checkpoint = %+v, found=%v, err=%v", saved, found, err)
			}
			requireCoverArtSave(t, repository.SaveCoverArtArchiveImageData(ctx, release, prefix.ImageID, []byte("canonical"), prefix.MIME, true))
			prefix.Data = []byte("stale attempt")
			requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release, prefix))
			preserved, found, err := repository.ReadCoverArtArchiveResume(ctx, release, prefix.ImageID, prefix.MIME)
			if err != nil || !found || preserved.Generation != saved.Generation || !bytes.Equal(preserved.Data, saved.Data) {
				t.Fatalf("canonical original or late save changed independent checkpoint: %+v, found=%v, err=%v", preserved, found, err)
			}
		})
	}
}

func TestCoverArtOriginalRequestClaimedFrontRollsBackWhenAppleWins(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	repository := NewLibraryRepository(f.db).WithAutomaticFirstCoverWakes(coverArtTestWake{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release, token := seedCoverArtWakeDemand(f), uuid.New()
	prefix := CoverArtArchiveResume{ImageID: "42", MIME: "image/png", ETag: `"A"`, TotalSizeBytes: 16, Data: []byte("prefix")}
	requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release.String(), prefix))
	observed := requireCoverArtCheckpoint(t, repository, release, prefix).Witness()
	requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, prefix.ImageID, token))
	apple := []byte("apple front")
	appleDigest := sha256.Sum256(apple)
	appleURL := "https://example.test/cover"
	appleFirst, caaFirst := []string{"apple_music", "caa"}, []string{"caa", "apple_music"}
	setOrder := func(order []string) {
		t.Helper()
		raw, err := json.Marshal(map[string][]string{"covers": order})
		requireCoverArtSave(t, err)
		f.exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('media_provider_policy',?)
			ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, string(raw))
	}
	lookup := func(order []string, refresh bool) context.Context {
		t.Helper()
		state, err := repository.ReadCoverArtArchiveRelease(ctx, release.String())
		requireCoverArtSave(t, err)
		guarded, err := state.WithFrontGuard(ctx, order, refresh)
		requireCoverArtSave(t, err)
		return guarded
	}
	fallback := lookup(appleFirst, false)
	tx, err := f.db.BeginTx(ctx, nil)
	requireCoverArtSave(t, err)
	defer func() { _ = tx.Rollback() }()
	var pid int
	requireCoverArtSave(t, tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid))
	previous := []byte("previous apple front")
	previousDigest := sha256.Sum256(previous)
	requireCoverArtSave(t, upsertStandaloneReleaseFront(ctx, tx, release.String(), previous, prefix.MIME, previousDigest[:], int64(len(previous)), &appleURL))
	requireCoverArtSave(t, upsertStandaloneReleaseFront(ctx, tx, release.String(), apple, prefix.MIME, appleDigest[:], int64(len(apple)), &appleURL))

	original := []byte("CAA original")
	done := startRejectedCoverArtWrite(func() (bool, error) {
		return repository.SaveClaimedCoverArtArchiveFront(ctx, release, prefix.ImageID, token, original, prefix.MIME, &observed)
	})
	waitForPublicationNamespaceBlocker(t, ctx, f.db, pid, done)
	requireCoverArtSave(t, tx.Commit())
	requireCoverArtSave(t, <-done)
	got, err := repository.SaveClaimedUnprovenCoverArtArchiveFront(ctx, release, prefix.ImageID, token, original, prefix.MIME, nil)
	if err != nil || got {
		t.Fatalf("unproven front bypassed preferred Apple front: applied=%v, err=%v", got, err)
	}

	rejectCAA := func(request context.Context) {
		t.Helper()
		applied, err := repository.SaveClaimedCoverArtArchiveFront(request, release, prefix.ImageID, token, original, prefix.MIME, &observed)
		if applied || !errors.Is(err, ErrCoverFrontStale) {
			t.Fatalf("stale CAA acceptance: applied=%v, err=%v", applied, err)
		}
	}
	rejectCAA(fallback)
	appleRequest := lookup(appleFirst, true)
	rejectCAA(appleRequest) // Apple-first fallback cannot replace a present Apple front.
	setOrder(caaFirst)
	if err := repository.SaveAppleMusicReleaseFront(appleRequest, release.String(), appleURL, previous, prefix.MIME); !errors.Is(err, ErrCoverFrontStale) {
		t.Fatalf("late Apple write after switching to CAA: %v", err)
	}
	rejectCAA(lookup(caaFirst, false))
	caaRequest := lookup(caaFirst, true)
	setOrder(appleFirst)
	applied, err := repository.FinishCoverArtOriginalRequestFailure(caaRequest, release, prefix.ImageID, token, &observed, true, nil)
	if applied || !errors.Is(err, ErrCoverFrontStale) {
		t.Fatalf("late failure after policy change: applied=%v, err=%v", applied, err)
	}
	rejectCAA(caaRequest)
	setOrder(caaFirst)
	rejectCAA(caaRequest) // Same order again, different settings version.

	// Hold a newer Apple version uncommitted so the snapshot check passes
	// and only the conditional UPDATE can reject the stale CAA write.
	caaRequest = lookup(caaFirst, true)
	winner, err := f.db.BeginTx(ctx, nil)
	requireCoverArtSave(t, err)
	defer func() { _ = winner.Rollback() }()
	requireCoverArtSave(t, winner.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid))
	newURL := "https://example.test/new-cover"
	requireCoverArtSave(t, upsertStandaloneReleaseFront(ctx, winner, release.String(), apple, prefix.MIME, appleDigest[:], int64(len(apple)), &newURL))
	done = startRejectedCoverArtWrite(func() (bool, error) {
		return repository.SaveClaimedCoverArtArchiveFront(caaRequest, release, prefix.ImageID, token, original, prefix.MIME, &observed)
	})
	waitForPublicationNamespaceBlocker(t, ctx, f.db, pid, done)
	var caaPID int
	requireCoverArtSave(t, f.db.NewRaw(`SELECT pid FROM pg_stat_activity
		WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))
		AND query ILIKE '%UPDATE cover_art_archive_release%'`, pid).Scan(ctx, &caaPID))

	// The settings writer must wait for CAA's shared gate until the CAS finishes.
	settingsDone := make(chan error, 1)
	go func() {
		settingsDone <- NewSettingsRepository(f.db).Set(ctx, "media_provider_policy", `{"covers":["apple_music","caa"]}`)
	}()
	waitForPublicationNamespaceBlocker(t, ctx, f.db, caaPID, settingsDone)
	requireCoverArtSave(t, winner.Commit())
	writeErr := <-done
	requireCoverArtSave(t, <-settingsDone)
	if !errors.Is(writeErr, ErrCoverFrontStale) {
		t.Fatalf("CAA write after concurrent Apple update: %v", writeErr)
	}

	front, err := repository.ReadCoverArtArchiveFront(ctx, release.String())
	if err != nil || !bytes.Equal(front.Data, apple) {
		t.Fatalf("preferred front changed: %+v, %v", front, err)
	}
	var storedURL string
	requireCoverArtSave(t, f.db.NewRaw(`SELECT front_apple_music_url FROM cover_art_archive_release WHERE release_mbid=?`, release).Scan(ctx, &storedURL))
	if storedURL != newURL {
		t.Fatalf("winning Apple URL = %q, want %q", storedURL, newURL)
	}
	_, err = repository.ReadCoverArtArchiveImage(ctx, release.String(), prefix.ImageID)
	checkpoint := requireCoverArtCheckpoint(t, repository, release, prefix)
	if !errors.Is(err, ErrCoverArtArchiveImageNotFound) || checkpoint.Witness() != observed || !bytes.Equal(checkpoint.Data, prefix.Data) {
		t.Fatalf("Apple-winning transaction changed image or checkpoint: %v", err)
	}
	requireCoverArtWakeCount(t, f.db, 0)
	if err := repository.ReserveCoverArtOriginalRequest(ctx, release, prefix.ImageID, uuid.New()); !errors.Is(err, ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("refused acceptance changed the claim: %v", err)
	}
}

func TestCoverArtOriginalRequestUnprovenWritesRequireCurrentClaim(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := NewLibraryRepository(db)
	for _, front := range []bool{true, false} {
		name := "gallery"
		if front {
			name = "front"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			release, stale, live := uuid.New(), uuid.New(), uuid.New()
			key := CoverArtArchiveResume{ImageID: "42", MIME: "image/png", ETag: `"A"`, TotalSizeBytes: 16, Data: []byte("prefix")}
			requireCoverArtSave(t, repository.SaveCoverArtArchiveResume(ctx, release.String(), key))
			observed := requireCoverArtCheckpoint(t, repository, release, key).Witness()
			requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, key.ImageID, stale))
			save := func(token uuid.UUID, data []byte) (bool, error) {
				if front {
					return repository.SaveClaimedUnprovenCoverArtArchiveFront(ctx, release, key.ImageID, token, data, key.MIME, nil)
				}
				return repository.SaveClaimedUnprovenCoverArtArchiveImageData(ctx, release, key.ImageID, key.ImageID, token, data, key.MIME, nil)
			}

			tx, err := db.BeginTx(ctx, nil)
			requireCoverArtSave(t, err)
			defer func() { _ = tx.Rollback() }()
			var pid int
			requireCoverArtSave(t, tx.NewRaw(`SELECT pg_backend_pid() FROM cover_art_archive_release WHERE release_mbid=? FOR UPDATE`, release).Scan(ctx, &pid))
			done := startRejectedCoverArtWrite(func() (bool, error) { return save(stale, []byte("stale")) })
			waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
			_, err = db.NewRaw(`UPDATE cover_art_original_request_budget SET claim_expires_at=clock_timestamp()-interval '1 minute'
				WHERE release_mbid=? AND original_id=?`, release, key.ImageID).Exec(ctx)
			requireCoverArtSave(t, err)
			requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, key.ImageID, live))
			requireCoverArtSave(t, tx.Commit())
			requireCoverArtSave(t, <-done)

			frontCache, err := repository.ReadCoverArtArchiveFront(ctx, release.String())
			if err != nil || frontCache.Found {
				t.Fatalf("stale claimant wrote a front: %+v, %v", frontCache, err)
			}
			_, err = repository.ReadCoverArtArchiveImage(ctx, release.String(), key.ImageID)
			if !errors.Is(err, ErrCoverArtArchiveImageNotFound) {
				t.Fatalf("stale claimant wrote a gallery image: %v", err)
			}
			if !front {
				got, err := repository.SaveClaimedUnprovenCoverArtArchiveImageData(ctx, release, key.ImageID, "43", live, []byte("foreign"), key.MIME, nil)
				if err == nil || got {
					t.Fatalf("foreign target was not rejected: applied=%v, err=%v", got, err)
				}
			}
			data := []byte("live")
			got, err := save(live, data)
			if err != nil || !got || requireCoverArtCheckpoint(t, repository, release, key).Witness() != observed {
				t.Fatalf("unproven write did not preserve the checkpoint: applied=%v, err=%v", got, err)
			}
			if front {
				cached, err := repository.ReadCoverArtArchiveFront(ctx, release.String())
				if err != nil || !bytes.Equal(cached.Data, data) || cached.ImageID != nil {
					t.Fatalf("unproven front acquired a numbered identity: %+v, %v", cached, err)
				}
			} else {
				cached, err := repository.ReadCoverArtArchiveImage(ctx, release.String(), key.ImageID)
				if err != nil || !bytes.Equal(cached.Data, data) {
					t.Fatalf("unproven gallery image was not cached: %+v, %v", cached, err)
				}
				if err := repository.LinkCoverArtArchiveFront(ctx, release.String(), key.ImageID, key.MIME); !errors.Is(err, ErrCoverArtArchiveImageNotFound) {
					t.Fatalf("unproven gallery image was certified: %v", err)
				}
			}
			var count, misses int
			var state string
			requireCoverArtSave(t, db.NewRaw(`SELECT request_count, no_progress_streak, state
				FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id=?`, release, key.ImageID).Scan(ctx, &count, &misses, &state))
			if count != 2 || misses != 2 || state != "pending" {
				t.Fatalf("unproven write did not consume without succeeding: count=%d, misses=%d, state=%q", count, misses, state)
			}
			if !front {
				canonical := []byte("canonical")
				requireCoverArtSave(t, repository.SaveCoverArtArchiveImageData(ctx, release.String(), key.ImageID, canonical, key.MIME, true))
				token := uuid.New()
				requireCoverArtSave(t, repository.ReserveCoverArtOriginalRequest(ctx, release, key.ImageID, token))
				got, err := save(token, []byte("not canonical"))
				if err != nil || got {
					t.Fatalf("unproven write bypassed immutable gallery image: applied=%v, err=%v", got, err)
				}
				cached, err := repository.ReadCoverArtArchiveImage(ctx, release.String(), key.ImageID)
				if err != nil || !bytes.Equal(cached.Data, canonical) {
					t.Fatalf("immutable gallery image changed: %+v, %v", cached, err)
				}
			}
		})
	}
}

func startRejectedCoverArtWrite(write func() (bool, error)) <-chan error {
	done := make(chan error, 1)
	go func() {
		applied, err := write()
		if err == nil && applied {
			err = errors.New("write unexpectedly applied")
		}
		done <- err
	}()
	return done
}

func seedCoverArtWakeDemand(f currentArtworkIssueFixture) uuid.UUID {
	localRelease, edition := f.release()
	apply, delivery, position := uuid.New(), uuid.New(), uuid.New()
	f.matchingDecision(apply, edition)
	f.exec(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope)
		SELECT ?,?,output_epoch,?,?::jsonb FROM publication_namespace_state WHERE singleton`,
		apply, delivery, localRelease, string(mustJSON([]PublicationAutoAlbumPosition{{PositionID: position, WorkIDs: []uuid.UUID{uuid.New()}}})))
	f.exec(`INSERT INTO publication_automatic_album_cover_demand(apply_operation_id,album_delivery,position_id,edition_id)
		VALUES (?,?,?,?)`, apply, delivery, position, edition)
	return edition
}

type coverArtTestWake struct{}

func (coverArtTestWake) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	payload, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	job := &rivertype.JobRow{}
	err = tx.QueryRowContext(ctx, `INSERT INTO river_job(kind,queue,args,max_attempts,state)
		VALUES ($1,$2,$3,5,'available') RETURNING id`, args.Kind(), opts.Queue, payload).Scan(&job.ID)
	return &rivertype.JobInsertResult{Job: job}, err
}

func requireCoverArtWakeCount(t *testing.T, db *bun.DB, want int) {
	t.Helper()
	var count int
	err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, (PublicationAutoAlbumArgs{}).Kind()).Scan(t.Context(), &count)
	if err != nil || count != want {
		t.Fatalf("dispatcher wakes = %d, want %d: %v", count, want, err)
	}
}

func requireCoverArtCheckpoint(t *testing.T, repository *LibraryRepository, release uuid.UUID, key CoverArtArchiveResume) CoverArtArchiveResume {
	t.Helper()
	checkpoint, found, err := repository.ReadCoverArtArchiveResume(t.Context(), release.String(), key.ImageID, key.MIME)
	if err != nil || !found {
		t.Fatalf("checkpoint %s/%s: found=%v, err=%v", key.ImageID, key.MIME, found, err)
	}
	return checkpoint
}

func requireCoverArtSave(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func coverArtTestExec(t *testing.T, db *bun.DB, query string, args ...any) {
	t.Helper()
	_, err := db.NewRaw(query, args...).Exec(t.Context())
	requireCoverArtSave(t, err)
}
