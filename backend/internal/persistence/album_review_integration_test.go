//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Test the SQL snapshot used by both the release screen and confirmation.
// A stale confirmation must not clear a newer review or change a pin.
func TestAlbumReviewConfirmationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := preparePublicationResultFixture(t)
	repo := NewSetupManagerRepository(base.db)
	if committed, err := repo.CommitPublicationResult(ctx, base.guard, publicationResultForFixture(base)); err != nil || !committed {
		t.Fatalf("establish CURRENT publication = %v, %v", committed, err)
	}
	seedLocalNoopAuthority(t, ctx, base.db, base.guard.Epoch, base.guard.ExpectedPositionID, base.guard.CandidateGeneration)
	f := prepareBoundPublicationProvider(t, base)
	if _, err := base.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, pendingGraphMusicBrainzWebsite); err != nil {
		t.Fatal(err)
	}
	readReview := func() *AlbumReview {
		t.Helper()
		var review *AlbumReview
		err := f.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var err error
			review, err = readAlbumReview(ctx, tx, f.release)
			return err
		})
		if err != nil || review == nil || review.Reason != "track_missing" || len(review.PositionIDs) != 1 || review.PositionIDs[0] != f.position {
			t.Fatalf("read album review = %+v, %v", review, err)
		}
		return review
	}
	record := func() *AlbumReview {
		t.Helper()
		if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return recordAlbumReview(ctx, tx, f.release, "track_missing")
		}); err != nil {
			t.Fatal(err)
		}
		return readReview()
	}
	old, beforeRefresh := record(), record()
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, old.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale confirmation = %v", err)
	}
	const latest = "Latest album title"
	refreshBoundPublicationProvider(t, ctx, f, "Intermediate album title")
	refreshBoundPublicationProvider(t, ctx, f, latest)
	if err := repo.ConfirmAlbumReview(ctx, f.release, beforeRefresh.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after provider refreshes = %v", err)
	}
	if pending, err := repo.ReadPendingPublicationUpdate(ctx, base.guard.Epoch, f.position); err != nil || pending != nil {
		t.Fatalf("pending update during review = %+v, %v", pending, err)
	}
	current := readReview()
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, current.Token, uuid.New()); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("unbound edition = %v", err)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, current.Token, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	pending, err := repo.ReadPendingPublicationUpdate(ctx, base.guard.Epoch, f.position)
	if err != nil || pending == nil {
		t.Fatalf("pending update after confirmation = %+v, %v", pending, err)
	}
	snapshot, err := repo.ReadPublicationReconciliationSnapshot(ctx, *pending)
	if err != nil || snapshot == nil || snapshot.ProviderDelta == nil {
		t.Fatalf("missing provider delta after confirmation: %+v, %v", snapshot, err)
	}
	if album := snapshot.ProviderDelta.AfterTags["ALBUM"]; len(album) != 1 || album[0] != latest {
		t.Fatalf("provider delta ALBUM = %v, want %q", album, latest)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, current.Token, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	var requested int64
	if err := base.db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id=?`, base.guard.Epoch, f.position).Scan(ctx, &requested); err != nil || requested != pending.ObservedGeneration {
		t.Fatalf("requested_generation after retry = %d, want %d, err=%v", requested, pending.ObservedGeneration, err)
	}
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, current.Token, uuid.New()); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("different choice after confirmation = %v", err)
	}
	var cleared bool
	if err := f.f.db.NewRaw(`SELECT matching_review IS NULL FROM local_release WHERE id=?`, f.release).Scan(ctx, &cleared); err != nil || !cleared {
		t.Fatalf("review cleared = %v, %v", cleared, err)
	}
	choice := record()
	var edition uuid.UUID
	if err := f.f.db.NewRaw(`SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? AND provider_id=?`, f.release, f.source.ProviderID).Scan(ctx, &edition); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, choice.Token, edition); err != nil {
		t.Fatal(err)
	}
	var pinned bool
	if err := f.f.db.NewRaw(`SELECT e.pinned AND r.matching_review IS NULL FROM local_release r
		JOIN metadata_edition e ON e.release_id=r.id AND e.position_id IS NULL
		WHERE r.id=? AND e.provider_release_id=?`, f.release, edition).Scan(ctx, &pinned); err != nil || !pinned {
		t.Fatalf("confirmed pin = %v, %v", pinned, err)
	}
	if err := f.repo.SetMetadataEdition(ctx, f.release, f.position, edition); err != nil {
		t.Fatal(err)
	}
	stale := record()
	if _, err := f.f.db.ExecContext(ctx, `UPDATE provider_source_release_track SET present=false
		WHERE provider_source_id=? AND release_id=?`, f.source.ID, edition); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, stale.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after a track disappeared = %v", err)
	}
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, record().Token, edition); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation with a missing pinned track = %v", err)
	}
	// A second affected CURRENT must extend the review, even when both
	// positions use the same local track and the same audio.
	second := addObservedReconciliationPositions(t, base, 1)[0]
	var sibling TrackPublication
	if err := base.db.NewSelect().Model(&sibling).Where("position_id=?", f.position).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	sibling.PositionID, sibling.Generation, sibling.RelativePath = second, uuid.New(), "album/other.flac"
	if _, err := base.db.NewInsert().Model(&sibling).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	prior := readReview()
	var expanded *AlbumReview
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := recordAlbumReview(ctx, tx, f.release, "track_missing", second); err != nil {
			return err
		}
		var err error
		expanded, err = readAlbumReview(ctx, tx, f.release)
		return err
	}); err != nil || expanded == nil || len(expanded.PositionIDs) != 2 {
		t.Fatalf("expanded review = %+v, %v", expanded, err)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, prior.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after a second affected position = %v", err)
	}
}
