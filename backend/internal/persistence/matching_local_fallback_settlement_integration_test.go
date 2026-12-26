//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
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

	run, settlement := prepareAutomaticLocalFallbackSettlement(t)
	candidates := persistence.NewIncomingMatchCandidateRepository(run.db)
	// Reuse the pending generation to exercise the JSONB write and rollback
	// of a competing stale result before the original delivery acknowledges.
	evidence, err := json.Marshal(map[string]any{"evaluation_decision": map[string]any{
		"version": persistence.MatchingDecisionVersion, "group_id": settlement.GroupID, "outcome": "infeasible",
	}})
	if err != nil {
		t.Fatal(err)
	}
	local := persistence.LocalCatalogResult{
		LayoutTarget: settlement.LayoutTarget, HeaderDigest: settlement.HeaderDigest, Evidence: evidence,
	}
	save := func() error {
		return candidates.SaveLocalCatalogResult(run.ctx, settlement.GroupID, settlement.ObservedRequestGeneration, local)
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	local.HeaderDigest = "stale"
	if err := save(); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("stale Local save: %v", err)
	}
	local.HeaderDigest = settlement.HeaderDigest
	var staleTarget map[string]json.RawMessage
	if err := json.Unmarshal(settlement.LayoutTarget, &staleTarget); err != nil {
		t.Fatal(err)
	}
	staleTarget["pair_threshold"] = json.RawMessage(`"0.12345"`)
	local.LayoutTarget, err = json.Marshal(staleTarget)
	if err != nil {
		t.Fatal(err)
	}
	if err := save(); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("stale Local threshold: %v", err)
	}
	local.LayoutTarget = settlement.LayoutTarget
	restarted := persistence.NewIncomingMatchCandidateRepository(run.db)
	resume := func(generation int64) json.RawMessage {
		t.Helper()
		saved, err := restarted.ReadLocalCatalogResult(run.ctx, settlement.GroupID, generation, settlement.LayoutTarget)
		if err != nil {
			t.Fatal(err)
		}
		return saved.Evidence
	}
	var restored struct {
		Decision struct {
			Outcome string `json:"outcome"`
		} `json:"evaluation_decision"`
	}
	if err := json.Unmarshal(resume(settlement.ObservedRequestGeneration), &restored); err != nil || restored.Decision.Outcome != "infeasible" {
		t.Fatalf("resume pending Local result: %v, %v", restored, err)
	}
	restore := func(t *testing.T, query string, args ...any) {
		t.Helper()
		t.Cleanup(func() {
			if _, err := run.db.NewRaw(query, args...).Exec(run.ctx); err != nil {
				t.Fatalf("restore fallback evidence: %v", err)
			}
		})
	}
	reject := func(t *testing.T, want error) {
		t.Helper()
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); !errors.Is(err, want) {
			t.Fatalf("settlement error = %v, want %v", err, want)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, false)
	}

	t.Run("rejects a previous policy", func(t *testing.T) {
		stale := settlement
		var target map[string]json.RawMessage
		if err := json.Unmarshal(settlement.LayoutTarget, &target); err != nil {
			t.Fatal(err)
		}
		delete(target, "policy_version")
		raw, err := json.Marshal(target)
		if err != nil {
			t.Fatal(err)
		}
		stale.LayoutTarget = raw
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, stale); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("obsolete policy accepted: %v", err)
		}
	})

	t.Run("rejects a changed layout target", func(t *testing.T) {
		const toggle = `UPDATE incoming_group_member SET ready=NOT ready
			WHERE group_id=? AND variant_id=(SELECT variant_id FROM incoming_group_member WHERE group_id=? ORDER BY variant_id LIMIT 1)`
		if _, err := run.db.NewRaw(toggle, settlement.GroupID, settlement.GroupID).Exec(run.ctx); err != nil {
			t.Fatalf("change a captured target member: %v", err)
		}
		restore(t, toggle, settlement.GroupID, settlement.GroupID)
		reject(t, persistence.ErrIncomingMatchConflict)
	})

	t.Run("rejects a later request generation", func(t *testing.T) {
		if err := run.db.RunInTx(run.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{settlement.GroupID})
		}); err != nil {
			t.Fatalf("request later reconciliation generation: %v", err)
		}
		restore(t, `UPDATE incoming_matching_generation SET requested_generation=? WHERE group_id=?`,
			settlement.ObservedRequestGeneration, settlement.GroupID)
		if err := save(); !errors.Is(err, persistence.ErrIncomingMatchConflict) || resume(settlement.ObservedRequestGeneration+1) != nil {
			t.Fatalf("Local result crossed generation: %v", err)
		}
		reject(t, persistence.ErrIncomingMatchConflict)
	})

	t.Run("rejects a new active unready member", func(t *testing.T) {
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
		restore(t, `DELETE FROM incoming_group_member WHERE group_id=? AND variant_id=?`, settlement.GroupID, newVariant)
		if _, err := run.db.NewRaw(`INSERT INTO incoming_group_member_location(
			group_id,variant_id,source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
			VALUES(?,?,?,?,?,?,?,?,now())`,
			settlement.GroupID, newVariant, rootID, uuid.New(), configured, inventory, relative, sizeBytes).Exec(run.ctx); err != nil {
			t.Fatalf("insert new active unready member location: %v", err)
		}
		reject(t, persistence.ErrIncomingMatchConflict)
	})

	t.Run("defers Local catalog lock contention", func(t *testing.T) {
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
		reject(t, persistence.ErrMatchingLocalCatalogLocked)
	})

	t.Run("rejects changed Local catalog evidence", func(t *testing.T) {
		phantomID := uuid.New()
		if _, err := run.db.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title)
			SELECT ?, id, ?, 'Phantom' FROM provider WHERE code='local'`, phantomID, phantomID.String()).Exec(run.ctx); err != nil {
			t.Fatalf("insert competing Local release: %v", err)
		}
		restore(t, `DELETE FROM provider_release WHERE id=?`, phantomID)
		reject(t, persistence.ErrIncomingMatchConflict)
	})

	// Only this case consumes the outage generation. It also proves that the
	// preceding refusals left the original settlement usable.
	t.Run("settles proved absence as manual review", func(t *testing.T) {
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); err != nil {
			t.Fatalf("settle manual fallback: %v", err)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, true)
		if _, err := restarted.ReadLocalCatalogResult(run.ctx, settlement.GroupID, settlement.ObservedRequestGeneration, settlement.LayoutTarget); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("acknowledged generation allowed another Local search: %v", err)
		}
	})

	t.Run("Local miss without a MusicBrainz run also records review", func(t *testing.T) {
		if err := persistence.NewSetupManagerRepository(run.db).SetCatalogPolicy(run.ctx, "musicbrainz", 10, false); err != nil {
			t.Fatal(err)
		}
		if err := run.db.RunInTx(run.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{settlement.GroupID})
		}); err != nil {
			t.Fatal(err)
		}
		settlement.ObservedRequestGeneration++
		if err := save(); err != nil {
			t.Fatal(err)
		}
		if err := restarted.ResolveCatalogSelection(run.ctx, settlement.GroupID, settlement.ObservedRequestGeneration); err != nil {
			t.Fatal(err)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, true)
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
