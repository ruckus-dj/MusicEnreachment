//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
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

// verifyCanonicalArtistExactDrift starts from the worker's real sealed
// evaluation, including its eleven indexed headers and ten hydrated releases.
func verifyCanonicalArtistExactDrift(t *testing.T, ctx context.Context, db *bun.DB, cache *persistence.ProviderCacheRepository,
	repository *persistence.SetupManagerRepository, evaluator *service.MatchingEvaluationService, fetch *service.ProviderFetchService,
	groupID, sourceID uuid.UUID, configuration, losing string, requests *atomic.Int64,
) {
	t.Helper()
	results := persistence.NewIncomingMatchCandidateRepository(db)
	detector := service.NewArtistMatchingReviewRefreshDetector(repository, evaluator, repository).WithArtistRetrieval(fetch)
	type state struct {
		Revision   string `bun:"evaluation_revision"`
		Stale      bool   `bun:"canonical_review_stale"`
		ReviewOnly bool   `bun:"review_only"`
	}
	read := func() state {
		t.Helper()
		var s state
		if err := db.NewRaw(`SELECT evaluation_revision,canonical_review_stale,
			jsonb_exists(evaluation_evidence,'provider_refresh_review') AS review_only FROM incoming_match_evaluation WHERE group_id=?`, groupID).Scan(ctx, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	drift := func() []persistence.MatchingCanonicalReviewDrift {
		t.Helper()
		rows, err := results.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	save := func(id, title string) {
		t.Helper()
		const artist = "77777777-7777-4777-8777-777777777777"
		payload := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":%q,"artist-credit":[{"name":"Unrelated Artist","artist":{"id":%q,"name":"Unrelated Artist"}}],"media":[]}`, id, title, artist))
		graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := cache.BeginRefresh(ctx, sourceID, "release-lookup:"+id, configuration)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph}); err != nil {
			t.Fatal(err)
		}
	}
	counts := func() (int, int, int) {
		t.Helper()
		var applies, events, links int
		if err := db.NewRaw(`SELECT (SELECT count(*) FROM matching_apply_request),
			(SELECT count(*) FROM incoming_matching_reconcile_event),
			(SELECT count(*) FROM track_source)`).Scan(ctx, &applies, &events, &links); err != nil {
			t.Fatal(err)
		}
		return applies, events, links
	}
	before := read()
	a, e, l := counts()
	httpBefore := requests.Load()
	if rows := drift(); len(rows) != 0 {
		var details []struct {
			Kind     string `bun:"entity_kind"`
			Key      string `bun:"provider_key"`
			Observed string `bun:"observed_revision"`
			Current  string `bun:"current_revision"`
		}
		if err := db.NewRaw(`SELECT d.entity_kind,d.provider_key,COALESCE(d.observed_revision::text,'NULL') AS observed_revision,
			COALESCE((CASE WHEN d.entity_kind='artist_discography' THEN disc.content_revision ELSE entity.content_revision END)::text,'NULL') AS current_revision
			FROM incoming_match_canonical_dependency d
			LEFT JOIN provider_source_entity entity ON entity.provider_source_id=d.provider_source_id
				AND entity.entity_kind=d.entity_kind AND entity.provider_key=d.provider_key
			LEFT JOIN provider_artist_discography disc ON d.entity_kind='artist_discography'
				AND disc.provider_source_id=d.provider_source_id AND disc.configuration_identity=d.configuration_identity
				AND disc.artist_mbid=d.provider_key::uuid
			WHERE d.group_id=? AND d.observed_revision IS DISTINCT FROM
				CASE WHEN d.entity_kind='artist_discography' THEN disc.content_revision ELSE entity.content_revision END`, groupID).Scan(ctx, &details); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("fresh evaluation unexpectedly drifted: %+v mismatches=%+v", rows, details)
	}
	save(losing, "Unrelated Release")
	save("99999999-4444-4444-8444-999999999999", "Unrelated Release")
	if rows := drift(); len(rows) != 0 {
		t.Fatalf("unchanged or unrelated lookup caused drift: %+v", rows)
	}
	if err := detector.Refresh(ctx); err != nil {
		t.Fatalf("refresh unchanged review: %v", err)
	}
	if got := read(); got.Revision != before.Revision || got.Stale {
		t.Fatalf("unchanged review revised: before=%+v after=%+v", before, got)
	}
	save(losing, "Unrelated Release Changed")
	rows := drift()
	if len(rows) != 1 || rows[0].GroupID != groupID || rows[0].EvaluationRevision != before.Revision {
		t.Fatalf("losing header drift = %+v, want only group %s at %s", rows, groupID, before.Revision)
	}
	if err := detector.Refresh(ctx); err != nil {
		t.Fatalf("refresh changed losing header: %v", err)
	}
	after := read()
	if !after.ReviewOnly || after.Revision == before.Revision || after.Stale {
		t.Fatalf("changed header did not publish fresh review: before=%+v after=%+v", before, after)
	}
	if marked, err := results.MarkMatchingCanonicalReviewStale(ctx, rows[0]); err != nil || marked {
		t.Fatalf("old drift witness marked replacement: marked=%t err=%v", marked, err)
	}
	if rows := drift(); len(rows) != 0 {
		t.Fatalf("replacement still drifted: %+v", rows)
	}
	aa, ee, ll := counts()
	if aa != a || ee != e || ll != l || requests.Load() != httpBefore {
		t.Fatalf("refresh side effects: apply=%d->%d events=%d->%d links=%d->%d HTTP=%d->%d", a, aa, e, ee, l, ll, httpBefore, requests.Load())
	}

	var oldThreshold string
	if err := db.NewRaw(`SELECT COALESCE(evaluation_evidence->>'layout_pair_threshold','')
		FROM incoming_match_evaluation WHERE group_id=?`, groupID).Scan(ctx, &oldThreshold); err != nil {
		t.Fatalf("read prior review pair threshold: %v", err)
	}
	threshold := "0.41"
	if oldThreshold == threshold {
		threshold = "0.42"
	}
	settingsStore := persistence.NewSettingsRepository(db)
	if err := settingsStore.Set(ctx, settings.MatchingPairThresholdKey, threshold); err != nil {
		t.Fatalf("change pair threshold: %v", err)
	}
	if err := detector.Refresh(ctx); err != nil {
		t.Fatalf("refresh changed pair threshold: %v", err)
	}
	thresholdReview := read()
	var savedThreshold string
	if err := db.NewRaw(`SELECT COALESCE(evaluation_evidence->>'layout_pair_threshold','')
		FROM incoming_match_evaluation WHERE group_id=?`, groupID).Scan(ctx, &savedThreshold); err != nil {
		t.Fatalf("read refreshed review pair threshold: %v", err)
	}
	if thresholdReview.Revision == after.Revision || !thresholdReview.ReviewOnly || thresholdReview.Stale || savedThreshold != threshold {
		t.Fatalf("threshold change did not publish fresh review: before=%+v after=%+v threshold=%q want=%q", after, thresholdReview, savedThreshold, threshold)
	}
	if err := settingsStore.Set(ctx, settings.MatchingPairThresholdKey, threshold); err != nil {
		t.Fatalf("repeat pair threshold: %v", err)
	}
	if err := detector.Refresh(ctx); err != nil {
		t.Fatalf("refresh unchanged pair threshold: %v", err)
	}
	if stable := read(); stable != thresholdReview {
		t.Fatalf("unchanged threshold revised review: before=%+v after=%+v", thresholdReview, stable)
	}
	aa, ee, ll = counts()
	if aa != a || ee != e || ll != l || requests.Load() != httpBefore {
		t.Fatalf("threshold refresh side effects: apply=%d->%d events=%d->%d links=%d->%d HTTP=%d->%d", a, aa, e, ee, l, ll, httpBefore, requests.Load())
	}
}
