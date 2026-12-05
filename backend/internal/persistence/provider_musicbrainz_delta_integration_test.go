//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestMusicBrainzPublicationDeltaPersistencePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicationExecutionFixture(t)
	epoch, position := f.guard.Epoch, f.guard.ExpectedPositionID
	source := uuid.New()
	delta := func(before, after string) PublicationMusicBrainzDelta {
		return PublicationMusicBrainzDelta{
			ProviderSourceID: source, Endpoint: "https://musicbrainz.example",
			ConfigurationIdentity: "config", ReleaseKey: "release", TrackKey: "track",
			BeforeTags:       map[string][]string{"title": {before}},
			AfterTags:        map[string][]string{"title": {after}},
			BeforePathTokens: map[string]string{"TITLE": before},
			AfterPathTokens:  map[string]string{"TITLE": after},
		}
	}
	write := func(d PublicationMusicBrainzDelta, observed string, unsettled bool) {
		t.Helper()
		if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return writeMusicBrainzPublicationDelta(ctx, tx, epoch, position, d, map[string][]string{"title": {observed}}, unsettled)
		}); err != nil {
			t.Fatal(err)
		}
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := f.db.NewRaw(query, args...).Scan(ctx, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	read := func() PublicationMusicBrainzDelta {
		t.Helper()
		var raw []byte
		if err := f.db.NewRaw(`SELECT provider_delta FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`, epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &raw); err != nil {
			t.Fatal(err)
		}
		var got PublicationMusicBrainzDelta
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	write(delta("A", "A"), "A", false)
	if n := count(`SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`, epoch, position); n != 0 {
		t.Fatalf("unchanged projection created %d requests", n)
	}
	write(delta("A", "B"), "A", false)
	got := read()
	if !reflect.DeepEqual(got, delta("A", "B")) {
		t.Fatalf("persisted delta = %#v", got)
	}
	// Another producer's scope must survive both a coalesced update and cancellation.
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"independent"})
	}); err != nil {
		t.Fatal(err)
	}
	write(delta("B", "A"), "A", false)
	if n := count(`SELECT count(*) FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`, epoch, position, musicbrainzMetadataReconciliationScope); n != 0 {
		t.Fatalf("A→B→A left %d MusicBrainz scopes", n)
	}
	if n := count(`SELECT count(*) FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope='independent'`, epoch, position); n != 1 {
		t.Fatalf("independent scopes = %d, want 1", n)
	}
	// A candidate in flight makes observed tags insufficient proof of a no-op.
	d := delta("A", "B")
	d.BeforePathTokens, d.AfterPathTokens = nil, nil
	write(d, "B", true)
	got = read()
	if !reflect.DeepEqual(got.AfterTags["title"], []string{"B"}) {
		t.Fatalf("unsettled candidate lost tag delta: %#v", got)
	}
	// Once settled, an already-observed tag is removed, but a path change
	// remains independently actionable.
	d = delta("B", "C")
	d.BeforePathTokens["TITLE"], d.AfterPathTokens["TITLE"] = "old", "new"
	write(d, "C", false)
	got = read()
	if len(got.AfterTags) != 0 || got.BeforePathTokens["TITLE"] != "old" || got.AfterPathTokens["TITLE"] != "new" {
		t.Fatalf("settled tags or path-only change incorrect: %#v", got)
	}
}
