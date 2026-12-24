//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationBindingChangeObservesArtistsAndCurrentWithoutSourceAuthority(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := pendingPublicationFixture(t)
	generation := uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := repo.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	seedBindingReconciliationCurrent(t, repo, epoch, position, generation)
	exec(`DELETE FROM app_setting WHERE setting_name='publication_format'`)
	guard := requestBindingReconciliation(t, repo, epoch, position, publicationBindingChangeScope, "unknown_scope")
	read := func() *PublicationReconciliationNoop {
		t.Helper()
		snapshot, err := repo.ReadPublicationReconciliationSnapshot(ctx, guard)
		if err != nil || snapshot == nil || snapshot.ProviderDelta != nil ||
			snapshot.CurrentDecision.Action != BindingCheckedWithoutAutomaticAction || snapshot.CurrentDecision.Noop == nil {
			t.Fatalf("read-only binding decision = %+v, %v", snapshot, err)
		}
		return snapshot.CurrentDecision.Noop
	}
	before := read()
	if before.currentGeneration != generation {
		t.Fatalf("witness CURRENT generation = %s, want %s", before.currentGeneration, generation)
	}
	provider, providerArtist := uuid.New(), uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES (?,'test-other-provider')`, provider)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Provider artist')`,
		providerArtist, provider, providerArtist.String())
	hook := &reconciliationSnapshotChangeHook{change: func(ctx context.Context) error {
		_, err := repo.db.ExecContext(ctx, testpostgres.BindingSQL("artist", `SELECT ?,?,artist.artist_id,'manual',NULL FROM release_track position
			JOIN recording_artist artist ON artist.recording_id=position.recording_id WHERE position.id=?`),
			provider, providerArtist, position)
		return err
	}}
	inFlight, err := NewSetupManagerRepository(repo.db.WithQueryHook(hook)).ReadPublicationReconciliationSnapshot(ctx, guard)
	if !hook.changed || hook.err != nil || err != nil || inFlight == nil || !reflect.DeepEqual(inFlight.CurrentDecision.Noop, before) {
		t.Fatalf("snapshot did not keep old binding facts: %+v, writer=%v, reader=%v", inFlight, hook.err, err)
	}
	after := read()
	if after.digest == before.digest {
		t.Fatal("new artist link from another provider did not change the witness")
	}
	reject := func(witness *PublicationReconciliationNoop) {
		t.Helper()
		if ack, err := repo.AcknowledgePublicationReconciliationNoop(ctx, guard, witness); err != nil || ack {
			t.Fatalf("accepted stale binding observation: acknowledged=%t error=%v", ack, err)
		}
	}
	reject(before)
	exec(`UPDATE recording_artist SET name='Updated effective credit' WHERE recording_id=(SELECT recording_id FROM release_track WHERE id=?)`, position)
	afterCredit := read()
	if afterCredit.digest == after.digest {
		t.Fatal("changed effective recording credit did not change the witness")
	}
	reject(after)
	exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, uuid.New(), position)
	reject(afterCredit)
	if ack, err := repo.AcknowledgePublicationReconciliationNoop(ctx, guard, read()); err != nil || !ack {
		t.Fatalf("acknowledge observed binding change: acknowledged=%t error=%v", ack, err)
	}
	if pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position); err != nil || pending != nil {
		t.Fatalf("binding generation did not settle: %+v, %v", pending, err)
	}
}

func TestPublicationBindingChangeDoesNotSelectBetterSourceButMixedAudioDoes(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := pendingPublicationFixture(t)
	generation := uuid.New()
	seedBindingReconciliationCurrent(t, repo, epoch, position, generation)
	seedLocalNoopAuthority(t, ctx, repo.db, epoch, position, generation)
	source := newFirstAdmissionFixture(t, ctx, repo.db)
	if _, err := repo.db.ExecContext(ctx, `UPDATE media_probe_result
		SET ffprobe_json=jsonb_set(ffprobe_json,'{streams,0,channel_layout}','"stereo"') WHERE id=(SELECT success_probe_result_id FROM source_analysis_step WHERE step='probe' AND work_id=?)`,
		source.workID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, position); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
		SELECT ?,track_id,?,true,true,'manual','{}' FROM release_track WHERE id=?`,
		uuid.New(), source.variantID, position); err != nil {
		t.Fatal(err)
	}
	guard := requestBindingReconciliation(t, repo, epoch, position, publicationBindingChangeScope)
	assertBindingReconciliationAction(t, repo, guard, BindingCheckedWithoutAutomaticAction)
	for _, scope := range []string{"source_selection", "automatic_matching", "manual_confirmation", "local_confirmation", "audio"} {
		t.Run(scope, func(t *testing.T) {
			guard := requestBindingReconciliation(t, repo, epoch, position, scope)
			assertBindingReconciliationAction(t, repo, guard, AudioUpgradeRequired)
			if _, err := repo.db.ExecContext(ctx, `DELETE FROM publication_reconciliation_dirty_scope
				WHERE output_epoch=? AND position_id=? AND scope=?`, epoch, position, scope); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublicationBindingChangeObservesProviderOnlyArtistCredit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	fixture := prepareBoundPublicationProvider(t, f)
	if committed, err := fixture.repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); err != nil || !committed {
		t.Fatalf("establish CURRENT: %t, %v", committed, err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, pendingGraphMusicBrainzWebsite); err != nil {
		t.Fatal(err)
	}
	guard := requestBindingReconciliation(t, fixture.repo, f.guard.Epoch, fixture.position, publicationBindingChangeScope)
	read := func() *PublicationReconciliationNoop {
		t.Helper()
		snapshot, err := fixture.repo.ReadPublicationReconciliationSnapshot(ctx, guard)
		if err != nil || snapshot == nil || snapshot.CurrentDecision.Action != BindingCheckedWithoutAutomaticAction || snapshot.CurrentDecision.Noop == nil {
			t.Fatalf("read-only provider artist observation: %+v, %v", snapshot, err)
		}
		return snapshot.CurrentDecision.Noop
	}
	before := read()
	artist := uuid.New()
	if _, err := f.db.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Previously uncredited local artist')`, artist); err != nil {
		t.Fatal(err)
	}
	providerKey := pendingGraphAuthorityGraph(t).Artists[0].ProviderKey
	if _, err := f.db.ExecContext(ctx, testpostgres.BindingSQL("artist", `SELECT provider_id,id,?,'manual',NULL FROM provider_artist WHERE provider_id=? AND provider_key=?`),
		artist, fixture.source.ProviderID, providerKey); err != nil {
		t.Fatal(err)
	}
	if after := read(); after.digest == before.digest {
		t.Fatal("binding an artist named only in accepted provider credits did not change the witness")
	}
}

