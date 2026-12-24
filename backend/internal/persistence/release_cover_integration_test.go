//go:build integration

package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReleaseCoverPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	t.Run("FirstPublicationCoverAbsenceDoesNotBlockSelection", func(t *testing.T) { checkFirstPublicationCoverAbsenceDoesNotBlockSelection(t, db) })
	t.Run("ReleaseCoverAuthorityCASAndManualPendingIsolation", func(t *testing.T) { checkReleaseCoverAuthorityCASAndManualPendingIsolation(t, db) })
	t.Run("ReadSelectedReleaseCoverSkipsPendingAndMissingRelease", func(t *testing.T) { checkReadSelectedReleaseCoverSkipsPendingAndMissingRelease(t, db) })
	t.Run("ReleaseCoverAuthorityRejectsPartialImageTuples", func(t *testing.T) { checkReleaseCoverAuthorityRejectsPartialImageTuples(t, db) })
}

func checkFirstPublicationCoverAbsenceDoesNotBlockSelection(t *testing.T, db *bun.DB) {
	ctx := t.Context()
	releaseID := seedReleaseCoverRelease(t, db, ctx)
	otherReleaseID := seedReleaseCoverRelease(t, db, ctx)
	receipt := PublicationAttemptCoverInput{ReleaseID: releaseID, State: "absent"}

	guard, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Rollback() }()
	if current, err := checkFirstAudioCoverSelection(ctx, guard, receipt); err != nil || !current {
		t.Fatalf("guard absent cover: current=%v, error=%v", current, err)
	}

	createCoverAuthority := func(id uuid.UUID) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='500ms'`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO release_publication_cover(release_id) VALUES (?) ON CONFLICT DO NOTHING`, id)
			return err
		})
	}
	if err := createCoverAuthority(otherReleaseID); err != nil {
		t.Fatalf("unrelated release must not wait: %v", err)
	}
	if err := createCoverAuthority(releaseID); err != nil {
		t.Fatalf("first writer for observed release must not wait: %v", err)
	}
	if err := guard.Commit(); err != nil {
		t.Fatal(err)
	}

	repository := NewLibraryRepository(db)
	generation := uuid.New()
	pending, err := repository.SetPendingReleaseCover(ctx, releaseID, 1, generation, releaseCoverPNG(t), "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyPendingReleaseCover(ctx, releaseID, pending.Revision, generation); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if current, err := checkFirstAudioCoverSelection(ctx, tx, receipt); err != nil || current {
			t.Fatalf("old absence after cover selection: current=%v, error=%v", current, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func checkReleaseCoverAuthorityCASAndManualPendingIsolation(t *testing.T, db *bun.DB) {
	ctx := context.Background()
	releaseID := seedReleaseCoverRelease(t, db, ctx)
	repository := NewLibraryRepository(db)
	initial, err := repository.ReadReleaseCover(ctx, releaseID)
	if err != nil || initial.Revision != 1 || initial.Mode != "automatic" || initial.SelectedGeneration != nil {
		t.Fatalf("initial cover authority = %#v, %v", initial, err)
	}

	firstGeneration := uuid.New()
	manualBytes := releaseCoverPNG(t)
	pending, err := repository.SetPendingReleaseCover(ctx, releaseID, initial.Revision, firstGeneration, manualBytes, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if pending.Revision != 2 || pending.Mode != "manual" || pending.SelectedGeneration != nil || pending.PendingGeneration == nil || *pending.PendingGeneration != firstGeneration {
		t.Fatalf("manual pending selection changed effective selection: %#v", pending)
	}
	if _, err := repository.ApplyPendingReleaseCover(ctx, releaseID, initial.Revision, firstGeneration); !errors.Is(err, ErrReleaseCoverConflict) {
		t.Fatalf("stale apply error = %v, want conflict", err)
	}
	selected, err := repository.ApplyPendingReleaseCover(ctx, releaseID, pending.Revision, firstGeneration)
	if err != nil {
		t.Fatal(err)
	}
	if selected.Revision != 3 || selected.Mode != "manual" || selected.PendingGeneration != nil || selected.SelectedGeneration == nil || *selected.SelectedGeneration != firstGeneration || !bytes.Equal(selected.SelectedBytes, manualBytes) {
		t.Fatalf("applied manual selection = %#v", selected)
	}
	if _, err := repository.SetPendingReleaseCover(ctx, releaseID, 2, uuid.New(), releaseCoverPNG(t), "image/png"); !errors.Is(err, ErrReleaseCoverConflict) {
		t.Fatalf("stale manual choice error = %v, want conflict", err)
	}

	automatic, err := repository.ReturnReleaseCoverToAutomatic(ctx, releaseID, selected.Revision)
	if err != nil || automatic.Mode != "automatic" || automatic.Revision != 4 || automatic.SelectedGeneration == nil {
		t.Fatalf("return to automatic = %#v, %v", automatic, err)
	}
	owner := uuid.New()
	claimed, err := repository.ClaimReleaseCoverAcquisition(ctx, releaseID, automatic.Revision, owner)
	if err != nil || claimed.AcquisitionOwner == nil || *claimed.AcquisitionOwner != owner {
		t.Fatalf("acquisition claim = %#v, %v", claimed, err)
	}
	if _, err := repository.ClaimReleaseCoverAcquisition(ctx, releaseID, claimed.Revision, uuid.New()); !errors.Is(err, ErrReleaseCoverConflict) {
		t.Fatalf("second acquisition claim error = %v, want conflict", err)
	}
	failed, err := repository.FailReleaseCoverAcquisition(ctx, releaseID, claimed.Revision, owner, "provider unavailable")
	if err != nil || failed.AcquisitionOwner != nil || failed.Warning == nil || *failed.Warning != "provider unavailable" || !bytes.Equal(failed.SelectedBytes, manualBytes) {
		t.Fatalf("failed acquisition did not retain current selection/warning: %#v, %v", failed, err)
	}
	if _, err := repository.FinishReleaseCoverAcquisition(ctx, releaseID, failed.Revision, owner, releaseCoverPNG(t), "image/png"); !errors.Is(err, ErrReleaseCoverConflict) {
		t.Fatalf("late acquisition completion error = %v, want conflict", err)
	}
	secondOwner := uuid.New()
	secondClaim, err := repository.ClaimReleaseCoverAcquisition(ctx, releaseID, failed.Revision, secondOwner)
	if err != nil {
		t.Fatal(err)
	}
	manualPending, err := repository.SetPendingReleaseCover(ctx, releaseID, secondClaim.Revision, uuid.New(), releaseCoverPNG(t), "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if manualPending.AcquisitionOwner != nil || manualPending.Mode != "manual" {
		t.Fatalf("manual choice did not revoke the automatic acquisition owner: %#v", manualPending)
	}
	if _, err := repository.FinishReleaseCoverAcquisition(ctx, releaseID, manualPending.Revision, secondOwner, releaseCoverPNG(t), "image/png"); !errors.Is(err, ErrReleaseCoverConflict) {
		t.Fatalf("late acquisition completion after manual choice = %v, want conflict", err)
	}
	if _, err := repository.FailReleaseCoverAcquisition(ctx, releaseID, manualPending.Revision, secondOwner, "late failure"); !errors.Is(err, ErrReleaseCoverConflict) {
		t.Fatalf("late acquisition failure after manual choice = %v, want conflict", err)
	}
	unchanged, err := repository.ReadReleaseCover(ctx, releaseID)
	if err != nil || unchanged.Revision != manualPending.Revision || unchanged.Mode != "manual" || unchanged.AcquisitionOwner != nil || unchanged.Warning == nil || *unchanged.Warning != "provider unavailable" {
		t.Fatalf("late acquisition mutated current manual authority: %#v, %v", unchanged, err)
	}
	applied, err := repository.ApplyPendingReleaseCover(ctx, releaseID, manualPending.Revision, *manualPending.PendingGeneration)
	if err != nil || applied.Warning != nil || applied.PendingGeneration != nil || applied.SelectedGeneration == nil || *applied.SelectedGeneration != *manualPending.PendingGeneration || !bytes.Equal(applied.SelectedBytes, manualPending.PendingBytes) {
		t.Fatalf("manual apply did not resolve obsolete acquisition warning: %#v, %v", applied, err)
	}
	if _, err := repository.FailReleaseCoverAcquisition(ctx, releaseID, applied.Revision, secondOwner, "late failure"); !errors.Is(err, ErrReleaseCoverConflict) {
		t.Fatalf("late failure after manual apply = %v, want conflict", err)
	}
	if _, err := repository.FinishReleaseCoverAcquisition(ctx, releaseID, applied.Revision, secondOwner, releaseCoverPNG(t), "image/png"); !errors.Is(err, ErrReleaseCoverConflict) {
		t.Fatalf("late completion after manual apply = %v, want conflict", err)
	}
	resolved, err := repository.ReadReleaseCover(ctx, releaseID)
	if err != nil || resolved.Warning != nil || resolved.Revision != applied.Revision {
		t.Fatalf("late acquisition restored obsolete warning: %#v, %v", resolved, err)
	}
}

func checkReadSelectedReleaseCoverSkipsPendingAndMissingRelease(t *testing.T, db *bun.DB) {
	ctx := context.Background()
	repository := NewLibraryRepository(db)
	releaseID := seedReleaseCoverRelease(t, db, ctx)

	absent, err := repository.ReadSelectedReleaseCover(ctx, releaseID, uuid.New())
	if err != nil || absent.ReleaseID != releaseID || absent.Generation != nil || len(absent.Data) != 0 {
		t.Fatalf("absent selected cover = %#v, %v", absent, err)
	}

	pendingGeneration := uuid.New()
	selectedBytes := releaseCoverPNG(t)
	pending, err := repository.SetPendingReleaseCover(ctx, releaseID, 1, pendingGeneration, selectedBytes, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	unapplied, err := repository.ReadSelectedReleaseCover(ctx, releaseID, pendingGeneration)
	if err != nil || unapplied.Generation != nil || len(unapplied.Data) != 0 {
		t.Fatalf("pending bytes leaked into selected cover read: %#v, %v", unapplied, err)
	}

	applied, err := repository.ApplyPendingReleaseCover(ctx, releaseID, pending.Revision, pendingGeneration)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := repository.ReadSelectedReleaseCover(ctx, releaseID, pendingGeneration)
	if err != nil || selected.Generation == nil || *selected.Generation != pendingGeneration ||
		!bytes.Equal(selected.Data, selectedBytes) || selected.MIME == nil || *selected.MIME != "image/png" ||
		selected.Size == nil || *selected.Size != int64(len(selectedBytes)) {
		t.Fatalf("selected cover = %#v, %v", selected, err)
	}
	stale, err := repository.ReadSelectedReleaseCover(ctx, releaseID, uuid.New())
	if err != nil || stale.Generation != nil || len(stale.Data) != 0 {
		t.Fatalf("stale generation loaded selected bytes: %#v, %v", stale, err)
	}
	if _, err := repository.SetPendingReleaseCover(ctx, releaseID, applied.Revision, uuid.New(), releaseCoverPNG(t), "image/png"); err != nil {
		t.Fatal(err)
	}
	afterNewPending, err := repository.ReadSelectedReleaseCover(ctx, releaseID, pendingGeneration)
	if err != nil || afterNewPending.Generation == nil || *afterNewPending.Generation != pendingGeneration || !bytes.Equal(afterNewPending.Data, selectedBytes) {
		t.Fatalf("new pending choice changed selected cover read: %#v, %v", afterNewPending, err)
	}

	if _, err := repository.ReadSelectedReleaseCover(ctx, uuid.New(), uuid.New()); !errors.Is(err, ErrLibraryReleaseNotFound) {
		t.Fatalf("missing release error = %v, want not found", err)
	}
}

func releaseCoverPNG(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestReleaseCoverImageValidationRequiresDecodableMatchingMIME(t *testing.T) {
	var jpegData bytes.Buffer
	jpegImage := image.NewRGBA(image.Rect(0, 0, 1, 1))
	jpegImage.Set(0, 0, color.White)
	if err := jpeg.Encode(&jpegData, jpegImage, nil); err != nil {
		t.Fatal(err)
	}
	pngData := releaseCoverPNG(t)
	for _, test := range []struct {
		name  string
		data  []byte
		mime  string
		valid bool
	}{
		{name: "valid png", data: pngData, mime: "image/png", valid: true},
		{name: "valid jpeg", data: jpegData.Bytes(), mime: "image/jpeg", valid: true},
		{name: "text declared png", data: []byte("not an image"), mime: "image/png"},
		{name: "truncated png", data: pngData[:len(pngData)-5], mime: "image/png"},
		{name: "png declared jpeg", data: pngData, mime: "image/jpeg"},
		{name: "jpeg declared png", data: jpegData.Bytes(), mime: "image/png"},
		{name: "unsupported mime", data: pngData, mime: "image/gif"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateReleaseCoverImage(uuid.New(), test.data, test.mime)
			if (err == nil) != test.valid {
				t.Fatalf("validateReleaseCoverImage() error = %v, valid = %t", err, test.valid)
			}
		})
	}
}

func checkReleaseCoverAuthorityRejectsPartialImageTuples(t *testing.T, db *bun.DB) {
	ctx := context.Background()
	data := releaseCoverPNG(t)
	digest := sha256.Sum256(data)
	columns := []string{"generation", "bytes", "mime", "sha256", "size"}
	values := []any{uuid.New(), data, "image/png", digest[:], len(data)}

	insert := func(t *testing.T, asset string, omit int, mutation func([]any)) error {
		t.Helper()
		releaseID := seedReleaseCoverRelease(t, db, ctx)
		fields := []string{"release_id"}
		args := []any{releaseID}
		for index, column := range columns {
			if index == omit {
				continue
			}
			fields = append(fields, asset+"_"+column)
			args = append(args, values[index])
		}
		if asset == "pending" {
			fields = append(fields, "mode")
			args = append(args, "manual")
		}
		if mutation != nil {
			mutation(args)
		}
		placeholders := make([]string, len(args))
		for index := range placeholders {
			placeholders[index] = "?"
		}
		query := fmt.Sprintf("INSERT INTO release_publication_cover(%s) VALUES (%s)", strings.Join(fields, ","), strings.Join(placeholders, ","))
		_, err := db.NewRaw(query, args...).Exec(ctx)
		return err
	}

	for _, asset := range []string{"selected", "pending"} {
		if err := insert(t, asset, -1, nil); err != nil {
			t.Fatalf("valid %s cover tuple rejected: %v", asset, err)
		}
		for omitted, column := range columns {
			if err := insert(t, asset, omitted, nil); err == nil {
				t.Errorf("%s tuple with %s omitted was accepted", asset, column)
			}
		}
		if err := insert(t, asset, -1, func(args []any) {
			index := len(args) - 2
			if asset == "pending" {
				index = len(args) - 3
			}
			badDigest := append([]byte(nil), digest[:]...)
			badDigest[0] ^= 0xff
			args[index] = badDigest
		}); err == nil {
			t.Errorf("%s tuple with an incorrect same-length SHA-256 was accepted", asset)
		}
		if err := insert(t, asset, -1, func(args []any) { args[1] = uuid.Nil }); err == nil {
			t.Errorf("%s tuple with a zero generation UUID was accepted", asset)
		}
	}
	if err := insert(t, "pending", -1, func(args []any) { args[len(args)-1] = "automatic" }); err == nil {
		t.Fatal("automatic mode with pending manual choice was accepted")
	}
	releaseID := seedReleaseCoverRelease(t, db, ctx)
	if _, err := db.NewRaw(`INSERT INTO release_publication_cover(release_id,mode,acquisition_owner) VALUES (?,'manual',?)`, releaseID, uuid.New()).Exec(ctx); err == nil {
		t.Fatal("manual mode with active automatic acquisition owner was accepted")
	}
}

func seedReleaseCoverRelease(t *testing.T, db *bun.DB, ctx context.Context) uuid.UUID {
	t.Helper()
	releaseID, artistID := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,'Cover Test Artist')`, artistID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id) VALUES (?)`, releaseID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Cover Test Artist','')`, releaseID, artistID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatalf("seed release cover graph: %v", err)
	}
	return releaseID
}
