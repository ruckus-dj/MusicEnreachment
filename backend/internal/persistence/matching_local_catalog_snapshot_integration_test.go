//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestValidateMatchingLocalLayoutEvidenceTxFence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	repository := NewMatchingLocalCatalogRepository(db)
	validate := func(headerDigest string, releaseIDs []uuid.UUID, layoutDigest string) error {
		t.Helper()
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, headerDigest, releaseIDs, layoutDigest)
		})
	}

	emptySelection, err := repository.ReadMatchingLocalSelection(ctx, func(headers []MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
		if len(headers) != 0 {
			t.Errorf("expected empty local catalog, got %d headers", len(headers))
		}
		return nil, nil
	})
	if err != nil {
		t.Fatalf("read empty local catalog: %v", err)
	}
	if err := validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest); err != nil {
		t.Fatalf("validate empty local catalog proof: %v", err)
	}

	otherProvider := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES (?,?)`, otherProvider, "unrelated"); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,'Unrelated')`,
		uuid.New(), otherProvider, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest); err != nil {
		t.Fatalf("unrelated provider write blocked empty Local proof: %v", err)
	}
	if _, err := writer.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,'Phantom')`,
		uuid.New(), localProviderID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest); !errors.Is(err, ErrMatchingLocalCatalogLocked) {
		t.Fatalf("uncommitted phantom error = %v, want %v", err, ErrMatchingLocalCatalogLocked)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}

	artistID, recordingID, releaseID, trackID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES(?,?,?,?)`, artistID, localProviderID, uuid.NewString(), "Local Artist"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES(?,?,?,?)`, recordingID, localProviderID, uuid.NewString(), "Recording"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,?)`, releaseID, localProviderID, uuid.NewString(), "Release"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_release_artist_credit(provider_id,release_id,position,artist_id,name_join_phrase,present) VALUES(?,?,0,?,'',true)`, localProviderID, releaseID, artistID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number,present) VALUES(?,?,?,?,0,0,'1',true)`, trackID, localProviderID, releaseID, recordingID); err != nil {
		t.Fatal(err)
	}

	releaseIDs := []uuid.UUID{releaseID}
	selection, err := repository.ReadMatchingLocalSelection(ctx, func(headers []MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
		if len(headers) != 1 || headers[0].ReleaseID != releaseID || headers[0].Title != "Release" {
			t.Errorf("unexpected local headers: %+v", headers)
		}
		// Commit on a separate connection between the two snapshot reads.
		// Hydration must still see the title that was used for ranking.
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := db.ExecContext(writeCtx, `UPDATE provider_release SET title=? WHERE id=?`, "New Release", releaseID)
		return releaseIDs, err
	})
	if err != nil {
		t.Fatalf("read local selection: %v", err)
	}
	layouts := selection.Layouts
	if len(layouts.Releases) != 1 || layouts.Releases[0].Name != "Release" {
		t.Fatalf("hydration did not use the header snapshot: %+v", layouts.Releases)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("stale snapshot error = %v, want %v", err, ErrIncomingMatchConflict)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_release SET title=? WHERE id=?`, "Release", releaseID); err != nil {
		t.Fatal(err)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); err != nil {
		t.Fatalf("validate current local evidence: %v", err)
	}

	// A selected-only publication/recheck proof must not take the whole
	// header fence: another Local release can be saved concurrently.
	fence, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fence.Rollback() }()
	if err := lockMatchingLocalCatalogEvidenceTx(ctx, fence, releaseIDs, false); err != nil {
		t.Fatal(err)
	}
	unrelatedID := uuid.New()
	writeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := db.ExecContext(writeCtx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,'Unrelated')`,
		unrelatedID, localProviderID, uuid.NewString()); err != nil {
		t.Fatalf("other Local release blocked by selected-only proof: %v", err)
	}
	if err := fence.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_release WHERE id=?`, unrelatedID); err != nil {
		t.Fatal(err)
	}

	// A recording mutation changes only the shortlisted layout digest; the
	// whole-catalog header digest remains valid.
	if _, err := db.ExecContext(ctx, `UPDATE provider_recording SET title=? WHERE id=?`, "Changed Recording", recordingID); err != nil {
		t.Fatal(err)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("layout mutation error = %v, want %v", err, ErrIncomingMatchConflict)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_recording SET title=? WHERE id=?`, "Recording", recordingID); err != nil {
		t.Fatal(err)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); err != nil {
		t.Fatalf("validate restored local evidence: %v", err)
	}

	// A competing Local header (phantom release) must invalidate both the
	// original shortlist decision and the proved-empty header evidence.
	phantomID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,?)`, phantomID, localProviderID, uuid.NewString(), "Phantom"); err != nil {
		t.Fatal(err)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("phantom header error = %v, want %v", err, ErrIncomingMatchConflict)
	}
	if err := validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("empty proof after phantom error = %v, want %v", err, ErrIncomingMatchConflict)
	}
}
