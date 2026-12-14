//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/uptrace/bun"
)

func TestProviderRewriteReplansLatestGenerationWithinAdmittedTarget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	if _, err := f.db.ExecContext(ctx, `UPDATE local_track SET metadata=jsonb_set(
		metadata,'{artist_credit_origin}','{"version":1,"kind":"provider_position"}'::jsonb,true)
		WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, f.guard.ExpectedPositionID); err != nil {
		t.Fatal(err)
	}
	fixture := prepareBoundPublicationProvider(t, f)
	binding, err := fixture.repo.ReadPublicationProviderTagContextForPosition(ctx, fixture.release, fixture.position,
		fixture.source.Endpoint, fixture.source.ConfigurationIdentity)
	if err != nil || binding == nil {
		t.Fatalf("read accepted binding: %+v, %v", binding, err)
	}
	const latest = "Refreshed after admission"
	refreshBoundPublicationProvider(t, ctx, fixture, latest)
	if committed, err := fixture.repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); err != nil || !committed {
		t.Fatalf("seed CURRENT = %t, %v", committed, err)
	}
	library, err := fixture.repo.ReadLibraryPublicationContext(ctx, fixture.release, fixture.position)
	if err != nil || library == nil || library.Current == nil {
		t.Fatalf("read CURRENT: %+v, %v", library, err)
	}
	current := library.Current
	old := publicationProviderTagFixture(t)
	old.Rewrite.CurrentGeneration = current.Record.Generation
	old.Rewrite.RelativePath = current.Record.RelativePath
	old.Rewrite.AudioFacts = current.Audio.Facts
	old.Rewrite.Ownership = current.Ownership.Identity
	old.ProviderTags.Current = PublicationCurrentWitness{
		Generation: current.Record.Generation, RelativePath: current.Record.RelativePath,
		Ownership: current.Ownership.Identity, AudioFacts: current.Audio.Facts,
		Assets: current.Assets, Tags: current.Metadata.Tags, ArtworkInventory: []PublicationArtworkWitness{},
	}
	old.ProviderTags.ProviderSourceID = fixture.source.ID
	old.ProviderTags.Endpoint = fixture.source.Endpoint
	old.ProviderTags.ConfigurationIdentity = fixture.source.ConfigurationIdentity
	old.ProviderTags.Refresh = &PublicationProviderTagRefresh{
		ReleaseKey: fixture.releaseKey, TargetRelativePath: current.Record.RelativePath,
		ObservedGeneration: 1, DeltaDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	old.ProviderTags.Refresh.TrackKey = binding.Position.ID.String()
	delta := PublicationMusicBrainzDelta{
		ReleaseKey: fixture.releaseKey, TrackKey: old.ProviderTags.Refresh.TrackKey,
		ProviderSourceID: fixture.source.ID, Endpoint: fixture.source.Endpoint, ConfigurationIdentity: fixture.source.ConfigurationIdentity,
		BeforeTags: map[string][]string{"ALBUM": {"Before"}},
		AfterTags:  map[string][]string{"ALBUM": {latest}},
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation)
			VALUES (?,?,2) ON CONFLICT(output_epoch,position_id) DO UPDATE SET requested_generation=2`,
			f.guard.Epoch, fixture.position)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation,provider_delta)
			VALUES (?,?,?,2,?::jsonb) ON CONFLICT(output_epoch,position_id,scope)
			DO UPDATE SET generation=2,provider_delta=EXCLUDED.provider_delta`,
			f.guard.Epoch, fixture.position, musicbrainzMetadataReconciliationScope, string(mustPublicationJSON(delta)))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	attempt := &TrackPublicationAttempt{Epoch: f.guard.Epoch, PositionID: fixture.position}
	live := old.Clone()
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return projectCurrentProviderTags(ctx, tx, attempt, fixture.release, current.Record.RelativePath, &live, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if live.ProviderTags.Refresh.ObservedGeneration != 2 || live.ProviderTags.Refresh.DeltaDigest != delta.Digest() ||
		len(live.DesiredTags["ALBUM"]) != 1 || live.DesiredTags["ALBUM"][0] != latest {
		t.Fatalf("provider rewrite did not replan the latest accepted delta: %+v / %v", live.ProviderTags.Refresh, live.DesiredTags)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return projectCurrentProviderTags(ctx, tx, attempt, fixture.release, "not-the-approved-path.flac", &live, nil)
	}); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("provider rewrite accepted an unreserved target: %v", err)
	}

	// A later path change cannot be folded into this same-path reservation.
	// It is distinct from an invalid or revoked command: the worker can hand
	// the unprepared attempt back to reconciliation without spending retries.
	delta.PathTemplate = "{ALBUM_NAME}/{TRACK_NAME}.{EXT}"
	delta.BeforePathTokens = map[string]string{"ALBUM_NAME": "Before"}
	delta.AfterPathTokens = map[string]string{"ALBUM_NAME": latest}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE publication_reconciliation_request SET requested_generation=3
			WHERE output_epoch=? AND position_id=?`, f.guard.Epoch, fixture.position); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE publication_reconciliation_dirty_scope SET generation=3,provider_delta=?::jsonb
			WHERE output_epoch=? AND position_id=? AND scope=?`, string(mustPublicationJSON(delta)), f.guard.Epoch, fixture.position, musicbrainzMetadataReconciliationScope)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	retry := live.Clone()
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return projectCurrentProviderTags(ctx, tx, attempt, fixture.release, current.Record.RelativePath, &retry, nil)
	}); !errors.Is(err, errCurrentProviderRefreshPathChanged) {
		t.Fatalf("new path was not returned for canonical replanning: %v", err)
	}
	if retry.ProviderTags.Refresh.ObservedGeneration != 2 || retry.ProviderTags.Refresh.TargetRelativePath != current.Record.RelativePath {
		t.Fatalf("path change overwrote the reservation or observed generation: %+v", retry.ProviderTags.Refresh)
	}
}
