//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	"github.com/uptrace/bun"
)

// Exercise the current delivery's materialization and savepoint without
// creating a River delivery and receipt for every change to live inputs.
func (repository *SetupManagerRepository) MaterializeCurrentArtistOperationForTest(ctx context.Context, runID, groupID uuid.UUID, mode, revision string) (string, error) {
	intent := currentArtistApplyIntent{
		SchemaVersion: CurrentArtistApplySchemaVersion, ApplyOperationID: uuid.New(),
		ParentRunID: runID, GroupID: groupID, Mode: mode, EvaluationRevision: revision,
	}
	var outcome string
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, false); err != nil {
			return err
		}
		header, err := readIncomingMatchEvaluationHeader(ctx, tx, groupID)
		if err != nil {
			return err
		}
		decision, err := currentAutomaticApplyDecision(header)
		if err != nil || header.EvaluationRevision != revision || header.TargetRunID != runID || header.ResultKind != mode {
			outcome = "review_required"
			return nil
		}
		input, err := readCurrentArtistCalculationInput(ctx, tx, uuid.Nil, groupID, []string{decision.SelectedRelease.ProviderReleaseKey}, true)
		if applyInputsUnavailable(err) {
			outcome = "review_required"
			return nil
		}
		if err != nil {
			return err
		}
		header, err = lockCurrentArtistEvaluationHeader(ctx, tx, groupID, revision)
		if err != nil {
			return err
		}
		outcome, err = repository.materializeCurrentArtistOperationTx(ctx, tx, intent, header, input)
		return err
	})
	return outcome, err
}

// Reuse the real publisher fixtures to exercise the negative evidence fence
// without constructing an unrelated Local album in each fixture.
func (repository *SetupManagerRepository) ValidateCatalogMissForTest(ctx context.Context, groupID, runID uuid.UUID) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return validateCatalogMusicBrainzMiss(ctx, tx, groupID, runID)
	})
}

func (repository *IncomingMatchCandidateRepository) ValidateLocalBeforeMusicBrainzForTest(ctx context.Context, groupID uuid.UUID, result LocalCatalogResult) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return result.validateBeforeMusicBrainz(ctx, tx, groupID)
	})
}

