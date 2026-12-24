//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// TestAutomaticLocalFallbackManualSettlementFencesEvidencePostgreSQL proves
// that a negative outage fallback settles as manual review only while the exact
// generation, outage, layout target and Local catalog evidence are unchanged.
func TestAutomaticLocalFallbackManualSettlementFencesEvidencePostgreSQL(t *testing.T) {
	t.Parallel()

	t.Run("settles proved absence as manual review", func(t *testing.T) {
		t.Parallel()
		run, settlement := prepareAutomaticLocalFallbackSettlement(t)
		candidates := persistence.NewIncomingMatchCandidateRepository(run.db)
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); err != nil {
			t.Fatalf("settle manual fallback: %v", err)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, true)
	})

	t.Run("rejects a changed layout target", func(t *testing.T) {
		t.Parallel()
		run, settlement := prepareAutomaticLocalFallbackSettlement(t)
		if _, err := run.db.NewRaw(`UPDATE incoming_group_member SET ready=NOT ready
			WHERE group_id=? AND variant_id=(SELECT variant_id FROM incoming_group_member WHERE group_id=? ORDER BY variant_id LIMIT 1)`,
			settlement.GroupID, settlement.GroupID).Exec(run.ctx); err != nil {
			t.Fatalf("change a captured target member: %v", err)
		}
		candidates := persistence.NewIncomingMatchCandidateRepository(run.db)
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("stale layout settlement error = %v, want %v", err, persistence.ErrIncomingMatchConflict)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, false)
	})

	t.Run("rejects a later request generation", func(t *testing.T) {
		t.Parallel()
		run, settlement := prepareAutomaticLocalFallbackSettlement(t)
		if err := run.db.RunInTx(run.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{settlement.GroupID})
		}); err != nil {
			t.Fatalf("request later reconciliation generation: %v", err)
		}
		candidates := persistence.NewIncomingMatchCandidateRepository(run.db)
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("later generation settlement error = %v, want %v", err, persistence.ErrIncomingMatchConflict)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, false)
	})

	t.Run("rejects a new active unready member", func(t *testing.T) {
		t.Parallel()
		run, settlement := prepareAutomaticLocalFallbackSettlement(t)
		var rootID uuid.UUID
		var configured, inventory, relative string
		var sizeBytes int64
		if err := run.db.NewRaw(`SELECT source_root_id,configured_path,inventory_path,relative_path,size_bytes
			FROM incoming_group_member_location WHERE group_id=? ORDER BY variant_id,source_root_id,relative_path LIMIT 1`,
			settlement.GroupID).Scan(run.ctx, &rootID, &configured, &inventory, &relative, &sizeBytes); err != nil {
			t.Fatalf("read an existing member location: %v", err)
		}
		newVariant := domain.ProvisionalMember(uuid.New())
		if _, err := run.db.NewRaw(`INSERT INTO incoming_group_member(group_id,variant_id,ready) VALUES(?,?,false)`,
			settlement.GroupID, newVariant).Exec(run.ctx); err != nil {
			t.Fatalf("insert new active unready member: %v", err)
		}
		if _, err := run.db.NewRaw(`INSERT INTO incoming_group_member_location(
			group_id,variant_id,source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
			VALUES(?,?,?,?,?,?,?,?,now())`,
			settlement.GroupID, newVariant, rootID, uuid.New(), configured, inventory, relative, sizeBytes).Exec(run.ctx); err != nil {
			t.Fatalf("insert new active unready member location: %v", err)
		}
		candidates := persistence.NewIncomingMatchCandidateRepository(run.db)
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("changed membership settlement error = %v, want %v", err, persistence.ErrIncomingMatchConflict)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, false)
	})

	t.Run("defers Local catalog lock contention", func(t *testing.T) {
		t.Parallel()
		run, settlement := prepareAutomaticLocalFallbackSettlement(t)
		blocker, err := run.db.BeginTx(run.ctx, nil)
		if err != nil {
			t.Fatalf("begin Local catalog writer transaction: %v", err)
		}
		defer func() { _ = blocker.Rollback() }()
		lockCtx, cancel := context.WithTimeout(run.ctx, 5*time.Second)
		defer cancel()
		if _, err := blocker.ExecContext(lockCtx, `SELECT id FROM provider WHERE code='local' FOR UPDATE`); err != nil {
			t.Fatalf("hold Local catalog writer lock: %v", err)
		}
		candidates := persistence.NewIncomingMatchCandidateRepository(run.db)
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); !errors.Is(err, persistence.ErrMatchingLocalCatalogLocked) {
			t.Fatalf("contended settlement error = %v, want %v", err, persistence.ErrMatchingLocalCatalogLocked)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, false)
	})

	t.Run("rejects changed Local catalog evidence", func(t *testing.T) {
		t.Parallel()
		run, settlement := prepareAutomaticLocalFallbackSettlement(t)
		phantomID := uuid.New()
		if _, err := run.db.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title)
			SELECT ?, id, ?, 'Phantom' FROM provider WHERE code='local'`, phantomID, phantomID.String()).Exec(run.ctx); err != nil {
			t.Fatalf("insert competing Local release: %v", err)
		}
		candidates := persistence.NewIncomingMatchCandidateRepository(run.db)
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("stale catalog settlement error = %v, want %v", err, persistence.ErrIncomingMatchConflict)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, false)
	})
}

func prepareAutomaticLocalFallbackSettlement(t *testing.T) (*automaticArtistReviewDelivery, persistence.AutomaticLocalFallbackSettlement) {
	t.Helper()
	run := prepareAutomaticArtistOutageDelivery(t)
	groupID := run.source.group.ID
	changed, err := run.repository.FailMatchingDelivery(run.ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim,
		"MusicBrainz is temporarily unavailable.", deliverydiagnostic.Facts{})
	if err != nil || !changed {
		t.Fatalf("fail terminal artist delivery: changed=%t err=%v", changed, err)
	}
	var admitted int64
	if err := run.db.NewRaw(`SELECT reconciliation_generation FROM matching_run_target WHERE run_id=? AND group_id=?`,
		run.admission.OriginalRunID, groupID).Scan(run.ctx, &admitted); err != nil || admitted < 1 {
		t.Fatalf("read admitted target generation: generation=%d err=%v", admitted, err)
	}
	target, err := persistence.NewIncomingMatchCandidateRepository(run.db).
		CaptureMatchingLayoutTarget(run.ctx, groupID)
	if err != nil || len(target.Evidence) == 0 || len(target.Captures) == 0 {
		t.Fatalf("capture fallback layout target: captures=%d err=%v", len(target.Captures), err)
	}
	selection, err := persistence.NewMatchingLocalCatalogRepository(run.db).ReadMatchingLocalSelection(run.ctx,
		func(headers []catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
			if len(headers) != 0 {
				t.Fatalf("fixture Local catalog is not empty: %d headers", len(headers))
			}
			return nil, nil
		})
	if err != nil || selection.HeaderDigest == "" || selection.Layouts.Digest != "" {
		t.Fatalf("read proved-empty Local catalog: header=%q layout=%q err=%v", selection.HeaderDigest, selection.Layouts.Digest, err)
	}
	return run, persistence.AutomaticLocalFallbackSettlement{
		GroupID:                   groupID,
		OutageRunID:               run.admission.OriginalRunID,
		ObservedRequestGeneration: admitted + 1,
		LayoutTarget:              target.Evidence,
		HeaderDigest:              selection.HeaderDigest,
	}
}

func assertAutomaticLocalFallbackManualSettlement(t *testing.T, run *automaticArtistReviewDelivery, settlement persistence.AutomaticLocalFallbackSettlement, wantManual bool) {
	t.Helper()
	var reconciled int64
	if err := run.db.NewRaw(`SELECT reconciled_generation FROM incoming_matching_generation WHERE group_id=?`,
		settlement.GroupID).Scan(run.ctx, &reconciled); err != nil {
		t.Fatalf("read settled generation: %v", err)
	}
	var manual, acknowledged bool
	var runID *uuid.UUID
	if err := run.db.NewRaw(`SELECT
		COALESCE((SELECT manual FROM scan_pipeline_match_admission WHERE group_id=? AND generation=?),false),
		EXISTS(SELECT 1 FROM scan_pipeline_match_admission WHERE group_id=? AND generation=? AND acknowledged_at IS NOT NULL),
		(SELECT run_id FROM scan_pipeline_match_admission WHERE group_id=? AND generation=?)`,
		settlement.GroupID, settlement.ObservedRequestGeneration,
		settlement.GroupID, settlement.ObservedRequestGeneration,
		settlement.GroupID, settlement.ObservedRequestGeneration).Scan(run.ctx, &manual, &acknowledged, &runID); err != nil {
		t.Fatalf("read manual scan disposition: %v", err)
	}
	if wantManual {
		if reconciled < settlement.ObservedRequestGeneration || !manual || !acknowledged || runID != nil {
			t.Fatalf("manual settlement reconciled=%d manual=%t acknowledged=%t run=%v", reconciled, manual, acknowledged, runID)
		}
		return
	}
	if reconciled >= settlement.ObservedRequestGeneration || manual || acknowledged {
		t.Fatalf("stale settlement reconciled=%d manual=%t acknowledged=%t", reconciled, manual, acknowledged)
	}
}
