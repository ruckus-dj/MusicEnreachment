//go:build integration

package persistence

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Expose the actual matching writer to the external rematch integration test.
var EnsureAutomaticLocalRecordingForTest = ensureAutomaticLocalRecording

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

	// Opposite refused merges must compare the same two bindings in UUID
	// order. Hold the larger row so PostgreSQL exposes the entire wait chain.
	exec := musicBrainzMergeTestExec(t, ctx, db)
	owner, other := uuid.New(), uuid.New()
	merge.OldMBID = uuid.NewString()
	exec(`INSERT INTO local_recording(id,title) VALUES (?,'other')`, owner)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'other')`,
		other, source.ProviderID, merge.OldMBID)
	exec(testpostgres.ManualBindingSQL("recording", 1), source.ProviderID, other, owner)
	blocker, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	defer blocker.Rollback()
	forward, err := readMusicBrainzMergeBindings(ctx, blocker, merge)
	if err != nil || forward.OldOwnerID != owner || forward.TargetOwnerID == uuid.Nil || forward.TargetOwnerID == owner {
		t.Fatalf("opposing recording owners: %+v, %v", forward, err)
	}
	merge.OldMBID, merge.TargetMBID = merge.TargetMBID, merge.OldMBID
	reverse, err := readMusicBrainzMergeBindings(ctx, blocker, merge)
	if err != nil {
		t.Fatal(err)
	}
	if forward.OldProviderEntityID.String() < forward.TargetProviderEntityID.String() {
		forward, reverse = reverse, forward
	}
	if _, err := blocker.ExecContext(ctx, `UPDATE provider_local_recording SET method=method
		WHERE provider_id=? AND provider_recording_id=?`, source.ProviderID, forward.OldProviderEntityID); err != nil {
		t.Fatal(err)
	}
	var opposite mergeEditionSQL
	first, firstPID := beginPublicationNamespaceBlocker(t, ctx, db.WithQueryHook(&log))
	winner, loser := make(chan error, 1), make(chan error, 1)
	go func() {
		winner <- forward.validateUnmovedRecordings(ctx, first, true)
	}()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, winner)
	go func() {
		loser <- db.WithQueryHook(&opposite).RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return reverse.validateUnmovedRecordings(ctx, tx, true)
		})
	}()
	waitForPublicationNamespaceBlocker(t, ctx, db, firstPID, loser)
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-winner; err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-loser; !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("opposite merge accepted stale recording versions: %v", err)
	}
	want := []uuid.UUID{forward.TargetProviderEntityID, forward.OldProviderEntityID}
	for _, captured := range []*mergeEditionSQL{&log, &opposite} {
		writes := 0
		for _, query := range captured.queries {
			assertOptimisticBindingSQL(t, query)
			if strings.Contains(query, "update provider_local_recording ") {
				if writes >= len(want) || !strings.Contains(query, want[writes].String()) || !strings.Contains(query, "xmin") {
					t.Fatalf("recording CAS out of order: %s", query)
				}
				writes++
			}
		}
		if writes != len(want) {
			t.Fatalf("recording CAS count=%d, want %d", writes, len(want))
		}
		want = want[:1] // The stale contender fails on the smaller UUID.
	}
}