func TestPublicationBindingChangeCannotSupersedeFailedProviderRefresh(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := pendingPublicationFixture(t)
	input := publicationProviderTagFixture(t)
	old := input.ProviderTags.Current
	seedBindingReconciliationCurrent(t, repo, epoch, position, old.Generation)
	initial := requestBindingReconciliation(t, repo, epoch, position, musicbrainzMetadataReconciliationScope)
	input.ProviderTags.Refresh = &PublicationProviderTagRefresh{
		ObservedGeneration: initial.ObservedGeneration, TargetRelativePath: "refreshed.mka", PathTemplate: "{title}",
		DeltaDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	frozen, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	operation := uuid.New()
	err = repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,safe_error,finished_at)
			VALUES (?,'publish_track_v1','failed','failed',
			jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','rewrite'),
			'rewrite fixture failed',now())`, operation, position, epoch); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt(operation_id,position_id,epoch,expected_generation,
			candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			VALUES (?,?,?,?,?,'rewrite','preparing',?::jsonb,'{}')`,
			operation, position, epoch, old.Generation, uuid.New(), string(frozen))
		if err != nil {
			return err
		}
		return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{publicationBindingChangeScope})
	})
	if err != nil {
		t.Fatal(err)
	}
	if guard, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position); err != nil || guard != nil {
		t.Fatalf("binding change woke a failed refresh: %+v, %v", guard, err)
	}
	forged := initial
	forged.ObservedGeneration++
	forged.SupersededRefreshID = operation
	if snapshot, err := repo.ReadPublicationReconciliationSnapshot(ctx, forged); err != nil || snapshot != nil {
		t.Fatalf("write-side recheck accepted binding-only supersession: %+v, %v", snapshot, err)
	}
	if guard := requestBindingReconciliation(t, repo, epoch, position, musicbrainzMetadataReconciliationScope); guard.SupersededRefreshID != operation {
		t.Fatalf("new MusicBrainz work lost the supersede hint: %+v", guard)
	}
}

func seedBindingReconciliationCurrent(t *testing.T, repo *SetupManagerRepository, epoch, position, generation uuid.UUID) {
	t.Helper()
	audio := `{"version":1,"facts":{"stream_index":0,"codec":"mp3","channels":2,"channel_layout":"stereo","sample_rate":44100,"lossless":false,"container":"mp3","supported_source_container":true}}`
	if _, err := repo.db.ExecContext(t.Context(), testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
		ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'track.mp3','{}',?::jsonb,'{}','{}',?,now())`,
		position, epoch, generation, audio, publication.QualityPolicyVersion); err != nil {
		t.Fatal(err)
	}
}

func requestBindingReconciliation(t *testing.T, repo *SetupManagerRepository, epoch, position uuid.UUID, scopes ...string) PendingPublicationUpdate {
	t.Helper()
	ctx := t.Context()
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, scopes)
	}); err != nil {
		t.Fatal(err)
	}
	guard, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position)
	if err != nil || guard == nil {
		t.Fatalf("read pending binding reconciliation: %+v, %v", guard, err)
	}
	return *guard
}

func assertBindingReconciliationAction(t *testing.T, repo *SetupManagerRepository, guard PendingPublicationUpdate, action PublicationReconciliationAction) {
	t.Helper()
	snapshot, err := repo.ReadPublicationReconciliationSnapshot(t.Context(), guard)
	if err != nil || snapshot == nil || snapshot.CurrentDecision.Action != action {
		t.Fatalf("binding reconciliation action: snapshot=%+v error=%v, want %v", snapshot, err, action)
	}
}
