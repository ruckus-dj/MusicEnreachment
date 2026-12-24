//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationReconciliationSnapshotKeepsGenerationDeltaAndQualityTogether(t *testing.T) {
	t.Parallel()
	f := preparePendingGraphFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := f.f.db
	configBefore, configAfter := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, configBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, f.position); err != nil {
		t.Fatal(err)
	}

	writeDelta := func(ctx context.Context, tx bun.Tx, title, configuration string) error {
		scopes := []string{musicbrainzMetadataReconciliationScope, "publication_result_test"}
		if err := f.repo.RequestPublicationReconciliationWith(ctx, tx, f.guard.OutputEpoch, []uuid.UUID{f.position}, scopes); err != nil {
			return err
		}
		delta, err := json.Marshal(PublicationMusicBrainzDelta{
			ProviderSourceID: f.source.ID, Endpoint: f.source.Endpoint,
			ConfigurationIdentity: configuration, ReleaseKey: f.releaseKey,
			AfterTags: map[string][]string{"TITLE": {title}},
		})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
			WHERE output_epoch=? AND position_id=? AND scope=?`, string(delta), f.guard.OutputEpoch, f.position, musicbrainzMetadataReconciliationScope)
		return err
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return writeDelta(ctx, tx, "before", configBefore)
	}); err != nil {
		t.Fatal(err)
	}
	guard, err := f.repo.ReadPendingPublicationUpdate(ctx, f.guard.OutputEpoch, f.position)
	if err != nil || guard == nil {
		t.Fatalf("read pending generation: %+v, %v", guard, err)
	}
	var before *PublicationReconciliationSnapshot
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockOutputAdmissionGateExclusive(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT setting_value FROM app_setting WHERE setting_name='publication_format' FOR UPDATE`); err != nil {
			return err
		}
		// Run on a separate connection while the writer holds its locks.
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var err error
		before, err = f.repo.ReadPublicationReconciliationSnapshot(readCtx, *guard)
		return err
	})
	if err != nil || before == nil || before.ProviderDelta == nil || before.CurrentDecision.Noop == nil {
		t.Fatalf("read baseline snapshot without waiting for catalog locks: %+v, %v", before, err)
	}

	hook := &reconciliationSnapshotChangeHook{change: func(ctx context.Context) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='1s'`); err != nil {
				return err
			}
			if err := lockOutputAdmissionGateExclusive(ctx, tx); err != nil {
				return err
			}
			if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "musicbrainz-config"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE app_setting SET setting_value='mka' WHERE setting_name='publication_format'`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, configAfter); err != nil {
				return err
			}
			return writeDelta(ctx, tx, "after", configAfter)
		})
	}}
	observedRepo := NewSetupManagerRepository(db.WithQueryHook(hook))

	// Commit newer demand and change a quality input after the context read,
	// before the delta and the automatic audio decision are read.
	during, err := observedRepo.ReadPublicationReconciliationSnapshot(ctx, *guard)
	if !hook.changed || hook.err != nil {
		t.Fatalf("writer did not commit while the planner was reading: ran=%v, error=%v", hook.changed, hook.err)
	}
	if err != nil || !reflect.DeepEqual(during, before) {
		t.Fatalf("snapshot mixed old and new inputs: before=%+v during=%+v error=%v", before, during, err)
	}
	if stale, err := f.repo.ReadPublicationReconciliationSnapshot(ctx, *guard); err != nil || stale != nil {
		t.Fatalf("a new snapshot accepted the superseded guard: %+v, %v", stale, err)
	}
	next, err := f.repo.ReadPendingPublicationUpdate(ctx, f.guard.OutputEpoch, f.position)
	if err != nil || next == nil || next.ObservedGeneration != guard.ObservedGeneration+1 {
		t.Fatalf("read next pending generation: %+v, %v", next, err)
	}
	after, err := f.repo.ReadPublicationReconciliationSnapshot(ctx, *next)
	if err != nil || after == nil || after.ProviderDelta.Digest() == before.ProviderDelta.Digest() ||
		after.MusicBrainz.Identity != configAfter ||
		after.CurrentDecision.Noop == nil || after.CurrentDecision.Noop.digest == before.CurrentDecision.Noop.digest {
		t.Fatalf("next snapshot did not include both changes: %+v, %v", after, err)
	}

	// An unrelated quality error must not suppress the higher-priority delta.
	if _, err := db.ExecContext(ctx, `DELETE FROM app_setting WHERE setting_name='publication_format'`); err != nil {
		t.Fatal(err)
	}
	fallback, err := f.repo.ReadPublicationReconciliationSnapshot(ctx, *next)
	if err != nil || fallback == nil || fallback.ProviderDelta.Digest() != after.ProviderDelta.Digest() ||
		fallback.CurrentDecisionErr == nil || fallback.CurrentDecision.Noop != nil {
		t.Fatalf("provider delta did not survive the failed quality evaluation: %+v, %v", fallback, err)
	}
}

func TestPublicationReconciliationSnapshotAndAcknowledgementRequireCurrentInEpoch(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := pendingPublicationFixture(t)
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"source_selection"})
	}); err != nil {
		t.Fatal(err)
	}
	guard := PendingPublicationUpdate{OutputEpoch: epoch, PositionID: position, ObservedGeneration: 1}
	assertLatent := func() {
		t.Helper()
		if snapshot, err := repo.ReadPublicationReconciliationSnapshot(ctx, guard); err != nil || snapshot != nil {
			t.Fatalf("latent generation became actionable: %+v, %v", snapshot, err)
		}
		if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			ack, err := repo.AcknowledgePendingPublicationUpdateWith(ctx, tx, guard)
			if ack {
				t.Error("acknowledged latent generation without same-epoch CURRENT")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertLatent()

	generation := uuid.New()
	if _, err := repo.db.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
		ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'track.flac','{}','{}','{}','{}',?,now())`,
		position, uuid.New(), generation, publication.QualityPolicyVersion); err != nil {
		t.Fatal(err)
	}
	assertLatent()

	if _, err := repo.db.ExecContext(ctx, `UPDATE track_publication SET epoch=? WHERE position_id=?`, epoch, position); err != nil {
		t.Fatal(err)
	}
	seedLocalNoopAuthority(t, ctx, repo.db, epoch, position, generation)
	snapshot, err := repo.ReadPublicationReconciliationSnapshot(ctx, guard)
	if err != nil || snapshot == nil || snapshot.CurrentDecision.Noop == nil {
		t.Fatalf("same-epoch CURRENT did not activate original generation: %+v, %v", snapshot, err)
	}
	if ack, err := repo.AcknowledgePublicationReconciliationNoop(ctx, guard, snapshot.CurrentDecision.Noop); err != nil || !ack {
		t.Fatalf("acknowledge activated generation: %v, %v", ack, err)
	}
}

type reconciliationSnapshotChangeHook struct {
	change  func(context.Context) error
	changed bool
	err     error
}

func (*reconciliationSnapshotChangeHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook *reconciliationSnapshotChangeHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if !hook.changed && event.Err == nil && strings.Contains(event.Query, "AS has_current_publication") {
		hook.changed = true
		hook.err = hook.change(ctx)
	}
}
