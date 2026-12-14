//go:build integration

package persistence

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Scope the recorder to the merge connection. The concurrent layout writer
// uses the original DB, so its SQL cannot satisfy a merge-side assertion.
type mergeEditionSQL struct {
	queries []string
}

func (*mergeEditionSQL) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (log *mergeEditionSQL) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	query := strings.NewReplacer(`"`, "", "public.", "").Replace(strings.ToLower(event.Query))
	log.queries = append(log.queries, strings.Join(strings.Fields(query), " "))
}

func CheckMusicBrainzBindingSQL(t *testing.T, db *bun.DB) *bun.DB {
	t.Helper()
	log := new(mergeEditionSQL)
	t.Cleanup(func() {
		if len(log.queries) == 0 {
			t.Error("no binding queries recorded")
		}
		for _, query := range log.queries {
			assertOptimisticBindingSQL(t, query)
		}
	})
	return db.WithQueryHook(log)
}

func assertOptimisticBindingSQL(t *testing.T, query string) {
	t.Helper()
	for _, clause := range []string{" for update", " for no key update", " for share", " for key share", " nowait", "musicbrainz-config"} {
		if strings.Contains(query, clause) {
			t.Errorf("blocking binding read: %s", query)
		}
	}
}

func TestMusicBrainzMergeEditionSQLPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	_, source := seedMusicBrainzMergeSource(t, ctx, db)
	_, position, _, merge := seedBoundTrackRecordingMerge(t, ctx, db, source)
	var log mergeEditionSQL
	repo := NewProviderCacheRepository(db.WithQueryHook(&log))
	check := func(wantWrites int, stale bool) {
		t.Helper()
		var writes, edges, graph, evidence int
		for _, query := range log.queries {
			assertOptimisticBindingSQL(t, query)
			if strings.Contains(query, "update track_edition_revision ") {
				writes++
			}
			// Count the merge's final scope CAS, not the binding writer's own CAS.
			if strings.Contains(query, "update catalog_edge_revision as r") {
				edges++
			}
			if strings.Contains(query, "update musicbrainz_graph_revision ") {
				graph++
			}
			if strings.Contains(query, "update musicbrainz_evidence_revision ") {
				evidence++
			}
		}
		if writes != wantWrites || edges > writes || graph > edges || evidence > graph || (!stale && evidence != wantWrites) {
			t.Errorf("edition=%d edges=%d graph=%d evidence=%d, want %d batches per type (stale=%v)",
				writes, edges, graph, evidence, wantWrites, stale)
		}
		log.queries = nil
	}
	reason, err := repo.acceptMusicBrainzMerge(ctx, merge, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
		reason, err := moveMusicBrainzRecordingBinding(ctx, tx, state)
		if err != nil || reason != "" {
			return reason, err
		}
		writer, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		err = writeReleasePositionForTest(writer, db, `UPDATE release_track SET position=position+1 WHERE id=?`, position)
		return "", err
	})
	if !errors.Is(err, errMusicBrainzMergeStale) || reason != "" {
		t.Fatalf("changed layout accepted: reason=%q err=%v", reason, err)
	}
	check(1, true)                       // A failed membership comparison may short-circuit the edge batch.
	for _, writes := range []int{1, 0} { // fresh retry, then identical replay
		if reason, err := repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding); err != nil || reason != "" {
			t.Fatalf("merge with current layout: reason=%q err=%v", reason, err)
		}
		check(writes, false)
	}
}
