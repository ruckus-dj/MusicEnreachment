//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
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
	if _, err := base.db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=content_revision+1
 WHERE provider_source_id=? AND entity_kind='artist'`, f.source.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, beforeRefresh.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after artist revision = %v", err)
	}
	setTracksPresent := func(present bool) {
		t.Helper()
		if _, err := base.db.ExecContext(ctx, `UPDATE provider_source_release_track SET present=?
			WHERE provider_source_id=?`, present, f.source.ID); err != nil {
			t.Fatal(err)
		}
	}
	setTracksPresent(false)
	missing := readReview()
	if missing.Token != readReview().Token {
		t.Fatal("unstable review without active tracks")
	}
	if _, err := base.db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=content_revision+1
		WHERE provider_source_id=? AND entity_kind='artist'`, f.source.ID); err != nil {
		t.Fatal(err)
	}
	if missing.Token == readReview().Token {
		t.Fatal("album artist revision lost without active tracks")
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, missing.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale album artist without active tracks = %v", err)
	}
	setTracksPresent(true)
	recording := pendingGraphAuthorityGraph(t).Tracks[0].RecordingProviderKey
	unrelated := uuid.NewString()
	for _, key := range []string{recording, unrelated} {
		if _, err := base.db.ExecContext(ctx, `INSERT INTO provider_source_entity
 (provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
 VALUES (?,?,'recording',?,3,1,1,now())
 ON CONFLICT (provider_source_id,entity_kind,provider_key) DO UPDATE SET content_revision=1,last_successful_check_at=now()`, f.source.ID, f.source.ProviderID, key); err != nil {
			t.Fatal(err)
		}
	}
	priorRecording := readReview()
	for _, key := range []string{unrelated, recording} {
		if _, err := base.db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=content_revision+1
 WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, f.source.ID, key); err != nil {
			t.Fatal(err)
		}
		if same := priorRecording.Token == readReview().Token; same != (key == unrelated) {
			t.Fatalf("revision fence for %s: unchanged=%v", key, same)
		}
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, priorRecording.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale recording confirmation = %v", err)
	}
	beforeRefresh = readReview()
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
	// Let the album choice replace MusicBrainz without a position override.
	if err := repo.SetMetadataEdition(ctx, f.release, f.position, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	localEdition := bindAlbumReviewLocalEdition(t, f)
	localChoice := readReview()
	if err := repo.ConfirmAlbumReview(ctx, f.release, localChoice.Token, localEdition); err != nil {
		t.Fatal(err)
	}
	localPending, err := repo.ReadPendingPublicationUpdate(ctx, base.guard.Epoch, f.position)
	if err != nil || localPending == nil || localPending.ObservedGeneration <= pending.ObservedGeneration {
		t.Fatalf("pending update after switching to Local = %+v, %v", localPending, err)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, localChoice.Token, localEdition); err != nil {
		t.Fatal(err)
	}
	// The snapshot masks MusicBrainz deltas during Local review. Check storage too.
	var localOnly bool
	if err := base.db.NewRaw(`SELECT r.requested_generation,
		bool_or(d.scope=? AND d.generation=r.requested_generation)
		AND bool_and(d.provider_delta IS NULL AND d.scope<>?)
		FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id)
		JOIN metadata_edition e ON e.release_id=? AND e.position_id IS NULL AND e.pinned AND e.provider_release_id=?
		WHERE r.output_epoch=? AND r.position_id=? GROUP BY r.requested_generation`,
		localReviewScope, musicbrainzMetadataReconciliationScope, f.release, localEdition, base.guard.Epoch, f.position).
		Scan(ctx, &requested, &localOnly); err != nil || !localOnly || requested != localPending.ObservedGeneration {
		t.Fatalf("Local retry generation = %d, want %d, Local without delta = %v, %v", requested, localPending.ObservedGeneration, localOnly, err)
	}
	snapshot, err = repo.ReadPublicationReconciliationSnapshot(ctx, *localPending)
	if err != nil || snapshot == nil || !snapshot.LocalReview || snapshot.ProviderDelta != nil {
		t.Fatalf("Local review snapshot = %+v, %v", snapshot, err)
	}
	// A subsequent selection must not leave the old Local request in front of MusicBrainz work.
	if err := repo.SetMetadataEdition(ctx, f.release, uuid.Nil, edition); err != nil {
		t.Fatal(err)
	}
	snapshot, err = repo.ReadPublicationReconciliationSnapshot(ctx, *localPending)
	if err != nil || snapshot == nil || snapshot.LocalReview {
		t.Fatalf("superseded Local review = %+v, %v", snapshot, err)
	}
	// A second affected CURRENT must extend the review, even when both
	// positions use the same local track and the same audio.
	prior := record()
	second := addObservedReconciliationPositions(t, base, 1)[0]
	var sibling TrackPublication
	if err := base.db.NewSelect().Model(&sibling).Where("position_id=?", f.position).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	sibling.PositionID, sibling.Generation, sibling.RelativePath = second, uuid.New(), "album/other.flac"
	if _, err := base.db.NewInsert().Model(&sibling).Exec(ctx); err != nil {
		t.Fatal(err)
	}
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

func bindAlbumReviewLocalEdition(t *testing.T, f pendingGraphFixture) uuid.UUID {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	native := NewLocalProviderRepository(db, local.NewRepository(db), mbprovider.NewRecordingRepository(db, CatalogMusicBrainzSource))
	position := uuid.New()
	var artist, release uuid.UUID
	if err := native.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		var err error
		artist, err = native.Save(ctx, tx, LocalProviderItem{Kind: "artist", Name: "Local artist"}, true)
		if err != nil {
			return err
		}
		credits := []catalogdb.Credit{{ArtistID: artist, Name: "Local artist"}}
		recording, err := native.Save(ctx, tx, LocalProviderItem{Kind: "recording", Title: "Local track", Credits: credits}, true)
		if err != nil {
			return err
		}
		release, err = native.Save(ctx, tx, LocalProviderItem{
			Kind: "release", Title: "Local album", Credits: credits,
			Tracks: []LocalProviderTrack{{ID: position, RecordingID: recording}},
		}, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(testpostgres.BindingSQL("artist", `SELECT ?,?,artist_id,'manual',NULL FROM release_artist WHERE release_id=? AND position=0`), localProviderID, artist, f.release)
	exec(testpostgres.ManualBindingSQL("release", 1), localProviderID, release, f.release)
	exec(testpostgres.BindingSQL("track", `SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`), localProviderID, position, f.position)
	return release
}
