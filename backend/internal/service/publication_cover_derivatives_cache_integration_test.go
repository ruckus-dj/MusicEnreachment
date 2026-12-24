//go:build integration

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image/color"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationCoverDerivativeTenPositionsReuseAfterRestart(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	releaseID, positions := seedPublicationCoverAlbum(t, db, 10)
	repository := persistence.NewLibraryRepository(db)
	manager := persistence.NewSetupManagerRepository(db)
	original := audioUpgradeImage(t, "image/jpeg", color.RGBA{R: 220, A: 255})
	// A persisted selection may already exist when the application is upgraded.
	selected, err := repository.RecordAutomaticReleaseCoverSelection(t.Context(), releaseID, 1, original, "image/jpeg", nil)
	if err != nil {
		t.Fatal(err)
	}
	readPlan := func(manager *persistence.SetupManagerRepository, positionID uuid.UUID) FirstPublicationCoverPlan {
		t.Helper()
		view, err := manager.ReadLibraryFirstPublicationContext(t.Context(), releaseID, positionID)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := planFirstPublicationCover(t.Context(), view.EffectiveCoverInput)
		if err != nil {
			t.Fatal(err)
		}
		if plan.AuthorityGeneration != selected.SelectedGeneration.String() || view.Library.Current != nil {
			t.Fatalf("unexpected cover authority or new CURRENT: %+v", plan)
		}
		if plan.Derivation == "ready" {
			cover, err := publicationCoverFromDerivative(&view.EffectiveCoverInput)
			if err != nil || cover == nil || cover.MIME != "image/png" || !bytes.Equal(cover.Data, plan.DerivativeBytes) {
				t.Fatalf("publication would not consume the ready PNG: %v", err)
			}
		}
		return plan
	}
	if plan := readPlan(manager, positions[0]); plan.Derivation != "pending" || plan.Derivative != nil {
		t.Fatalf("stored original unexpectedly ready in a read-only preview: %+v", plan)
	}

	preparer := NewPublicationCoverDerivatives(repository)
	conversions := 0
	preparer.render = func(ctx context.Context, data []byte, dimension int) ([]byte, error) {
		conversions++
		return renderArtworkThumbnail(ctx, data, dimension)
	}
	if err := preparer.Ensure(t.Context(), original); err != nil {
		t.Fatal(err)
	}
	first := readPlan(manager, positions[0])
	if first.Derivation != "ready" || first.Derivative == nil || !bytes.HasPrefix(first.DerivativeBytes, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatalf("prepared result is not a PNG: %+v", first.Derivative)
	}
	for _, position := range positions {
		plan := readPlan(manager, position)
		if plan.Derivative == nil || *plan.Derivative != *first.Derivative || !bytes.Equal(plan.DerivativeBytes, first.DerivativeBytes) {
			t.Fatalf("position %v did not reuse the prepared result", position)
		}
	}
	if conversions != 1 {
		t.Fatalf("rendered %d times, want one", conversions)
	}

	restarted := NewPublicationCoverDerivatives(persistence.NewLibraryRepository(db))
	restarted.render = func(context.Context, []byte, int) ([]byte, error) {
		return nil, errors.New("unexpected rendering after restart")
	}
	if err := restarted.Ensure(t.Context(), original); err != nil {
		t.Fatal(err)
	}
	manager = persistence.NewSetupManagerRepository(db)
	for _, position := range positions {
		plan := readPlan(manager, position)
		if plan.Derivative == nil || *plan.Derivative != *first.Derivative || !bytes.Equal(plan.DerivativeBytes, first.DerivativeBytes) {
			t.Fatalf("position %v did not reuse the persisted result after restart", position)
		}
	}
}

func TestPublicationCoverDerivativeDoesNotReplaceNewerManualChoice(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	releaseID, positions := seedPublicationCoverAlbum(t, db, 1)
	tabA, tabB := persistence.NewLibraryRepository(db), persistence.NewLibraryRepository(db)
	first, second := audioUpgradeImage(t, "image/png", color.RGBA{R: 255, A: 255}), audioUpgradeImage(t, "image/png", color.RGBA{B: 255, A: 255})
	preparer := NewPublicationCoverDerivatives(tabB)
	if err := preparer.Ensure(t.Context(), second); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	started, finish := make(chan struct{}), make(chan struct{})
	preparer.render = func(ctx context.Context, data []byte, dimension int) ([]byte, error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-finish:
			return renderArtworkThumbnail(ctx, data, dimension)
		}
	}
	coversA := NewReleaseCovers(tabA).WithPublicationCoverDerivatives(preparer)
	coversB := NewReleaseCovers(tabB).WithPublicationCoverDerivatives(preparer)
	oldSave := make(chan error, 1)
	go func() {
		_, err := coversA.Save(ctx, releaseID, 1, first, "image/png")
		oldSave <- err
	}()
	select {
	case <-started:
	case err := <-oldSave:
		t.Fatalf("older tab did not reach preparation: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stagedSecond, err := coversB.Save(ctx, releaseID, 1, second, "image/png")
	if err != nil || stagedSecond.PendingGeneration == nil {
		t.Fatalf("newer tab could not save a cached choice: %+v, %v", stagedSecond, err)
	}
	secondChoice := *stagedSecond.PendingGeneration
	if _, err := tabB.ApplyPendingReleaseCover(ctx, releaseID, stagedSecond.Revision, secondChoice); err != nil {
		t.Fatal(err)
	}

	// Late work for the earlier selection may populate the content cache, but
	// cannot apply that image or make it evidence about the winning selection.
	close(finish)
	select {
	case err := <-oldSave:
		if !errors.Is(err, ErrReleaseCoverConflict) {
			t.Fatalf("late save error = %v, want stale cover conflict", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	view, err := persistence.NewSetupManagerRepository(db).ReadLibraryFirstPublicationContext(t.Context(), releaseID, positions[0])
	if err != nil {
		t.Fatal(err)
	}
	input := view.EffectiveCoverInput
	digest := sha256.Sum256(second)
	ready, err := tabB.ReadPublicationCoverDerivative(t.Context(), digest[:], true)
	if err != nil {
		t.Fatal(err)
	}
	if input.Generation == nil || *input.Generation != secondChoice || !bytes.Equal(input.SHA256, digest[:]) ||
		ready.State != persistence.PublicationCoverDerivativeReady || !bytes.Equal(input.Derivative.Bytes, ready.Bytes) {
		t.Fatal("late preparation changed the effective selection or derivative")
	}
}

func seedPublicationCoverAlbum(t *testing.T, db *bun.DB, count int) (uuid.UUID, []uuid.UUID) {
	t.Helper()
	releaseID := uuid.New()
	positions := make([]uuid.UUID, count)
	if err := db.RunInTx(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		artistID := uuid.New()
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Test Artist')`, artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Test Album')`, releaseID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
			VALUES (?,0,?,'Test Artist','')`, releaseID, artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_medium(release_id,medium) VALUES (?,1)`, releaseID); err != nil {
			return err
		}
		for i := range positions {
			trackID, positionID := uuid.New(), uuid.New()
			positions[i] = positionID
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title,metadata)
				VALUES (?,'Song','{"artist_credit_origin":{"version":1,"kind":"provider_position"}}')`, trackID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO track_artist(track_id,position,artist_id,name,name_join_phrase)
				VALUES (?,0,?,'Test Artist','')`, trackID, artistID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO release_track(id,release_id,track_id,position,medium) VALUES (?,?,?,?,1)`, positionID, releaseID, trackID, i); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return releaseID, positions
}
