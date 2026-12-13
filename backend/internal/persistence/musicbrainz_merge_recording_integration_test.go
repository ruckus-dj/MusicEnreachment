//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzRecordingMergeChecksPredecessorPositionsPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "merge", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "merge"}
	repo := NewProviderCacheRepository(db)
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	secondary := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "secondary", Endpoint: "https://secondary.example.test/ws/2", ConfigurationIdentity: "previous"}
	if err := repo.CreateProviderSource(ctx, &secondary); err != nil {
		t.Fatal(err)
	}
	first, old, target := uuid.New(), uuid.New(), uuid.New()
	firstKey, oldKey, targetKey := uuid.New(), uuid.New(), uuid.New()
	owner, other := uuid.New(), uuid.New()
	artist, release, track, releaseID, trackID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ownerTrackID := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, fixture := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'first'),(?,?,?,'old'),(?,?,?,'target')`,
				[]any{first, provider.ID, firstKey, old, provider.ID, oldKey, target, provider.ID, targetKey}},
			{`INSERT INTO musicbrainz_accepted_alias
				(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
				VALUES (?,'recording',?,?,?,?,?,1)`, []any{provider.ID, firstKey, oldKey, oldKey, source.ID, source.ConfigurationIdentity}},
			{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'edition')`, []any{release, provider.ID, uuid.New()}},
			{`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,displayed_number,present)
				VALUES (?,?,?,?,'1',false)`, []any{track, provider.ID, release, first}},
			{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{releaseID}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
				VALUES (?,0,?,'artist','')`, []any{releaseID, artist}},
			{`INSERT INTO local_recording(id,title) VALUES (?,'old owner'),(?,'manual owner')`, []any{owner, other}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track'),(?,'unbound track')`, []any{trackID, ownerTrackID}},
			{`INSERT INTO release_track(release_id,track_id,recording_id,medium,position) VALUES (?,?,?,0,0),(?,?,?,0,1)`,
				[]any{releaseID, trackID, other, releaseID, ownerTrackID, owner}},
			{`INSERT INTO provider_local_track(provider_id,provider_track_id,local_track_id,method)
				VALUES (?,?,?,'manual')`, []any{provider.ID, track, trackID}},
			{`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method)
				VALUES (?,?,?,'manual')`, []any{provider.ID, old, owner}},
		} {
			if _, err := tx.ExecContext(ctx, fixture.query, fixture.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		reason, err := moveMusicBrainzRecordingBinding(ctx, tx, musicBrainzMergeContext{
			ProviderSourceID: source.ID, ProviderID: provider.ID,
			Kind: "recording", OldMBID: oldKey.String(), TargetMBID: targetKey.String(),
			OldProviderEntityID: old, TargetProviderEntityID: target, OldOwnerID: owner,
		})
		if err == nil && reason != "local_recording_conflict" {
			t.Errorf("merge with an incompatible alias-backed position: %q", reason)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var retained uuid.UUID
	if err := db.NewRaw(`SELECT provider_recording_id FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?`,
		provider.ID, owner).Scan(ctx, &retained); err != nil || retained != old {
		t.Fatalf("conflicting merge moved recording binding: %s (%v)", retained, err)
	}
	// Now make the predecessor visible only in an inactive source. The
	// provider-wide registry track deliberately points at another recording.
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	unrelatedRecording := uuid.New()
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'unrelated')`, unrelatedRecording, provider.ID, uuid.New())
	exec(`UPDATE provider_release_track SET recording_id=? WHERE provider_id=? AND id=?`, unrelatedRecording, provider.ID, track)
	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,
		medium,position,displayed_number,authority,fetch_order) VALUES (?,?,?,?,?,0,0,'1',3,1)`,
		secondary.ID, provider.ID, track, release, first)
	merge := musicBrainzMergeContext{
		ProviderSourceID: source.ID, ProviderID: provider.ID, Kind: "recording",
		OldMBID: oldKey.String(), TargetMBID: targetKey.String(),
		OldProviderEntityID: old, TargetProviderEntityID: target, OldOwnerID: owner,
	}
	lockScope := func(ctx context.Context, tx bun.Tx) error {
		if err := lockMusicBrainzBindingScope(ctx, tx, provider.ID, merge.Kind, merge.OldMBID, merge.TargetMBID); err != nil {
			return err
		}
		if _, err := readMusicBrainzMergePredecessors(ctx, tx, merge); err != nil {
			return err
		}
		return lockMusicBrainzMergePublicationScope(ctx, tx, merge)
	}
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if err := lockMusicBrainzGraphKeys(ctx, holder, provider.ID, true, musicBrainzGraphKey("recording", firstKey.String())); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, lockScope); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("flatten under a predecessor graph reader: %v, want stale", err)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockScope(ctx, tx); err != nil {
			return err
		}
		assertPublicationLockTimeout(t, publicationGuardWriteWithTimeout(ctx, db, `UPDATE provider_source_release_track
			SET present=false WHERE provider_source_id=? AND track_id=?`, secondary.ID, track))
		reason, err := moveMusicBrainzRecordingBinding(ctx, tx, merge)
		if err == nil && reason != "local_recording_conflict" {
			t.Errorf("merge with an incompatible source-only position: %q", reason)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var position, epoch uuid.UUID
	if err := db.NewRaw(`SELECT id FROM release_track WHERE track_id=?`, trackID).Scan(ctx, &position); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		positions, err := readMusicBrainzMergeBindingPositions(ctx, tx, merge)
		if err != nil {
			return err
		}
		for _, got := range positions {
			if got == position {
				return nil
			}
		}
		t.Errorf("secondary provider predecessor position %s missing from affected positions %v", position, positions)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	operation := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,'publish_track_v1','queued','queued',jsonb_build_object(
				'version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','rewrite'))`, operation, position, epoch); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
			(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			VALUES (?,?,?,?,'rewrite','queued',jsonb_build_object('provider_tags',
				jsonb_build_object('provider_source_id',?::text)),'{}')`, operation, position, epoch, uuid.New(), secondary.ID); err != nil {
			return err
		}
		blocked, err := musicBrainzMergePublicationBlocked(ctx, tx, merge)
		if err == nil && blocked {
			t.Error("retained publication backed only by a secondary source blocked merge")
		}
		if err != nil {
			return err
		}
		// Provider-only frozen tags must not veto an unrelated artist binding.
		artistMerge := musicBrainzMergeContext{
			Kind: "artist", ProviderID: provider.ID, ProviderSourceID: source.ID,
			OldMBID: uuid.NewString(), TargetMBID: uuid.NewString(),
		}
		blocked, err = musicBrainzMergePublicationBlocked(ctx, tx, artistMerge)
		if err == nil && blocked {
			t.Error("provider-only tags from the secondary source blocked artist merge")
		}
		if err != nil {
			return err
		}
		artistMerge.ProviderID = uuid.New()
		blocked, err = musicBrainzMergePublicationBlocked(ctx, tx, artistMerge)
		if err == nil && blocked {
			t.Error("retained tags blocked a different provider's artist merge")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
