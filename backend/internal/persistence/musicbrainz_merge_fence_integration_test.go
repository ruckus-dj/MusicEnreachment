//go:build integration

package persistence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzMergeFencesAffectedPublicationAndVariantsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	owner, release, track, position := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	variant, otherVariant := uuid.New(), uuid.New()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
			{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{position, release, track}},
		} {
			if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
				return err
			}
		}
		if err := seedRecordingCreditBaselineTx(ctx, tx, position, track, "Recording", "Artist"); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT recording_id FROM release_track WHERE id=?`, position).Scan(ctx, &owner)
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO media_variant(id,size_bytes) VALUES (?,1),(?,2)`, variant, otherVariant)
	const insertSource = `INSERT INTO track_source(id,track_id,media_variant_id,decision_method) VALUES (?,?,?,'manual')`
	exec(insertSource, uuid.New(), track, variant)
	primary := seedMusicBrainzRecordingMerge(t, ctx, db, source, owner)
	unrelated := seedMusicBrainzRecordingMerge(t, ctx, db, source, uuid.Nil)

	// If a new Local hold owns the associated variant first, defer and do
	// not turn transient row-lock contention into a persisted conflict.
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if err := lockNewMatchingLocalRecheckHolds(ctx, holder, []uuid.UUID{variant}); err != nil {
		t.Fatal(err)
	}
	if conflict, err := repo.acceptMusicBrainzMerge(ctx, primary, moveMusicBrainzRecordingBinding); !errors.Is(err, errMusicBrainzMergeStale) || conflict != "" {
		t.Fatalf("merge racing a variant hold = %q, %v; want transient deferral", conflict, err)
	}
	var conflictStored bool
	if err := db.NewRaw(`SELECT merge_conflict_reason IS NOT NULL FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND mbid=?`, source.ID, primary.OldMBID).Scan(ctx, &conflictStored); err != nil || conflictStored {
		t.Fatalf("variant contention changed the redirect: conflict=%v, err=%v", conflictStored, err)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}

	// No attempt/source exists for these insertions before the merge locks its
	// scope. An unrelated automatic merge on the very same provider source
	// must finish while the first one still holds all of its locks.
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	operation := uuid.New()
	insertFirstAttempt := func(ctx context.Context) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='300ms'`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'publish_track_v1','queued','queued',
				jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'))`, operation, position, epoch); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
				(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
				VALUES (?,?,?,?,'audio','queued','{}','{}')`, operation, position, epoch, uuid.New())
			return err
		})
	}
	if conflict, err := repo.acceptMusicBrainzMerge(ctx, primary, func(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
		otherCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		if conflict, err := repo.acceptMusicBrainzMerge(otherCtx, unrelated, moveMusicBrainzRecordingBinding); err != nil || conflict != "" {
			return "", fmt.Errorf("unrelated merge while first merge is open: conflict=%q, err=%w", conflict, err)
		}
		assertPublicationLockTimeout(t, insertFirstAttempt(ctx))
		assertPublicationLockTimeout(t, publicationGuardWriteWithTimeout(ctx, db, insertSource, uuid.New(), track, otherVariant))
		assertPublicationLockTimeout(t, db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return lockNewMatchingLocalRecheckHolds(ctx, tx, []uuid.UUID{variant})
		}))
		return moveMusicBrainzRecordingBinding(ctx, tx, merge)
	}); err != nil || conflict != "" {
		t.Fatalf("accept fenced merge: conflict=%q, err=%v", conflict, err)
	}
	if err := insertFirstAttempt(ctx); err != nil {
		t.Fatal(err)
	}
	exec(insertSource, uuid.New(), track, otherVariant)
}

func musicBrainzMergeTestExec(t *testing.T, ctx context.Context, db *bun.DB) func(string, ...any) {
	t.Helper()
	return func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func seedMusicBrainzMergeSource(t *testing.T, ctx context.Context, db *bun.DB) (*ProviderCacheRepository, ProviderSource) {
	t.Helper()
	repo := NewProviderCacheRepository(db)
	source := ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "merge-fence",
		Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "merge-fence"}
	if err := repo.CreateProvider(ctx, &Provider{ID: source.ProviderID, Code: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	musicBrainzMergeTestExec(t, ctx, db)(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	return repo, source
}

func seedMusicBrainzRecordingMerge(t *testing.T, ctx context.Context, db *bun.DB, source ProviderSource, owner uuid.UUID) musicBrainzMerge {
	t.Helper()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	old, target, oldID := uuid.NewString(), uuid.NewString(), uuid.New()
	hash := bytes.Repeat([]byte{1}, 32)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'old'),(?,?,?,'target')`,
		oldID, source.ProviderID, old, uuid.New(), source.ProviderID, target)
	if owner != uuid.Nil {
		exec(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method)
			VALUES (?,?,?,'manual')`, source.ProviderID, oldID, owner)
	}
	exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,
		replacement_mbid,generation,fetch_order,observed_at) VALUES (?,?,'recording',?,'replacement_pending',?,1,1,now())`,
		source.ID, source.ConfigurationIdentity, old, target)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,raw_source,authority,
		complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'recording',?,'target',jsonb_build_object('id',?::text),3,true,1,1,now())`, source.ID, source.ProviderID, target, target)
	exec(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order,
		accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
		VALUES (?,?,?,jsonb_build_object('id',?::text),now(),1,1,1,?,?)`, source.ID, source.ProviderID, "recording-lookup:"+target, target, hash, source.ConfigurationIdentity)
	return musicBrainzMerge{Source: source, Kind: "recording", OldMBID: old, TargetMBID: target,
		IssueFetchOrder: 1, TargetContentRevision: 1, TargetAcceptedGeneration: 1, TargetPayloadSHA256: hash}
}