// Exercise the commit fence while the actual River claim and score reservation
// are live. Roll back the synthetic catalog so the original delivery can finish.
func (repository *SetupManagerRepository) CheckRecheckPublicationForTest(t *testing.T, id uuid.UUID, jobID int64,
	input CurrentArtistCalculationInput, header IncomingMatchEvaluationHeader, evidence json.RawMessage, project MatchingApplyKey,
) {
	t.Helper()
	ctx, group, run := t.Context(), header.GroupID, header.TargetRunID
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// A repeated delivery during the claim is a no-op, even before publication.
	must(repository.ReevaluateMatching(ctx, id, jobID, 1, project, func(context.Context, CurrentArtistCalculationInput, IncomingMatchEvaluationHeader) (json.RawMessage, error) {
		return nil, errors.New("claimed delivery repeated scoring")
	}))
	tx, err := repository.db.BeginTx(ctx, nil)
	must(err)
	defer tx.Rollback()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.ExecContext(ctx, query, args...)
		must(err)
	}
	state := matchingRecheck{
		intent: currentArtistApplyIntent{ApplyOperationID: id, GroupID: group, ParentRunID: run, EvaluationRevision: header.EvaluationRevision, Mode: header.ResultKind},
		jobID:  jobID, attempt: 1, evidence: evidence,
		check: matchingApplyCheck{project: project, recheck: true, confirmed: true, header: header, cards: applyCardKeys(input), witness: input.Witness},
	}
	state.key, err = project(ctx, input, header)
	must(err)
	state.check.key = state.key
	must(tx.NewRaw("SELECT nextval('public.incoming_match_calculation_start_seq')").Scan(ctx, &state.start.Order))
	var generation int64
	must(tx.NewRaw(`UPDATE incoming_matching_generation SET requested_generation=greatest(requested_generation,1),
		reconciled_generation=greatest(requested_generation,1) WHERE group_id=? AND current_run_id=?
		AND blocked_mb_scores->>?::text=?::text AND catalog_apply_receipt IS NULL RETURNING requested_generation`,
		group, run, state.key, jobID).Scan(ctx, &generation))
	exec(`UPDATE matching_run_target SET reconciliation_generation=? WHERE run_id=? AND group_id=?`, generation, run, group)
	exec(`INSERT INTO catalog_policy(code,priority,enabled) VALUES ('local',1,true)
		ON CONFLICT(code) DO UPDATE SET priority=1, enabled=true`)
	catalog := NewLocalProviderRepository(tx, local.NewRepository(tx))
	save := func(item LocalProviderItem) uuid.UUID {
		t.Helper()
		key, err := catalog.save(ctx, tx, item, true)
		must(err)
		return key
	}
	artist := save(LocalProviderItem{Kind: "artist", Name: "Fixture Artist"})
	credits := []catalogdb.Credit{{ArtistID: artist, Name: "Fixture Artist"}}
	recording := save(LocalProviderItem{Kind: "recording", Title: "Fixture Track", Credits: credits})
	track := uuid.New()
	edition := save(LocalProviderItem{Kind: "release", Title: "Fixture Album", Credits: credits, Tracks: []LocalProviderTrack{{ID: track, RecordingID: recording}}})
	origin := DecisionOriginLocalFallback
	owner := materializationAuthority{method: "automatic", decisionOrigin: &origin, bindings: make(matchingBindingChanges)}
	album, _, err := ensureLocalRelease(ctx, tx, localProviderID, edition, "Fixture Album", owner)
	must(err)
	_, _, _, _, err = ensureLocalTrack(ctx, tx, localProviderID, track, recording, album, 0, 0, "Fixture Track", "Fixture Track", matchingPositionValues{}, owner)
	must(err)
	_, err = saveAutomaticEdition(ctx, tx, album)
	must(err)
	target, captures, _, err := CaptureMatchingLayoutTargetTx(ctx, tx, group)
	must(err)
	var position uuid.UUID
	must(tx.NewRaw(`INSERT INTO track_publication(position_id,source_sha256,source_probe_result_id,epoch,generation,
		relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
		SELECT p.id,m.source_sha256,m.id,n.output_epoch,gen_random_uuid(),'fixture.flac','{}','{}','{}','{}',1,now()
		FROM release_track p CROSS JOIN publication_namespace_state n CROSS JOIN media_probe_result m
		WHERE p.release_id=? AND n.singleton AND m.source_sha256=? AND m.ffprobe_json IS NOT NULL RETURNING position_id`,
		album, *captures[0].MediaVariantID).Scan(ctx, &position))
	headers, err := readMatchingLocalSelectionHeadersTx(ctx, tx)
	must(err)
	layout, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, []uuid.UUID{edition})
	must(err)
	receipt := catalogApplyReceipt{Generation: generation, Code: "local", OperationID: uuid.New(), LocalReleaseID: album, ProviderReleaseID: edition,
		Digest: strings.Repeat("a", 64), Positions: make(map[domain.MediaVariantID]catalogPosition)}
	var pairs []FrozenMatchingAssignment
	for _, c := range captures {
		if _, ok := receipt.Positions[*c.VariantID]; !ok {
			receipt.Positions[*c.VariantID] = catalogPosition{position, track}
			pairs = append(pairs, FrozenMatchingAssignment{FileMemberID: *c.VariantID, ProviderTrackID: track, Medium: 1, Position: 1})
		}
	}
	localEvidence, err := json.Marshal(map[string]any{"evaluation_decision": map[string]any{
		"version": MatchingDecisionVersion, "group_id": group, "outcome": "unique", "assignments": pairs,
		"selected_release": map[string]any{"provider_release_id": edition, "provider_release_key": layout.Releases[0].ProviderKey},
	}})
	must(err)
	raw, err := json.Marshal(struct {
		Generation int64 `json:"generation"`
		LocalCatalogResult
	}{generation, LocalCatalogResult{LayoutTarget: target, Evidence: localEvidence, HeaderDigest: headers.Digest, ReleaseIDs: []uuid.UUID{edition}, LayoutDigest: layout.Digest}})
	must(err)
	exec(`UPDATE incoming_matching_generation SET local_catalog_result=?::jsonb WHERE group_id=?`, string(raw), group)
	var attempts, scores int
	original := repository.secondaryScorer
	defer repository.SetSecondaryScorer(original)
	repository.SetSecondaryScorer(func(ctx context.Context, code string, current PublishedAlbum) (PublishedSearchResult, error) {
		attempts++
		if code != "musicbrainz" || current.AdmitEdition == nil || len(current.Positions) != 1 {
			t.Fatal("expected the secondary comparison of the Local CURRENT")
		}
		if err := current.AdmitEdition(strings.Repeat("b", 64)); err != nil {
			return PublishedSearchResult{}, err
		}
		scores++
		return PublishedSearchResult{}, context.DeadlineExceeded
	})
	snapshot := func() string {
		t.Helper()
		var value string
		must(tx.NewRaw(`SELECT jsonb_build_array(to_jsonb(g),to_jsonb(r),to_jsonb(e),
			(SELECT jsonb_agg(to_jsonb(j) ORDER BY id) FROM river_job j),
			(SELECT jsonb_agg(to_jsonb(b) ORDER BY provider_release_id) FROM provider_local_release b),
			(SELECT jsonb_agg(to_jsonb(b) ORDER BY provider_track_id) FROM provider_local_track b),
			(SELECT jsonb_agg(to_jsonb(s) ORDER BY id) FROM track_source s),
			(SELECT jsonb_agg(to_jsonb(p) ORDER BY position_id) FROM track_publication p))::text
			FROM incoming_matching_generation g JOIN matching_apply_request r USING(group_id)
			JOIN incoming_match_evaluation e USING(group_id) WHERE g.group_id=? AND r.apply_operation_id=?`, group, id).Scan(ctx, &value))
		return value
	}
	// Without a receipt the same CURRENT must prevent first materialization.
	claimed := snapshot()
	exec("SAVEPOINT before_review")
	must(runEditionTx(ctx, tx, nil, func(nested bun.Tx, a *editionAttempt) error {
		return repository.fenceMatchingRecheck(ctx, nested, a, &state)
	}))
	var reviewed bool
	must(tx.NewRaw(`SELECT g.catalog_apply_receipt IS NULL AND g.committed_current_artist_order=?
		AND g.requested_generation=? AND g.reconciled_generation=? AND r.recheck_job_id IS NULL
		AND NOT EXISTS(SELECT FROM track_source) AND NOT EXISTS(SELECT FROM provider_local_release WHERE local_release_id=? AND provider_id<>?)
		FROM incoming_matching_generation g JOIN matching_apply_request r USING(group_id)
		WHERE g.group_id=? AND r.apply_operation_id=?`, state.start.Order, generation, generation, album, localProviderID, group, id).Scan(ctx, &reviewed))
	choice, err := readCatalogSelection(ctx, tx, group)
	must(err)
	if !reviewed || attempts != 0 || choice.code != "local" || choice.pending || choice.runID != run {
		t.Fatalf("recheck disposition: reviewed=%v attempts=%d choice=%q pending=%v", reviewed, attempts, choice.code, choice.pending)
	}
	if err := guardMatchingFirstPublication(ctx, tx, localProviderID, edition, []domain.MediaVariantID{*captures[0].MediaVariantID}); !errors.Is(err, ErrMatchingAlbumReview) {
		t.Fatalf("expected CURRENT to prevent first materialization: %v", err)
	}
	exec("ROLLBACK TO SAVEPOINT before_review")
	if snapshot() != claimed {
		t.Fatal("review probe changed the live recheck reservation")
	}

	// An existing receipt would stop verifyMatchingApply. Exercise the shared
	// late publisher independently, starting from the post-admission snapshot.
	must(markCatalogApplied(ctx, tx, group, receipt))
	before := snapshot()
	for i := range 2 {
		err := runEditionTx(ctx, tx, nil, func(nested bun.Tx, a *editionAttempt) error {
			secondary, err := a.beginSecondary(ctx, nested, group, "musicbrainz")
			if err != nil {
				return err
			}
			if err := clearAutomaticScore(secondary, nested, group, state.key, jobID); err != nil {
				return err
			}
			if err := releaseMatchingRecheck(secondary, nested, id, jobID); err != nil {
				return err
			}
			return repository.publishMatchingRecheck(secondary, nested, state.intent, state.check, input, state.start.Order, evidence)
		})
		if !errors.Is(err, ErrEditionScoreBlocked) || errors.Is(err, context.DeadlineExceeded) != (i == 0) || attempts != i+1 || scores != 1 || snapshot() != before {
			t.Fatalf("secondary publication %d attempts=%d scores=%d err=%v", i, attempts, scores, err)
		}
	}
}
