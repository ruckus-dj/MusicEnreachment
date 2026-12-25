//go:build integration

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image/color"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestAutomaticFirstCoverRanksLateSavedSourcesPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	t.Run("definitive linked front absence", func(t *testing.T) { testAutomaticFirstCoverRanksLateSavedSources(t, db, true, false) })
	t.Run("unlinked local edition", func(t *testing.T) { testAutomaticFirstCoverRanksLateSavedSources(t, db, false, false) })
	t.Run("unresolved linked provider front", func(t *testing.T) { testAutomaticFirstCoverRanksLateSavedSources(t, db, true, true) })
}

func testAutomaticFirstCoverRanksLateSavedSources(t *testing.T, db *bun.DB, linked, fallback bool) {
	t.Helper()
	ctx := t.Context()
	repository := persistence.NewLibraryRepository(db)
	manager := persistence.NewSetupManagerRepository(db)
	edition := uuid.New()
	providerKey := edition.String()
	release := seedProviderArtworkIntegrationRelease(t, ctx, db, providerKey)
	var position, track uuid.UUID
	if err := db.NewRaw(`SELECT id,track_id FROM release_track WHERE release_id=?`, release).Scan(ctx, &position, &track); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE local_track SET metadata='{"artist_credit_origin":{"version":1,"kind":"provider_position"}}' WHERE id=?`, track); err != nil {
		t.Fatal(err)
	}
	if fallback {
		if err := repository.RecordCoverArtArchiveFrontError(ctx, edition.String(), "temporary failure"); err != nil {
			t.Fatal(err)
		}
	} else if linked {
		if err := repository.MarkCoverArtArchiveFrontAbsent(ctx, edition.String(), []string{"apple_music", "caa"}); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := db.ExecContext(ctx, `DELETE FROM provider_local_release WHERE local_release_id=?`, release); err != nil {
			t.Fatal(err)
		}
		edition = uuid.Nil
	}
	expectReady := func(want bool) {
		t.Helper()
		snapshot, err := manager.ReadLibraryFirstPublicationContext(ctx, release, position)
		if err != nil {
			t.Fatal(err)
		}
		if ready, err := manager.ReadAutomaticAlbumCurrentCover(ctx, snapshot); err != nil || ready != want {
			t.Fatalf("current cover ready = %t, %v; want %t", ready, err, want)
		}
	}
	expectReady(!fallback)
	derivatives := NewPublicationCoverDerivatives(repository)
	derivatives.render = func(_ context.Context, data []byte, _ int) ([]byte, error) { return data, nil }
	artwork := NewProviderArtwork(repository, nil, nil).WithPublicationCoverDerivatives(derivatives)
	acquireCover := artwork.AcquireAutomaticFirstCover
	if fallback {
		acquireCover = artwork.AcquireAutomaticFirstFallbackCover
		if err := acquireCover(ctx, release, edition); err != nil {
			t.Fatal(err)
		}
		expectReady(true)
		cover, err := repository.ReadReleaseCover(ctx, release)
		if err != nil || cover.SelectedGeneration != nil || cover.Warning == nil || *cover.Warning != persistence.AutomaticFirstCoverProviderWarning {
			t.Fatalf("coverless fallback missing durable warning: %+v %v", cover, err)
		}
		front, err := repository.ReadCoverArtArchiveRelease(ctx, edition.String())
		if err != nil || front.FrontStatus != persistence.CoverArtArchiveUnchecked || len(front.FrontAbsenceProviders) != 0 || front.FrontError == nil {
			t.Fatalf("fallback changed provider evidence: %+v %v", front, err)
		}
	}

	// Keep tie-breaking order deterministic within each release.
	resultID := func(n byte) uuid.UUID {
		id := release
		id[15] = n
		return id
	}
	save := func(id uuid.UUID, width, height int) []byte {
		t.Helper()
		// Derivatives are keyed by content across releases.
		data := encodedCover(t, "png", width, height, color.RGBA{R: release[0], G: release[1], B: release[2], A: 255})
		digest := sha256.Sum256(data)
		variant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
		if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,1,now(),'SHA-256')`, variant); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO media_metadata_result
			(id,observed_tags,provenance,observed_at,winning_result_id,applied_operation_id,cover_observed,cover_data,cover_mime,cover_sha256,cover_size_bytes)
			VALUES (?, '{}','{}',now(),?,?,true,?,'image/png',?,?)`,
			id, id, uuid.New(), data, digest[:], len(data)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO track_source
			(id,track_id,media_variant_id,selected,compatible,decision_method,source_metadata_result_id) VALUES (?,?,?,false,true,'manual',?)`,
			uuid.New(), track, variant, id); err != nil {
			t.Fatal(err)
		}
		return data
	}
	save(resultID(1), 2, 2)
	want := save(resultID(2), 4, 8)
	save(resultID(3), 8, 4)
	expectReady(false)

	acquire := func(want []byte) {
		t.Helper()
		if err := acquireCover(ctx, release, edition); err != nil {
			t.Fatal(err)
		}
		expectReady(true)
		cover, err := repository.ReadReleaseCover(ctx, release)
		if err != nil || !bytes.Equal(cover.SelectedBytes, want) {
			t.Fatalf("wrong effective saved cover (generation %v): %v", cover.SelectedGeneration, err)
		}
	}
	acquire(want)
	if fallback {
		cover, err := repository.ReadReleaseCover(ctx, release)
		if err != nil || cover.Warning == nil || *cover.Warning != persistence.AutomaticFirstCoverProviderWarning {
			t.Fatalf("saved cover fallback missing durable warning: %+v %v", cover, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE release_publication_cover SET mode='manual' WHERE release_id=?`, release); err != nil {
			t.Fatal(err)
		}
		if err := acquireCover(ctx, release, edition); err != nil {
			t.Fatal(err)
		}
		manual, err := repository.ReadReleaseCover(ctx, release)
		if err != nil || manual.Mode != "manual" || !bytes.Equal(manual.SelectedBytes, want) ||
			manual.SelectedGeneration == nil || *manual.SelectedGeneration != *cover.SelectedGeneration {
			t.Fatalf("fallback replaced a manual image: %+v %v", manual, err)
		}
		return
	}
	if !linked {
		if _, err := db.ExecContext(ctx, testpostgres.BindingSQL("release", `SELECT provider_id,id,?,'manual',NULL FROM provider_release WHERE provider_key=?`), release, providerKey); err != nil {
			t.Fatal(err)
		}
		expectReady(false)
		if err := artwork.AcquireAutomaticFirstCover(ctx, release, uuid.Nil); !errors.Is(err, persistence.ErrPublicationAlbumEditionChanged) {
			t.Fatalf("local cover delivery survived relink: %v", err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM provider_local_release WHERE local_release_id=?`, release); err != nil {
			t.Fatal(err)
		}
		expectReady(true)
	}
	for _, invalid := range []string{`{"version":1,"edition_mbid":"invalid"}`, `{"version":1}`, `null`} {
		if _, err := db.ExecContext(ctx, `UPDATE release_publication_cover SET automatic_source_cover=?::jsonb WHERE release_id=?`, invalid, release); err != nil {
			t.Fatal(err)
		}
		expectReady(false)
		acquire(want) // Independently reranking the same image repairs the evidence.
	}
	saved, err := repository.ReadReleaseCoverCandidates(ctx, release)
	if err != nil {
		t.Fatal(err)
	}
	previous, err := repository.ReadReleaseCover(ctx, release)
	if err != nil {
		t.Fatal(err)
	}
	acquire(want)
	replayed, err := repository.ReadReleaseCover(ctx, release)
	if err != nil || replayed.Revision != previous.Revision {
		t.Fatalf("replayed rank changed revision: %d → %d (%v)", previous.Revision, replayed.Revision, err)
	}
	old := persistence.AutomaticSourceCoverDecision{
		Version: 1, EditionMBID: edition, CandidateSetSHA256: persistence.ReleaseCoverCandidateSetSHA256(saved.Candidates),
		MetadataResultID: resultID(2),
	}
	oldImage := want
	want = save(resultID(4), 8, 8)
	expectReady(false)
	if err := repository.SelectAutomaticFirstSourceCover(ctx, release, edition, previous.Revision, old, oldImage, "image/png"); !errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged) {
		t.Fatalf("stale candidate snapshot selected: %v", err)
	}
	acquire(want)

	var proof string
	if err := db.NewRaw(`SELECT automatic_source_cover::text FROM release_publication_cover WHERE release_id=?`, release).Scan(ctx, &proof); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE release_publication_cover SET automatic_source_cover=automatic_source_cover-'edition_mbid' WHERE release_id=?`, release); err != nil {
		t.Fatal(err)
	}
	save(resultID(7), 9, 9)
	expectReady(false)
	if err := artwork.AcquireAutomaticFirstCover(ctx, release, edition); !errors.Is(err, persistence.ErrReleaseCoverConflict) {
		t.Fatalf("partial evidence allowed overwrite of an unproven selection: %v", err)
	}
	kept, err := repository.ReadReleaseCover(ctx, release)
	if err != nil || !bytes.Equal(kept.SelectedBytes, want) {
		t.Fatalf("unproven selection was not preserved: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE release_publication_cover SET automatic_source_cover=?::jsonb WHERE release_id=?`, proof, release); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result SET cover_data=NULL,cover_mime=NULL,cover_sha256=NULL,cover_size_bytes=NULL
		WHERE id IN (SELECT source_metadata_result_id FROM track_source WHERE track_id=?)`, track); err != nil {
		t.Fatal(err)
	}
	expectReady(false)
	acquire(nil)

	empty, err := repository.ReadReleaseCover(ctx, release)
	if err != nil {
		t.Fatal(err)
	}
	manualImage := save(resultID(5), 1, 1)
	manualGeneration := uuid.New()
	draft, err := repository.SetPendingReleaseCover(ctx, release, empty.Revision, manualGeneration, manualImage, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	expectReady(false)
	if err := artwork.AcquireAutomaticFirstCover(ctx, release, edition); !errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverUnavailable) {
		t.Fatalf("manual draft treated as automatic selection: %v", err)
	}
	if _, err := repository.ApplyPendingReleaseCover(ctx, release, draft.Revision, manualGeneration); err != nil {
		t.Fatal(err)
	}
	expectReady(false) // Applied choice still needs its own real derivative.
	save(resultID(6), 16, 16)
	acquire(manualImage) // The larger saved source cannot override the manual choice.
}
