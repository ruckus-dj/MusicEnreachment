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
			// Match whole names so the remaining provider graph checks are
			// distinguishable from the bindings and local topology.
			for _, table := range []string{"release_track", "local_track", "local_recording", "local_release",
				"provider_local_recording", "provider_local_release", "provider_local_track", "provider_release_track",
				"provider_release", "provider_recording", "provider_source_release_track"} {
				if !strings.Contains(query, " "+table+" ") {
					continue
				}
				for _, clause := range []string{" for update", " for no key update", " for share", " for key share", " nowait"} {
					if strings.Contains(query, clause) {
						t.Errorf("blocking edition read: %s", query)
					}
				}
			}
			if strings.Contains(query, "update track_edition_revision ") {
				writes++
			}
			if strings.Contains(query, "update catalog_edge_revision ") {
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
		_, err = db.ExecContext(writer, `UPDATE release_track SET position=position+1 WHERE id=?`, position)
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
