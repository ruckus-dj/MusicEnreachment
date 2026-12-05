//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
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

func testManualLookupCanonicalReviewRefresh(t *testing.T, ctx context.Context, db *bun.DB, fixture *incomingMatchFixture,
	repository *persistence.SetupManagerRepository, grouping *persistence.IncomingGroupingRepository,
	cache *persistence.ProviderCacheRepository, registry *settings.Registry, source persistence.ProviderSource,
	identity, cacheKey string, payload json.RawMessage, requestID uuid.UUID, requests *atomic.Int32,
) {
	t.Helper()
	candidates := persistence.NewIncomingMatchCandidateRepository(db)
	before, _, err := candidates.Get(ctx, fixture.group.ID)
	if err != nil || before == nil || before.CanonicalDependencies == nil {
		t.Fatalf("read initial review: %+v, %v", before, err)
	}
	snapshot, exists, err := repository.GetManualReleaseMatchingRun(ctx, requestID)
	if err != nil || !exists || snapshot.Pending {
		t.Fatalf("read original receipt: exists=%t snapshot=%+v err=%v", exists, snapshot, err)
	}
	var releaseID uuid.UUID
	if err := db.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, source.ProviderID, fixture.releaseKeys[0]).Scan(ctx, &releaseID); err != nil {
		t.Fatal(err)
	}
	projection, err := cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, identity, []string{fixture.releaseKeys[0]}, nil)
	if err != nil || len(projection.Releases) != 1 || len(projection.Releases[0].Tracks) != 1 {
		t.Fatalf("read selected release: %+v err=%v", projection, err)
	}
	assignments := []persistence.MatchingManualAssignment{{FileMemberID: fixture.memberA, ProviderTrackID: projection.Releases[0].Tracks[0].ID, Medium: 1, Position: 1}}
	preview, err := candidates.PreviewMatchingManual(ctx, fixture.group.ID, before.EvaluationRevision, releaseID, assignments)
	if err != nil {
		t.Fatalf("preview original review: %v", err)
	}
	changed := json.RawMessage(strings.Replace(string(payload), `"Fixture Album"`, `"Changed Album"`, 1))
	if string(changed) == string(payload) {
		t.Fatal("release payload was not changed")
	}
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: changed}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := cache.BeginRefresh(ctx, source.ID, cacheKey, identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: changed, Graph: graph,
	}); err != nil {
		t.Fatalf("accept changed selected release: %v", err)
	}
	drifts, err := candidates.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 100)
	if err != nil || len(drifts) != 1 || drifts[0].GroupID != fixture.group.ID || drifts[0].EvaluationRevision != before.EvaluationRevision {
		t.Fatalf("exact canonical drift = %+v err=%v", drifts, err)
	}
	_, found, err := repository.LoadCanonicalManualMatchingReviewRefresh(ctx, drifts[0])
	if err != nil || !found {
		var details string
		_ = db.NewRaw(`SELECT concat('run=', r.state, ', active=', r.active_river_job_id,
			', pending=', (SELECT count(*) FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id WHERE d.run_id=r.id AND d.consumed_at IS NULL AND j.finalized_at IS NULL))
			FROM matching_run r JOIN manual_matching_admission a ON a.run_id=r.id WHERE a.request_id=?`, requestID).Scan(ctx, &details)
		t.Fatalf("load original manual refresh witness: found=%t err=%v %s", found, err, details)
	}
	counts := func() [5]int {
		t.Helper()
		var result [5]int
		err := db.NewRaw(`SELECT (SELECT count(*) FROM operation), (SELECT count(*) FROM matching_apply_request),
			(SELECT count(*) FROM local_release), (SELECT count(*) FROM track_source),
			(SELECT count(*) FROM publication_automatic_album)`).Scan(ctx, &result[0], &result[1], &result[2], &result[3], &result[4])
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	countBefore, requestsBefore := counts(), requests.Load()
	evaluator := service.NewMatchingEvaluationService(service.NewIncomingGroups(grouping), grouping, cache, candidates, registry)
	if err := service.NewArtistMatchingReviewRefreshDetector(repository, evaluator, repository).Refresh(ctx); err != nil {
		t.Fatalf("run periodic review detector: %v", err)
	}
	after, _, err := candidates.Get(ctx, fixture.group.ID)
	if err != nil || after == nil || after.CanonicalReviewStale || after.CanonicalDependencies == nil ||
		after.EvaluationRevision == before.EvaluationRevision || reflect.DeepEqual(after.CanonicalDependencies, before.CanonicalDependencies) {
		t.Fatalf("review was not refreshed with new dependencies: before=%+v after=%+v err=%v", before, after, err)
	}
	if after.MatchingAuthorityMode != before.MatchingAuthorityMode || after.MatchingAuthorityRevision != before.MatchingAuthorityRevision {
		t.Fatalf("refresh changed review authority: before=%+v after=%+v", before, after)
	}
	if _, err := candidates.PreviewMatchingManual(ctx, fixture.group.ID, before.EvaluationRevision, releaseID, assignments); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("old revision preview = %v, want conflict", err)
	}
	if _, err := candidates.ConfirmMatchingManual(ctx, fixture.group.ID, before.EvaluationRevision, releaseID, assignments, preview.PreviewDigest, uuid.New()); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("old preview confirmation = %v, want conflict", err)
	}
	current, err := candidates.PreviewMatchingManual(ctx, fixture.group.ID, after.EvaluationRevision, releaseID, assignments)
	if err != nil || current.ProviderReleaseID != releaseID || current.SelectedRelease.Title != "Changed Album" {
		t.Fatalf("new selected-release preview = %+v err=%v", current, err)
	}
	if _, err := candidates.PreviewMatchingManual(ctx, fixture.group.ID, after.EvaluationRevision, uuid.New(), assignments); err == nil {
		t.Fatal("new review accepted a different release")
	}
	if got := counts(); got != countBefore || requests.Load() != requestsBefore {
		t.Fatalf("refresh or previews performed forbidden work: counts %v -> %v, HTTP %d -> %d", countBefore, got, requestsBefore, requests.Load())
	}
	replayed, exists, err := repository.GetManualReleaseMatchingRun(ctx, requestID)
	digest := sha256.Sum256(payload)
	if err != nil || !exists || !reflect.DeepEqual(snapshot, replayed) || snapshot.AcceptedPayloadSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("original receipt changed: before=%+v after=%+v exists=%t err=%v", snapshot, replayed, exists, err)
	}
}
