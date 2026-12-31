//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	localprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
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
	settlement.Evidence = evidence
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
		// The failure set survives the real generation UPSERT and restart.
		// Neither cancelling an unfinished attempt nor an application rollback
		// after success can consume the input.
		a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
		group, generation := settlement.GroupID, settlement.ObservedRequestGeneration
		parent, cancel := context.WithCancel(run.ctx)
		defer cancel()
		failed, err := candidates.CompareIncomingLocal(parent, group, generation, a, func() error {
			cancel()
			return persistence.ErrEditionInterrupted
		})
		if failed || err != persistence.ErrEditionInterrupted {
			t.Fatalf("parent interruption: %v, %v", failed, err)
		}
		for _, key := range []string{a, b} {
			ctx, stop := context.WithCancel(run.ctx)
			failed, err = candidates.CompareIncomingLocal(ctx, group, generation, key, func() error {
				stop()
				return context.DeadlineExceeded
			})
			stop()
			if !failed || err != nil {
				t.Fatalf("record terminal comparison: %v, %v", failed, err)
			}
		}
		if err := run.db.RunInTx(run.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{settlement.GroupID})
		}); err != nil {
			t.Fatalf("request later reconciliation generation: %v", err)
		}
		restore(t, `UPDATE incoming_matching_generation SET requested_generation=? WHERE group_id=?`,
			settlement.ObservedRequestGeneration, settlement.GroupID)
		failed, err = restarted.CompareIncomingLocal(run.ctx, group, generation+1, a, func() error {
			t.Fatal("replayed A after B and a new generation")
			return nil
		})
		if !failed || err != nil {
			t.Fatalf("restored failure: %v, %v", failed, err)
		}
		calls := 0
		for range 2 {
			failed, err = restarted.CompareIncomingLocal(run.ctx, group, generation+1, strings.Repeat("c", 64), func() error {
				calls++
				return nil
			})
			if failed || err != nil {
				t.Fatalf("new input: %v, %v", failed, err)
			}
		}
		if calls != 2 {
			t.Fatal("lost uncommitted success")
		}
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
	var acknowledgedMiss string
	t.Run("settles proved absence as manual review", func(t *testing.T) {
		if err := candidates.SettleAutomaticLocalFallbackManual(run.ctx, settlement); err != nil {
			t.Fatalf("settle manual fallback: %v", err)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, settlement, true)
		// Read JSONB directly because the resume API intentionally hides ACKs.
		want, err := json.Marshal(struct {
			Generation int64 `json:"generation"`
			persistence.LocalCatalogResult
		}{settlement.ObservedRequestGeneration, persistence.LocalCatalogResult{
			OutageRunID: &settlement.OutageRunID, Evidence: evidence,
			LayoutTarget: settlement.LayoutTarget, HeaderDigest: settlement.HeaderDigest,
			ReleaseIDs: settlement.ReleaseIDs, LayoutDigest: settlement.LayoutDigest,
		}})
		if err != nil {
			t.Fatal(err)
		}
		var exact bool
		acknowledgedMiss = string(want)
		if err := run.db.NewRaw(`SELECT local_catalog_result=?::jsonb FROM incoming_matching_generation
			WHERE group_id=? AND requested_generation=? AND reconciled_generation=requested_generation`,
			string(want), settlement.GroupID, settlement.ObservedRequestGeneration).Scan(run.ctx, &exact); err != nil || !exact {
			t.Fatalf("outage miss did not survive ACK on its exact inputs: exact=%t err=%v", exact, err)
		}
		if _, err := restarted.ReadLocalCatalogResult(run.ctx, settlement.GroupID, settlement.ObservedRequestGeneration, settlement.LayoutTarget); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("acknowledged generation allowed another Local search: %v", err)
		}
	})

	t.Run("Local miss without a MusicBrainz run also records review", func(t *testing.T) {
		// Restore the outage ACK for the late edition below.
		restore(t, `UPDATE incoming_matching_generation SET requested_generation=?, reconciled_generation=?,
			local_catalog_result=?::jsonb WHERE group_id=?`, settlement.ObservedRequestGeneration,
			settlement.ObservedRequestGeneration, acknowledgedMiss, settlement.GroupID)
		restore(t, `DELETE FROM catalog_policy WHERE code='musicbrainz'`)
		if err := persistence.NewSetupManagerRepository(run.db).SetCatalogPolicy(run.ctx, "musicbrainz", 10, false); err != nil {
			t.Fatal(err)
		}
		if err := run.db.RunInTx(run.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{settlement.GroupID})
		}); err != nil {
			t.Fatal(err)
		}
		next := settlement
		next.ObservedRequestGeneration++
		if err := restarted.SaveLocalCatalogResult(run.ctx, next.GroupID, next.ObservedRequestGeneration, local); err != nil {
			t.Fatal(err)
		}
		if err := restarted.ResolveCatalogSelection(run.ctx, next.GroupID, next.ObservedRequestGeneration); err != nil {
			t.Fatal(err)
		}
		assertAutomaticLocalFallbackManualSettlement(t, run, next, true)
	})

	t.Run("only a changed Local edition can apply after the outage ACK", func(t *testing.T) {
		ctx, groupID, generation := run.ctx, settlement.GroupID, settlement.ObservedRequestGeneration
		restarted.WithRiverInserter(openScanEnqueueRiver(t, run.db))
		// An unrelated grouping pass changes the epoch, not this group's inputs.
		if _, err := run.db.NewRaw(`UPDATE incoming_grouping_state SET revision=revision+1 WHERE singleton`).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		result := uniqueLocalResult(t, run, restarted, generation)
		intent, err := result.LocalIntent(groupID)
		if err != nil {
			t.Fatal(err)
		}
		commit := persistence.AutomaticLocalFallbackCommit{
			GroupID: groupID, ObservedRequestGeneration: generation, OutageRunID: settlement.OutageRunID,
			ProviderReleaseID: result.ReleaseIDs[0], Assignments: intent.Assignments, LayoutTarget: result.LayoutTarget,
			HeaderDigest: result.HeaderDigest, ReleaseIDs: result.ReleaseIDs, LayoutDigest: result.LayoutDigest,
		}
		if _, err := restarted.ApplyAutomaticLocalFallback(ctx, commit); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("ordinary apply after ACK: %v", err)
		}
		// Read after changing the proof so the batch CAS itself still matches.
		for field, value := range map[string]any{"outage_run_id": uuid.New(), "generation": generation - 1} {
			t.Run("stale "+field, func(t *testing.T) {
				if _, err := run.db.NewRaw(`UPDATE incoming_matching_generation SET local_catalog_result=
					local_catalog_result || jsonb_build_object(?::text, ?) WHERE group_id=?`, field, value, groupID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				restore(t, `UPDATE incoming_matching_generation SET local_catalog_result=?::jsonb WHERE group_id=?`, acknowledgedMiss, groupID)
				stale := result
				stale.Changes = readOnePendingEdition(t, run, restarted, generation)
				if err := restarted.SaveLocalCatalogResult(ctx, groupID, generation, stale); err != nil {
					t.Fatal(err)
				}
				readOnePendingEdition(t, run, restarted, generation) // A stale proof must leave the edition pending.
			})
		}
		// A failed edit must preserve the outage ACK for the next edit.
		key := strings.Repeat("d", 64)
		failed, err := restarted.CompareIncomingLocal(ctx, groupID, generation, key, func() error { return context.DeadlineExceeded })
		if !failed || err != nil {
			t.Fatalf("record Local failure: %v, %v", failed, err)
		}
		probe := result
		probe.Evidence, probe.Failure = nil, &persistence.LocalComparisonFailure{Digest: key}
		if err := restarted.SaveLocalCatalogResult(ctx, groupID, generation, probe); err != nil {
			t.Fatal(err)
		}
		var encoded string
		if err := run.db.NewRaw(`SELECT local_catalog_result::text FROM incoming_matching_generation
			WHERE group_id=? AND pending_local_editions='{}' AND requested_generation=reconciled_generation`, groupID).Scan(ctx, &encoded); err != nil {
			t.Fatal(err)
		}
		var saved persistence.LocalCatalogResult
		if err := json.Unmarshal([]byte(encoded), &saved); err != nil || saved.Failure == nil || saved.Failure.Digest != key || len(saved.Evidence) != 0 {
			t.Fatalf("Local failure became a miss: %v", err)
		}
		if err := restarted.ValidateLocalBeforeMusicBrainzForTest(ctx, groupID, saved); err != nil {
			t.Fatal(err)
		}
		saved.Failure.ChangedDigest = "stale"
		if err := restarted.ValidateLocalBeforeMusicBrainzForTest(ctx, groupID, saved); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("stale Local failure released MB: %v", err)
		}
		if saved.OutageRunID == nil || *saved.OutageRunID != settlement.OutageRunID {
			t.Fatalf("failed edit lost outage receipt: %v", saved.OutageRunID)
		}
		// Change the candidate without rewriting the group's saved result.
		edit := func(title string) {
			t.Helper()
			if _, err := run.db.NewRaw(`WITH edited AS (
				UPDATE provider_release SET title=? WHERE id=? RETURNING id
			) UPDATE incoming_matching_generation SET pending_local_editions=
				jsonb_build_object(edited.id::text, ?::text) FROM edited WHERE group_id=?`,
				title, result.ReleaseIDs[0], uuid.NewString(), groupID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			result.Changes = readOnePendingEdition(t, run, restarted, generation)
			selection, err := restarted.LocalEditionFinalists(ctx, result.Changes.IDs)
			if err != nil || selection.HeaderDigest == result.HeaderDigest {
				t.Fatalf("expected a changed Local edition: %v", err)
			}
			result.HeaderDigest, result.LayoutDigest = selection.HeaderDigest, selection.Layouts.Digest
		}
		edit("Unrelated Edition")
		if !result.Changes.RefreshMiss {
			t.Fatal("failed Local comparison did not request fresh evidence")
		}
		miss := result
		miss.Evidence = evidence
		if err := restarted.SaveLocalCatalogResult(ctx, groupID, generation, miss); err != nil {
			t.Fatal(err)
		}
		var consumed bool
		if err := run.db.NewRaw(`SELECT pending_local_editions='{}' AND local_catalog_result->>'outage_run_id'=?::text
			AND local_catalog_result->'evidence'=?::jsonb AND NOT jsonb_exists(local_catalog_result, 'failure')
			FROM incoming_matching_generation WHERE group_id=?`, settlement.OutageRunID, string(evidence), groupID).Scan(ctx, &consumed); err != nil || !consumed {
			t.Fatalf("miss after failure left a pending edit or lost outage receipt: %v", err)
		}
		edit("Edited Fixture Album")
		commit.HeaderDigest, commit.LayoutDigest = result.HeaderDigest, result.LayoutDigest
		if err := restarted.SaveLocalCatalogResult(ctx, groupID, generation, result); err != nil {
			t.Fatal(err)
		}
		got, err := restarted.ApplyAutomaticLocalFallback(ctx, commit)
		if err != nil || !got.Replayed || got.LocalReleaseID == uuid.Nil || got.RecheckID == uuid.Nil {
			t.Fatalf("late Local apply did not persist the outage receipt: %+v, %v", got, err)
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

func readOnePendingEdition(t *testing.T, run *automaticArtistReviewDelivery, restarted *persistence.IncomingMatchCandidateRepository, generation int64) *persistence.LocalEditionChanges {
	ctx, groupID := run.ctx, run.source.group.ID
	t.Helper()
	changes, err := restarted.ReadLocalEditionChanges(ctx, groupID, generation, true)
	if err != nil || changes == nil || len(changes.IDs) != 1 {
		t.Fatalf("expected one pending Local edition after ACK: %v", err)
	}
	return changes
}

func uniqueLocalResult(t *testing.T, run *automaticArtistReviewDelivery, restarted *persistence.IncomingMatchCandidateRepository, generation int64) persistence.LocalCatalogResult {
	t.Helper()
	ctx, groupID := run.ctx, run.source.group.ID
	catalog := persistence.NewLocalProviderRepository(run.db, localprovider.NewRepository(run.db))
	trackID := uuid.New()
	if err := catalog.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		artist, err := catalog.Save(ctx, tx, persistence.LocalProviderItem{Kind: "artist", Name: "Fixture Artist"}, true)
		if err != nil {
			return err
		}
		credits := []catalogdb.Credit{{ArtistID: artist, Name: "Fixture Artist"}}
		recording, err := catalog.Save(ctx, tx, persistence.LocalProviderItem{
			Kind: "recording", Title: "Fixture Track", Credits: credits,
		}, true)
		if err != nil {
			return err
		}
		_, err = catalog.Save(ctx, tx, persistence.LocalProviderItem{
			Kind: "release", Title: "Fixture Album", Credits: credits,
			Tracks: []persistence.LocalProviderTrack{{ID: trackID, RecordingID: recording}},
		}, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	changes := readOnePendingEdition(t, run, restarted, generation)
	selection, err := restarted.LocalEditionFinalists(ctx, changes.IDs)
	if err != nil || len(selection.Layouts.Releases) != 1 {
		t.Fatalf("read Local finalist: %v", err)
	}
	release := selection.Layouts.Releases[0]
	unique, err := json.Marshal(map[string]any{"evaluation_decision": map[string]any{
		"version": persistence.MatchingDecisionVersion, "group_id": groupID, "outcome": "unique",
		"selected_release": map[string]any{"provider_release_id": release.ID, "provider_release_key": release.ProviderKey},
		"assignments": []domain.MatchingAssignment{
			{FileMemberID: run.source.memberA, ProviderTrackID: trackID, Medium: 1, Position: 1},
			{FileMemberID: run.source.memberB, ProviderTrackID: trackID, Medium: 1, Position: 1},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	current, err := restarted.CaptureMatchingLayoutTarget(ctx, groupID)
	if err != nil {
		t.Fatal(err)
	}
	result := persistence.LocalCatalogResult{
		Changes: changes, LayoutTarget: current.Evidence, Evidence: unique,
		HeaderDigest: selection.HeaderDigest, ReleaseIDs: changes.IDs, LayoutDigest: selection.Layouts.Digest,
	}

	return result
}

// The outage and the saved decision must be committed separately. PostgreSQL
// proves the durable wake and the publication receipt survive a redelivery.
func TestScheduledArtistOutageResumesSavedLocal(t *testing.T) {
	t.Parallel()
	t.Run("returned composition", func(t *testing.T) {
		run := prepareAutomaticArtistDeliveryWithSetup(t, nil, true, func(ctx context.Context, db *bun.DB, source *incomingMatchFixture) {
			if _, err := db.ExecContext(ctx, `WITH corrected AS (
				UPDATE incoming_group SET manual=true WHERE id=? RETURNING id
			) INSERT INTO incoming_group_matching_authority(group_id,mode,revision)
				SELECT id,'automatic',2 FROM corrected`, source.group.ID); err != nil {
				t.Fatal(err)
			}
		})
		checkScheduledArtistOutage(t, run, true)
	})
	checkScheduledArtistOutage(t, prepareAutomaticArtistOutageDelivery(t), false)
}

func checkScheduledArtistOutage(t *testing.T, run *automaticArtistReviewDelivery, returned bool) {
	t.Helper()
	ctx, groupID, runID := run.ctx, run.source.group.ID, run.admission.OriginalRunID
	generation := markScheduledArtistRun(t, run)
	candidates := persistence.NewIncomingMatchCandidateRepository(run.db).WithRiverInserter(openScanEnqueueRiver(t, run.db))
	result := uniqueLocalResult(t, run, candidates, generation)
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.db.NewRaw(`UPDATE incoming_matching_generation SET pending_local_editions='{}',
		local_catalog_result=?::jsonb||jsonb_build_object('generation',requested_generation)
		WHERE group_id=?`, string(raw), groupID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := run.db.NewRaw(`DELETE FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	changed, err := run.repository.FailMatchingDelivery(ctx, runID, 1, run.jobID, run.claim, "Unavailable", deliverydiagnostic.Facts{})
	if err != nil || !changed {
		t.Fatalf("scheduled outage: %t, %v", changed, err)
	}
	inventory := persistence.NewSourceInventoryRepository(run.db)
	if returned {
		// No outage grant is issued. Model an outstanding wake with the
		// exact run token: even this must not authorize the saved winner.
		var owner uuid.UUID
		if err := run.db.NewRaw(`UPDATE catalog_search_schedule SET delivery_id=run_id,retry_after=now()+interval '1 hour'
			WHERE run_id=? AND delivery_id IS NULL RETURNING group_id`, runID).Scan(ctx, &owner); err != nil || owner != groupID {
			t.Fatalf("unexpected outage grant for a returned composition: %v", err)
		}
	}
	requests, err := inventory.ReadPendingCurrentRequests(ctx)
	if err != nil || len(requests) != 1 || !requests[0].ResumeScheduledLocal || requests[0].ScheduledSearchID != runID || requests[0].RequestedGeneration != generation {
		t.Fatalf("scheduled failure opened a new search: %+v, %v", requests, err)
	}
	for range 2 {
		if err := candidates.ResumeScheduledLocal(ctx, groupID, generation, runID); err != nil {
			t.Fatal(err)
		}
		if returned {
			if pending, err := inventory.ReadPendingCurrentRequests(ctx); err != nil || len(pending) != 0 {
				t.Fatalf("outage wake remained pending: %+v, %v", pending, err)
			}
			continue
		}
		var applied bool
		if err := run.db.NewRaw(`SELECT m.requested_generation=m.reconciled_generation AND m.requested_generation=?
			AND m.catalog_apply_receipt->>'code'='local' AND s.last_success_at IS NULL
			AND s.retry_after>now() AND s.delivery_id IS NULL AND op.state='failed' AND op.safe_error IS NOT NULL
			FROM incoming_matching_generation m JOIN catalog_search_schedule s ON s.group_id=m.group_id
			JOIN operation op ON op.id=s.run_id WHERE s.run_id=?`, generation, runID).Scan(ctx, &applied); err != nil || !applied {
			t.Fatalf("saved Local decision or MB retry lost: %v", err)
		}
	}
	if returned {
		var retry time.Time
		var source persistence.AutomaticFallbackProviderSource
		if err := run.db.NewRaw(`SELECT s.retry_after,p.id,p.provider_id,p.endpoint,p.configuration_identity
			FROM catalog_search_schedule s JOIN incoming_matching_generation m USING(group_id)
			JOIN provider_source p ON p.id=s.source_id
			WHERE s.run_id=? AND s.delivery_id IS NULL AND s.last_success_at IS NULL AND s.retry_after>now()
			AND m.catalog_apply_receipt IS NULL AND m.requested_generation=m.reconciled_generation
			AND m.requested_generation=? AND NOT EXISTS (SELECT FROM track_source)`, runID, generation).
			Scan(ctx, &retry, &source.ID, &source.ProviderID, &source.Endpoint, &source.ConfigurationIdentity); err != nil {
			t.Fatalf("outage wake changed rights or lost its retry: %v", err)
		}
		if err := run.cache.ScheduleIncomingCatalogSearch(ctx, "musicbrainz", &source, retry); err != nil {
			t.Fatal(err)
		}
		next, err := inventory.ReadPendingCurrentRequests(ctx)
		if err != nil || len(next) != 1 || next[0].ResumeScheduledLocal || next[0].ScheduledCatalog != "musicbrainz" ||
			next[0].ScheduledSearchID == uuid.Nil || next[0].ScheduledSearchID == runID {
			t.Fatalf("expected a fresh scheduled search: %+v, %v", next, err)
		}
	}
}
