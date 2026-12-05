//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

func TestCanonicalExhaustedFallbackReviewRefresh(t *testing.T) {
	testAutomaticFallbackFiniteFlowWithDatabase(t, false, false, false, false, nil, nil, nil, nil, false, false, false, false, true, true)
}

func assertCanonicalFallbackReviewRefresh(t *testing.T, ctx context.Context, db *bun.DB, repository *persistence.SetupManagerRepository,
	grouping *persistence.IncomingGroupingRepository, cache *persistence.ProviderCacheRepository, registry *settings.Registry,
	source persistence.ProviderSource, groupID, runID uuid.UUID, waitRevision int64, requests *atomic.Int64,
) {
	t.Helper()
	if _, err := db.NewRaw(`UPDATE river_job SET state='completed',finalized_at=now()
		WHERE finalized_at IS NULL AND id IN (SELECT river_job_id FROM matching_delivery WHERE run_id=?)`, runID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var requested int64
	if err := db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &requested); err != nil {
		t.Fatal(err)
	}
	if requested > 0 {
		if err := persistence.NewSourceInventoryRepository(db).AcknowledgeCurrentRequest(ctx, groupID, requested); err != nil {
			t.Fatal(err)
		}
	}
	candidates := persistence.NewIncomingMatchCandidateRepository(db)
	before, _, err := candidates.Get(ctx, groupID)
	if err != nil || before == nil || before.CanonicalDependencies == nil {
		t.Fatalf("read canonical exhausted review: before=%+v err=%v", before, err)
	}
	seal, found, err := repository.GetMatchingFallbackAuthoritySeal(ctx, runID, waitRevision)
	if err != nil || !found || len(seal.ProofHistory) == 0 {
		t.Fatalf("read exhausted seal: found=%v seal=%+v err=%v", found, seal, err)
	}
	receipt, err := repository.GetMatchingFallbackCalculationReceipt(ctx, runID, seal.ProofHistory[len(seal.ProofHistory)-1].AcquisitionRevision)
	if err != nil || receipt == nil {
		t.Fatalf("read terminal calculation: receipt=%+v err=%v", receipt, err)
	}
	var stage persistence.MatchingFallbackCalculationContext
	if err := json.Unmarshal(receipt.Context, &stage); err != nil || len(stage.LookupReceipts) == 0 {
		t.Fatalf("read terminal lookup: stage=%+v err=%v", stage, err)
	}
	lookup := stage.LookupReceipts[0]
	replace := func(title string) {
		t.Helper()
		var release map[string]json.RawMessage
		if err := json.Unmarshal(lookup.Payload, &release); err != nil {
			t.Fatal(err)
		}
		release["title"], err = json.Marshal(title)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(release)
		if err != nil {
			t.Fatal(err)
		}
		graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := cache.BeginRefresh(ctx, source.ID, lookup.CacheKey, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph}); err != nil {
			t.Fatalf("accept changed terminal release: %v", err)
		}
	}
	replace("Changed Unrelated Album")
	drifts, err := candidates.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 100)
	if err != nil || len(drifts) != 1 || drifts[0].GroupID != groupID {
		t.Fatalf("expected exact canonical drift: %+v err=%v", drifts, err)
	}
	scope, found, err := repository.LoadCanonicalFallbackMatchingReviewRefresh(ctx, drifts[0])
	if err != nil || !found {
		t.Fatalf("load canonical fallback witness: found=%v err=%v", found, err)
	}
	var sets []persistence.MatchingCanonicalDependencies
	for _, historical := range scope.History {
		var keys []persistence.MatchingCanonicalKey
		for _, id := range historical.CanonicalUniverse.ReleaseIDs {
			keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
		}
		data, err := cache.ReadCanonicalMatchingData(ctx, before.CanonicalDependencies.Scope, keys, nil)
		if err != nil || len(data.Missing) != 0 {
			t.Fatalf("read consulted headers: %+v err=%v", data, err)
		}
		sets = append(sets, data.Dependencies)
		if ids := historical.AcceptedShortlist.RankedReleaseIDs; len(ids) != 0 {
			graph, err := cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, source.ConfigurationIdentity, ids, nil)
			if err != nil || graph.CanonicalDependencies == nil {
				t.Fatalf("read consulted scoring graph: %+v err=%v", graph, err)
			}
			sets = append(sets, *graph.CanonicalDependencies)
		}
	}
	expected, err := persistence.MergeMatchingCanonicalDependencies(sets...)
	if err != nil {
		t.Fatal(err)
	}
	counts := func() [5]int64 {
		t.Helper()
		var c [5]int64
		if err := db.NewRaw(`SELECT (SELECT count(*) FROM operation), (SELECT count(*) FROM matching_apply_request),
			(SELECT count(*) FROM track_source), (SELECT count(*) FROM incoming_matching_reconcile_event),
			(SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?)`, groupID).Scan(ctx, &c[0], &c[1], &c[2], &c[3], &c[4]); err != nil {
			t.Fatal(err)
		}
		return c
	}
	countBefore, requestsBefore := counts(), requests.Load()
	evaluator := service.NewMatchingEvaluationService(service.NewIncomingGroups(grouping), grouping, cache, candidates, registry)
	detector := service.NewArtistMatchingReviewRefreshDetector(repository, evaluator, repository)
	if err := detector.Refresh(ctx); err != nil {
		t.Fatalf("refresh exhausted fallback: %v", err)
	}
	after, _, err := candidates.Get(ctx, groupID)
	if err != nil || after == nil || after.CanonicalReviewStale || after.EvaluationRevision == before.EvaluationRevision ||
		after.CanonicalDependencies == nil || !reflect.DeepEqual(*after.CanonicalDependencies, expected) {
		t.Fatalf("fresh exact-prefix review: before=%+v after=%+v expected=%+v err=%v", before, after, expected, err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(after.EvaluationEvidence, &envelope); err != nil || len(envelope["review_proposal"]) == 0 ||
		len(envelope["canonical_fallback_review"]) == 0 {
		t.Fatalf("missing standard review provenance: evidence=%s err=%v", after.EvaluationEvidence, err)
	}
	var indexCount int
	if err := db.NewRaw(`SELECT count(*) FROM incoming_match_canonical_dependency WHERE group_id=? AND evaluation_revision=?`, groupID, after.EvaluationRevision).Scan(ctx, &indexCount); err != nil ||
		indexCount != len(expected.Entities)+len(expected.Discographies) {
		t.Fatalf("dependency index count=%d expected=%d err=%v", indexCount, len(expected.Entities)+len(expected.Discographies), err)
	}
	if got := counts(); got != countBefore || requests.Load() != requestsBefore {
		t.Fatalf("review caused work: counts=%v -> %v search HTTP=%d -> %d", countBefore, got, requestsBefore, requests.Load())
	}
	replace("Changed Again Unrelated Album")
	drifts, err = candidates.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 100)
	if err != nil || len(drifts) != 1 || drifts[0].EvaluationRevision != after.EvaluationRevision {
		t.Fatalf("repeat drift is not indexed: %+v err=%v", drifts, err)
	}
	_, found, err = repository.LoadCanonicalFallbackMatchingReviewRefresh(ctx, drifts[0])
	if err != nil || !found {
		t.Fatalf("reload refreshed fallback review: found=%v err=%v", found, err)
	}
	if err := detector.Refresh(ctx); err != nil {
		t.Fatalf("refresh second canonical drift: %v", err)
	}
	second, _, err := candidates.Get(ctx, groupID)
	if err != nil || second == nil || second.CanonicalReviewStale || second.CanonicalDependencies == nil ||
		second.EvaluationRevision == after.EvaluationRevision || second.EvaluationRevision == before.EvaluationRevision ||
		reflect.DeepEqual(second.CanonicalDependencies, after.CanonicalDependencies) {
		t.Fatalf("second fresh review: previous=%+v second=%+v err=%v", after, second, err)
	}
	var secondEnvelope struct {
		ReviewProposal json.RawMessage `json:"review_proposal"`
		Marker         struct {
			Version int `json:"version"`
		} `json:"provider_refresh_review"`
		Provenance struct {
			Version      int       `json:"version"`
			RunID        uuid.UUID `json:"run_id"`
			WaitRevision int64     `json:"wait_revision"`
			SealDigest   string    `json:"seal_digest"`
		} `json:"canonical_fallback_review"`
	}
	if err := json.Unmarshal(second.EvaluationEvidence, &secondEnvelope); err != nil ||
		len(secondEnvelope.ReviewProposal) == 0 || secondEnvelope.Marker.Version != 1 ||
		secondEnvelope.Provenance.Version != 1 || secondEnvelope.Provenance.RunID != runID ||
		secondEnvelope.Provenance.WaitRevision != waitRevision || secondEnvelope.Provenance.SealDigest != seal.Digest {
		t.Fatalf("second review provenance: evidence=%s err=%v", second.EvaluationEvidence, err)
	}
	drifts, err = candidates.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 100)
	if err != nil || len(drifts) != 0 {
		t.Fatalf("second review remains drifted: %+v err=%v", drifts, err)
	}
	var releasePayload struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(lookup.Payload, &releasePayload); err != nil || releasePayload.ID == "" {
		t.Fatalf("decode terminal release id: %+v err=%v", releasePayload, err)
	}
	graph, err := cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, source.ConfigurationIdentity, []string{releasePayload.ID}, nil)
	if err != nil || len(graph.Releases) != 1 || len(graph.Releases[0].Tracks) != 1 {
		t.Fatalf("read terminal release for preview: %+v err=%v", graph, err)
	}
	review, err := candidates.GetReviewSnapshot(ctx, groupID)
	if err != nil || review == nil || len(review.Members) == 0 {
		t.Fatalf("read members for preview: %+v err=%v", review, err)
	}
	track := graph.Releases[0].Tracks[0]
	assignments := []persistence.MatchingManualAssignment{{FileMemberID: review.Members[0], ProviderTrackID: track.ID, Medium: 1, Position: 1}}
	releaseID := graph.Releases[0].ID
	if _, err := candidates.PreviewMatchingManual(ctx, groupID, after.EvaluationRevision, releaseID, assignments); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("old revision preview error=%v, want conflict", err)
	}
	preview, err := candidates.PreviewMatchingManual(ctx, groupID, second.EvaluationRevision, releaseID, assignments)
	if err != nil || preview.ProviderReleaseID != releaseID || preview.SelectedRelease.Title != "Changed Again Unrelated Album" {
		t.Fatalf("fresh terminal release preview=%+v err=%v", preview, err)
	}
	if got := counts(); got != countBefore || requests.Load() != requestsBefore {
		t.Fatalf("repeated refresh or preview caused work: counts=%v -> %v search HTTP=%d -> %d", countBefore, got, requestsBefore, requests.Load())
	}
}
