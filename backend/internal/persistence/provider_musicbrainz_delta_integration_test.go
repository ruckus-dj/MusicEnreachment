//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzLatentDeltaSurvivesFirstAttemptABAPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newPublicationExecutionFixture(t)
	repo := NewSetupManagerRepository(f.db)
	epoch, position := f.guard.Epoch, f.guard.ExpectedPositionID
	var attempt TrackPublicationAttempt
	if err := f.db.NewSelect().Model(&attempt).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	finish := func() {
		t.Helper()
		if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, releasePublicationAttemptSQL, f.guard.OperationID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE operation SET state='succeeded', stage='succeeded', finished_at=now() WHERE id=?`, f.guard.OperationID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	finish()
	delta := PublicationMusicBrainzDelta{ProviderSourceID: uuid.New(), ReleaseKey: "release", TrackKey: "track",
		BeforeTags: map[string][]string{"TITLE": {"old"}}, AfterTags: map[string][]string{"TITLE": {"new"}}}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return writeMusicBrainzPublicationDelta(ctx, tx, epoch, position, delta)
	}); err != nil {
		t.Fatal(err)
	}
	if pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position); err != nil || pending != nil {
		t.Fatalf("latent metadata authorized FIRST: %+v %v", pending, err)
	}
	var release uuid.UUID
	var revision, generation int64
	if err := f.db.NewRaw(`SELECT p.release_id,v.revision,r.requested_generation FROM release_track p
		JOIN publication_owner_revision v ON v.position_id=p.id
		JOIN publication_reconciliation_request r ON r.position_id=p.id AND r.output_epoch=?
		WHERE p.id=? AND r.requires_current`, epoch, position).Scan(ctx, &release, &revision, &generation); err != nil {
		t.Fatal(err)
	}
	start := func() {
		t.Helper()
		if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE operation SET state='queued', stage='queued', finished_at=NULL WHERE id=?`, f.guard.OperationID); err != nil {
				return err
			}
			if _, err := tx.NewInsert().Model(&attempt).Exec(ctx); err != nil {
				return err
			}
			return advancePublicationOwner(ctx, tx, attempt.PositionID)
		}); err != nil {
			t.Fatal(err)
		}
	}
	start()
	finish()
	guard := PendingPublicationUpdate{OutputEpoch: epoch, PositionID: position, ObservedGeneration: generation}
	if ok, err := repo.acknowledgeObservedPublication(ctx, guard, release, uuid.Nil, revision); ok || err != nil {
		t.Fatalf("acknowledged stale absence: %t %v", ok, err)
	}
	var title string
	if err := f.db.NewRaw(`SELECT provider_delta->'after_tags'->'TITLE'->>0 FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND generation=? AND scope=?`, epoch, position, generation,
		musicbrainzMetadataReconciliationScope).Scan(ctx, &title); err != nil || title != "new" {
		t.Fatalf("latent delta lost: %q %v", title, err)
	}
	// With ordinary demand, absence itself is sufficient to ACK. Only the
	// changed owner revision distinguishes the two empty observations.
	start()
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"source_selection"})
	}); err != nil {
		t.Fatal(err)
	}
	finish()
	if err := f.db.NewRaw(`SELECT revision FROM publication_owner_revision WHERE position_id=?`, position).Scan(ctx, &revision); err != nil {
		t.Fatal(err)
	}
	guard.ObservedGeneration++
	start()
	finish()
	if ok, err := repo.acknowledgeObservedPublication(ctx, guard, release, uuid.Nil, revision); ok || err != nil {
		t.Fatalf("acknowledged stale ordinary demand: %t %v", ok, err)
	}
	if ok, err := repo.AcknowledgePublicationReconciliationUnpublished(ctx, release, guard); !ok || err != nil {
		t.Fatalf("fresh absence refused: %t %v", ok, err)
	}
}

