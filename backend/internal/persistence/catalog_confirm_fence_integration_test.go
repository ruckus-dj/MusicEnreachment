//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// An absent card has no row to lock. Its INSERT needs FOR KEY SHARE on the source.
func testCatalogCardFence(t *testing.T, f pendingGraphFixture) {
	t.Helper()
	db := f.f.db
	key := uuid.NewString()
	defer musicBrainzMergeTestExec(t, t.Context(), db)(`DELETE FROM provider_source_entity
		WHERE provider_source_id=? AND provider_key=? AND entity_kind IN ('artist','recording')`, f.source.ID, key)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	insert := func(conn bun.IDB, kind string) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO provider_source_entity
			(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order)
			VALUES (?,?,?,?,1,1)`, f.source.ID, f.source.ProviderID, kind, key)
		return err
	}

	fence := catalogCardFence{sourceID: f.source.ID}
	empty, _ := beginPublicationNamespaceBlocker(t, ctx, db)
	if err := fence.verify(ctx, empty); err != nil {
		t.Fatal(err)
	}
	writer, _ := beginPublicationNamespaceBlocker(t, ctx, db)
	if err := insert(writer, "artist"); err != nil {
		t.Fatalf("insert while no cards are missing: %v", err)
	}
	if err := empty.Commit(); err != nil {
		t.Fatal(err)
	}

	fence.missing = map[graphIdentity]bool{{kind: "artist", key: uuid.NewString()}: true, {kind: "artist", key: key}: true}
	assertTrackEditionSQLState(t, db.RunInTx(ctx, nil, fence.verify), "55P03")
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, fence.verify); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("verification after artist insert = %v", err)
	}

	// The existing artist matches neither missing pair, even though its key and kind both occur.
	delete(fence.missing, graphIdentity{kind: "artist", key: key})
	fence.missing[graphIdentity{kind: "recording", key: key}] = true
	reader, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	if err := fence.verify(ctx, reader); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- insert(db, "recording")
	}()
	defer func() {
		cancel()
		_ = reader.Rollback()
		<-done
	}()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
	if err := reader.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("recording insert after verification commit: %v", err)
	}
}
