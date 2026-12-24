//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

func TestNoopReconciliationConcurrentCurrentPostgreSQL(t *testing.T) {
	for _, commit := range []bool{true, false} {
		name := "rollback"
		if commit {
			name = "commit"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo, parent, epoch, position := pendingPublicationFixture(t)
			ctx, cancel := context.WithTimeout(parent, 15*time.Second)
			defer cancel()
			seedBindingReconciliationCurrent(t, repo, epoch, position, uuid.New())
			guard := requestBindingReconciliation(t, repo, epoch, position, publicationBindingChangeScope)
			snapshot, err := repo.ReadPublicationReconciliationSnapshot(ctx, guard)
			if err != nil || snapshot == nil || snapshot.CurrentDecision.Noop == nil {
				t.Fatalf("read no-op: %+v %v", snapshot, err)
			}
			writer, pid := beginPublicationNamespaceBlocker(t, ctx, repo.db)
			if _, err := writer.ExecContext(ctx, `UPDATE track_publication SET generation=? WHERE position_id=?`, uuid.New(), position); err != nil {
				t.Fatal(err)
			}
			if err := advancePublicationCurrent(ctx, writer, position); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				ack, err := repo.AcknowledgePublicationReconciliationNoop(ctx, guard, snapshot.CurrentDecision.Noop)
				if err == nil && ack == commit {
					err = errors.New("ack did not follow the CURRENT writer outcome")
				}
				done <- err
			}()
			waitForPublicationNamespaceBlocker(t, ctx, repo.db, pid, done)
			if commit {
				err = writer.Commit()
			} else {
				err = writer.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var pending bool
			if err := repo.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_reconciliation_dirty_scope
				WHERE output_epoch=? AND position_id=?)`, epoch, position).Scan(ctx, &pending); err != nil || pending != commit {
				t.Fatalf("pending=%t err=%v", pending, err)
			}
		})
	}
}

func TestMatchingSharedTrackDemandPostgreSQL(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := pendingPublicationFixture(t)
	release := seedReleaseCoverRelease(t, repo.db, ctx)
	sibling := uuid.New()
	var track uuid.UUID
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO release_medium(release_id,medium) VALUES (?,0)`, release); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.NewRaw(`INSERT INTO release_track(id,release_id,track_id,position)
		SELECT ?,?,track_id,1 FROM release_track WHERE id=? RETURNING track_id`, sibling, release, position).Scan(ctx, &track); err != nil {
		t.Fatal(err)
	}
	changes := make(matchingBindingChanges)
	changes.add("track", localProviderID, track, uuid.New())
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return changes.requestWithSources(ctx, tx, []uuid.UUID{position}, []uuid.UUID{track, track})
	}); err != nil {
		t.Fatal(err)
	}
	var generation int64
	var latent, audio bool
	if err := repo.db.NewRaw(`SELECT requested_generation, requires_current, EXISTS(
		SELECT 1 FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope='source_selection')
		FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`,
		epoch, sibling, epoch, sibling).Scan(ctx, &generation, &latent, &audio); err != nil || generation != 1 || !latent || !audio {
		t.Fatalf("generation=%d latent=%t audio=%t err=%v", generation, latent, audio, err)
	}
	if pending, err := repo.ListPendingPublicationUpdates(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("source addition authorized first publication: %+v %v", pending, err)
	}
}

func TestUnpublishedPublicationReconciliationRejectsLateCurrentPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := preparePublicationResultFixture(t)
	repo := NewSetupManagerRepository(f.db)
	if committed, err := repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); err != nil || !committed {
		t.Fatalf("establish valid CURRENT fixture = %v, %v", committed, err)
	}
	position := f.guard.ExpectedPositionID
	var release uuid.UUID
	if err := f.db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, position).Scan(ctx, &release); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, f.guard.Epoch, []uuid.UUID{position}, []string{"test"})
	}); err != nil {
		t.Fatal(err)
	}
	guard, err := repo.ReadPendingPublicationUpdate(ctx, f.guard.Epoch, position)
	if err != nil || guard == nil {
		t.Fatalf("read pending publication update: %v, %v", guard, err)
	}
	acknowledged, err := repo.AcknowledgePublicationReconciliationUnpublished(ctx, release, *guard)
	if err != nil || acknowledged {
		t.Fatalf("late CURRENT was accepted as unpublished: acknowledged=%v err=%v", acknowledged, err)
	}
	var dirty int
	if err := f.db.NewRaw(`SELECT count(*) FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=?`, guard.OutputEpoch, position).Scan(ctx, &dirty); err != nil {
		t.Fatal(err)
	}
	pending, err := repo.ReadPendingPublicationUpdate(ctx, guard.OutputEpoch, position)
	if dirty == 0 || err != nil || pending == nil || *pending != *guard {
		t.Fatalf("rejected unpublished proof lost live obligation: dirty=%d pending=%v error=%v", dirty, pending, err)
	}
}

func seedLocalNoopAuthority(t *testing.T, ctx context.Context, db *bun.DB, epoch, position, generation uuid.UUID) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `INSERT INTO position_source_authority(position_id,mode,revision,publication_epoch,publication_generation,source_location_id,media_variant_id) VALUES (?,'manual',?,?,?, ?,?)`, position, uuid.New(), epoch, generation, uuid.New(), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('publication_format','source') ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
}