func TestMusicBrainzPublicationDeltaPersistencePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicationExecutionFixture(t)
	epoch, position := f.guard.Epoch, f.guard.ExpectedPositionID
	var attempt TrackPublicationAttempt
	if err := f.db.NewSelect().Model(&attempt).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	finishAttempt := func() {
		t.Helper()
		if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, releasePublicationAttemptSQL, f.guard.OperationID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE operation SET state='succeeded', stage='succeeded', finished_at=now() WHERE id=?`, f.guard.OperationID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	finishAttempt()
	exec(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
		VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'A.flac','{}','{}','{}','{}',1,now())`, position, epoch, uuid.New())
	source := uuid.New()
	delta := func(before, after string) PublicationMusicBrainzDelta {
		return PublicationMusicBrainzDelta{
			ProviderSourceID: source, Endpoint: "https://musicbrainz.example",
			ConfigurationIdentity: "config", ReleaseKey: "release", TrackKey: "track",
			PathTemplate:     "{TITLE}",
			BeforeTags:       map[string][]string{"title": {before}},
			AfterTags:        map[string][]string{"title": {after}},
			BeforePathTokens: map[string]string{"TITLE": before},
			AfterPathTokens:  map[string]string{"TITLE": after},
		}
	}
	write := func(d PublicationMusicBrainzDelta, observed string) {
		t.Helper()
		exec(`UPDATE track_publication SET actual_metadata=jsonb_build_object('version',1,'tags',jsonb_build_object('title',jsonb_build_array(?::text))) WHERE position_id=?`, observed, position)
		if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return writeMusicBrainzPublicationDelta(ctx, tx, epoch, position, d)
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

	write(delta("A", "A"), "A")
	if n := count(`SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`, epoch, position); n != 0 {
		t.Fatalf("unchanged projection created %d requests", n)
	}
	write(delta("A", "B"), "A")
	got := read()
	if !reflect.DeepEqual(got, delta("A", "B")) {
		t.Fatalf("persisted delta = %#v", got)
	}
	if n := count(`SELECT count(*) FROM operation WHERE kind='publication_reconcile_v1'`); n != 0 {
		t.Fatalf("provider delta created %d generic reconciliation operations", n)
	}
	if n := count(`SELECT count(*) FROM river_job WHERE kind='publication_reconcile_v1'`); n != 0 {
		t.Fatalf("provider delta created %d generic reconciliation jobs", n)
	}
	// Another producer's scope must survive both a coalesced update and cancellation.
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"independent"})
	}); err != nil {
		t.Fatal(err)
	}
	write(delta("B", "A"), "A")
	if n := count(`SELECT count(*) FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`, epoch, position, musicbrainzMetadataReconciliationScope); n != 0 {
		t.Fatalf("A→B→A left %d MusicBrainz scopes", n)
	}
	if n := count(`SELECT count(*) FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope='independent'`, epoch, position); n != 1 {
		t.Fatalf("independent scopes = %d, want 1", n)
	}
	// A candidate in flight can install B after we accept the revert to A.
	write(delta("A", "B"), "A")
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE operation SET state='queued', stage='queued', finished_at=NULL WHERE id=?`, f.guard.OperationID); err != nil {
			return err
		}
		if _, err := tx.NewInsert().Model(&attempt).Exec(ctx); err != nil {
			return err
		}
		return advancePublicationOwner(ctx, tx, attempt.PositionID)
	}); err != nil {
		t.Fatal(err)
	}
	write(delta("B", "A"), "A")
	got = read()
	if !reflect.DeepEqual(got.BeforeTags["title"], []string{"B"}) ||
		!reflect.DeepEqual(got.AfterTags["title"], []string{"A"}) ||
		got.BeforePathTokens["TITLE"] != "A" || got.AfterPathTokens["TITLE"] != "A" {
		t.Fatalf("unsettled candidate lost revert: %#v", got)
	}
	admitted := delta("A", "B")
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return settleMusicBrainzPublicationDeltaTx(ctx, tx, epoch, position, &PublicationProviderTagInput{
			Current: PublicationCurrentWitness{RelativePath: "A.flac"}, ProviderSourceID: source,
			Endpoint: admitted.Endpoint, ConfigurationIdentity: admitted.ConfigurationIdentity,
			Refresh: &PublicationProviderTagRefresh{
				ReleaseKey: admitted.ReleaseKey, TrackKey: admitted.TrackKey, DeltaDigest: admitted.Digest(),
				AfterPathTokens: admitted.AfterPathTokens, PathTemplate: admitted.PathTemplate, TargetRelativePath: "B.flac",
			},
		})
	}); err != nil {
		t.Fatal(err)
	}
	got = read()
	if got.BeforePathTokens["TITLE"] != "B" || got.AfterPathTokens["TITLE"] != "A" {
		t.Fatalf("settled candidate lost path revert: %#v", got)
	}
	// Once settled, an already-observed tag is removed, but a path change
	// remains independently actionable.
	finishAttempt()
	exec(`DELETE FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`, epoch, position, musicbrainzMetadataReconciliationScope)
	d := delta("B", "C")
	d.BeforePathTokens["TITLE"], d.AfterPathTokens["TITLE"] = "old", "new"
	write(d, "C")
	got = read()
	if len(got.AfterTags) != 0 || got.BeforePathTokens["TITLE"] != "old" || got.AfterPathTokens["TITLE"] != "new" {
		t.Fatalf("settled tags or path-only change incorrect: %#v", got)
	}
}
