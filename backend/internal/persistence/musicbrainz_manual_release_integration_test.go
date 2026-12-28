//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestManualReleaseRematchAuthorizationAndRetirementPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	cache := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "manual", Endpoint: "https://example.invalid", ConfigurationIdentity: "manual"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity)
	local, artist, old, target, oldProvider := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
		{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{local}},
		{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist','')`, []any{local, artist}},
		{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'release')`, []any{oldProvider, provider.ID, old.String()}},
		{testpostgres.ManualBindingSQL("release", 1), []any{provider.ID, oldProvider, local}},
		{`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order) VALUES (?,?,'release',?,'not_found',now(),1,1)`, []any{source.ID, source.ConfigurationIdentity, old}},
	} {
		if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	repo := NewLibraryRepository(db)
	if err := repo.AuthorizeLibraryReleaseRematch(ctx, local, old); err != nil {
		t.Fatal(err)
	}
	if err := repo.AuthorizeLibraryReleaseRematch(ctx, uuid.New(), old); !errors.Is(err, ErrLibraryReleaseNotFound) {
		t.Fatalf("wrong local owner authorized: %v", err)
	}
	if err := repo.AuthorizeLibraryReleaseRematch(ctx, local, target); !errors.Is(err, ErrLibraryReleaseNotFound) {
		t.Fatalf("wrong MBID authorized: %v", err)
	}
	exec(`UPDATE musicbrainz_lookup_issue SET status='replacement_pending',replacement_mbid=? WHERE provider_source_id=? AND mbid=?`, target, source.ID, old)
	if err := repo.AuthorizeLibraryReleaseRematch(ctx, local, old); !errors.Is(err, ErrLibraryReleaseNotFound) {
		t.Fatalf("unblocked replacement authorized: %v", err)
	}
	exec(`UPDATE musicbrainz_lookup_issue SET merge_conflict_reason='cycle',merge_conflict_fetch_order=fetch_order WHERE provider_source_id=? AND mbid=?`, source.ID, old)
	if err := repo.AuthorizeLibraryReleaseRematch(ctx, local, old); err != nil {
		t.Fatalf("blocked replacement rejected: %v", err)
	}
	exec(`UPDATE musicbrainz_lookup_issue SET fetch_order=fetch_order+1 WHERE provider_source_id=? AND mbid=?`, source.ID, old)
	if err := repo.AuthorizeLibraryReleaseRematch(ctx, local, old); !errors.Is(err, ErrLibraryReleaseNotFound) {
		t.Fatalf("stale conflict authorized: %v", err)
	}
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'retired target')`,
		uuid.New(), provider.ID, target.String())
	exec(`INSERT INTO musicbrainz_manual_release_receipt(request_id,provider_id,source_id,configuration_identity,local_release_id,retired_mbid,target_mbid,preview_digest,intent)
		VALUES (?,?,?,?,?,?,?,?,'{}'::jsonb)`, uuid.New(), provider.ID, source.ID, source.ConfigurationIdentity, local, target, uuid.New(), strings.Repeat("a", 64))
	if err := repo.AuthorizeLibraryReleaseRematch(ctx, local, old); err != nil {
		t.Fatalf("replacement pointing to a retired target must allow choosing another candidate: %v", err)
	}
	detail, err := repo.ReadReleaseDetail(ctx, local)
	if err != nil || detail.MusicBrainzIssue == nil || !detail.MusicBrainzIssue.CanRematch || detail.MusicBrainzIssue.ConflictReason != "target_manually_retired" {
		t.Fatalf("manual eligibility disagrees with visible issue: %+v, %v", detail, err)
	}
	exec(`UPDATE musicbrainz_lookup_issue SET merge_conflict_fetch_order=fetch_order WHERE provider_source_id=? AND mbid=?`, source.ID, old)
	exec(`UPDATE app_setting SET setting_value='different' WHERE setting_name='musicbrainz_config_identity'`)
	if err := repo.AuthorizeLibraryReleaseRematch(ctx, local, old); !errors.Is(err, ErrLibraryReleaseNotFound) {
		t.Fatalf("stale source authorized: %v", err)
	}
	exec(`INSERT INTO musicbrainz_manual_release_receipt(request_id,provider_id,source_id,configuration_identity,local_release_id,retired_mbid,target_mbid,preview_digest,intent) VALUES (?,?,?,?,?,?,?,?, '{}'::jsonb)`,
		uuid.New(), provider.ID, source.ID, source.ConfigurationIdentity, local, old, target, strings.Repeat("a", 64))
	checkRetired := func() (bool, error) {
		var retired bool
		err := db.NewRaw(`SELECT EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+` AND retired.provider_id=? AND retired.retired_mbid=?)`, provider.ID, old).Scan(ctx, &retired)
		return retired, err
	}
	retired, err := checkRetired()
	if err != nil || retired {
		t.Fatalf("currently bound key retired: %v, %v", retired, err)
	}
	exec(`DELETE FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, provider.ID, oldProvider)
	retired, err = checkRetired()
	if err != nil || !retired {
		t.Fatalf("withdrawn key not retired: %v, %v", retired, err)
	}
}

func TestManualReleaseRematchDigestDistinguishesZeroAcoustID(t *testing.T) {
	captures := []IncomingGroupingCapture{{WorkID: uuid.New(), AcoustIDScores: map[string]float64{}}}
	recording := uuid.NewString()
	digest := func() string {
		t.Helper()
		captureDigest, err := matchingLocalRecheckCaptureDigest(captures)
		if err != nil {
			t.Fatal(err)
		}
		result, err := musicBrainzManualReleaseDigest(musicBrainzManualReleaseState{CaptureDigest: captureDigest})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	missing := digest()
	captures[0].AcoustIDScores[recording] = 0
	if digest() == missing {
		t.Fatal("rematch digest ignored an explicit zero AcoustID score for the same file and recording")
	}
}

func TestManualReleaseRematchMovesExactBindingsPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	cache := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "manual-move", Endpoint: "https://example.invalid", ConfigurationIdentity: "manual-move"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)`, source.ConfigurationIdentity)
	graph := publicationProviderTagAuthorityGraph()
	target := uuid.MustParse(graph.Releases[0].ProviderKey)
	var fields map[string]any
	if err := json.Unmarshal(graph.Entities[0].Fields, &fields); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(graph.Releases[0].RawSource, &raw); err != nil {
		t.Fatal(err)
	}
	fields["media"] = raw["media"]
	fields["id"] = target.String()
	raw["id"] = strings.ToUpper(target.String())
	var err error
	graph.Releases[0].RawSource, err = json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	graph.Entities[0].RawSource = graph.Releases[0].RawSource
	graph.Entities[0].Fields, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	graph.Entities[0].FieldEvidence["media"] = catalogdb.FieldEvidence{Authority: 3}
	graph.Entities = graph.Entities[:1]
	graph.Artists[0] = ProviderArtist{ID: graph.Artists[0].ID, ProviderKey: graph.Artists[0].ProviderKey}
	ticket, err := cache.BeginRefresh(ctx, source.ID, "release-lookup:"+target.String(), source.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now(), Payload: graph.Releases[0].RawSource, Graph: graph}); err != nil {
		t.Fatal(err)
	}
	local, artist, recording, localTrack, position := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	old, oldRelease, oldTrack := uuid.New(), uuid.New(), uuid.New()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
		{`INSERT INTO local_release(id,title) VALUES (?,'local title')`, []any{local}},
		{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist','')`, []any{local, artist}},
		{`INSERT INTO local_recording(id,title) VALUES (?,'local recording')`, []any{recording}},
		{`INSERT INTO local_track(id,title) VALUES (?,'local track')`, []any{localTrack}},
		{`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,0) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, []any{position, local, localTrack, recording}},
		{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'old')`, []any{oldRelease, provider.ID, old.String()}},
		{`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,displayed_number,present) VALUES (?,?,?,?,'1',false)`, []any{oldTrack, provider.ID, oldRelease, graph.Recordings[0].ID}},
		{testpostgres.ManualBindingSQL("release", 1), []any{provider.ID, oldRelease, local}},
		{testpostgres.ManualBindingSQL("track", 1), []any{provider.ID, oldTrack, localTrack}},
		{testpostgres.ManualBindingSQL("recording", 1), []any{provider.ID, graph.Recordings[0].ID, recording}},
		{`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order) VALUES (?,?,'release',?,'not_found',now(),1,1)`, []any{source.ID, source.ConfigurationIdentity, old}},
	} {
		if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Retain a Local recheck hold before attaching its variant to the position.
	// Work and location IDs can outlive inventory, but the root remains valid.
	holdOperation, recheck, root, variant := uuid.New(), uuid.New(), uuid.New(), domain.MediaVariantID{1}
	work, location := uuid.New(), uuid.New()
	rootPath := t.TempDir()
	targetPath, err := matchingLocalRecheckUnlinkTarget(rootPath, "album/track.flac")
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO source_root(id,configured_path,display_name,processing_mode) VALUES (?,?,'held root','in_place')`, root, rootPath)
	exec(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,10,now(),'sha256')`, variant)
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,'matching_apply_v1','succeeded','succeeded','{}'::jsonb,now())`, holdOperation)
	exec(`INSERT INTO matching_local_recheck(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot) VALUES (?,?,'waiting',now(),'{"version":1}'::jsonb)`, recheck, holdOperation)
	exec(`INSERT INTO matching_local_recheck_source(recheck_id,work_id,source_location_id,source_root_id,media_variant_id,unlink_target) VALUES (?,?,?,?,?,?)`, recheck, work, location, root, variant, targetPath)
	exec(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method) VALUES (?,?,?,false,true,'manual')`, uuid.New(), localTrack, variant)
	assertProtection := func(stage string) {
		t.Helper()
		for _, test := range []struct {
			name           string
			work, location uuid.UUID
			target         string
			want           bool
		}{
			{"exact source", work, location, rootPath + "/different.flac", true},
			{"overlapping unlink target", uuid.New(), uuid.New(), targetPath, true},
			{"unrelated source", uuid.New(), uuid.New(), rootPath + "/different.flac", false},
		} {
			got, err := matchingLocalRecheckProtectsSource(ctx, db, test.work, test.location, test.target)
			if err != nil || got != test.want {
				t.Fatalf("%s: %s protection=%v, want %v: %v", stage, test.name, got, test.want, err)
			}
		}
	}
	assertProtection("before rematch")
	testpostgres.SeedCatalogRevisions(t, db)
	repo := NewLibraryRepository(CheckMusicBrainzBindingSQL(t, db))
	intent := LibraryReleaseRematchIntent{Source: AutomaticFallbackProviderSource{ID: source.ID, ProviderID: provider.ID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity}, LocalID: local, OldMBID: old, TargetMBID: target, FreshAfter: time.Now().Add(-time.Hour), Assignments: []LibraryReleaseRematchAssignment{{PositionID: position, TargetTrackID: graph.Tracks[0].ID}}}
	candidate, err := repo.ReadLibraryReleaseRematchCandidate(ctx, intent)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidate.Positions) != 1 || candidate.Positions[0].CompatibleTargetTrackID == nil || *candidate.Positions[0].CompatibleTargetTrackID != graph.Tracks[0].ID {
		t.Fatalf("candidate compatibility: %+v", candidate)
	}
	otherRecording, otherKey := uuid.New(), uuid.New()
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'other')`, otherRecording, provider.ID, otherKey.String())
	exec(testpostgres.MoveBindingSQL("recording", "", `provider_id=? AND local_recording_id=?`), otherRecording, provider.ID, recording)
	candidate, err = repo.ReadLibraryReleaseRematchCandidate(ctx, intent)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Positions[0].CompatibleTargetTrackID != nil {
		t.Fatalf("unrelated recording marked compatible: %+v", candidate.Positions[0])
	}
	if _, err := repo.PreviewLibraryReleaseRematch(ctx, intent); !errors.Is(err, ErrLibraryReleaseRematchConflict) {
		t.Fatalf("unrelated recording preview: %v", err)
	}
	// Both target evidence and local compatibility now require following the
	// accepted recording alias rather than matching raw keys.
	targetRecordingKey := graph.Recordings[0].ProviderKey
	// A real merge moves the binding before retiring the old key.
	exec(testpostgres.MoveBindingSQL("recording", "", `provider_id=? AND local_recording_id=?`), graph.Recordings[0].ID, provider.ID, recording)
	exec(testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias
		(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
		VALUES (?,'recording',?,?::uuid,?::uuid,?,?,1)`), provider.ID, otherKey, targetRecordingKey, targetRecordingKey, source.ID, source.ConfigurationIdentity)
	exec(`UPDATE provider_release_track SET recording_id=? WHERE provider_id=? AND id=?`, otherRecording, provider.ID, graph.Tracks[0].ID)
	var digest string
	if !t.Run("read previews while an unrelated writer holds the global gate", func(t *testing.T) {
		holder, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := holder.Rollback(); err != nil {
				t.Error(err)
			}
		}()
		if err := lockSourceFingerprintMutations(t.Context(), holder); err != nil {
			t.Fatal(err)
		}
		previewCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		candidate, err := repo.ReadLibraryReleaseRematchCandidate(previewCtx, intent)
		if err != nil {
			t.Fatalf("read candidate while the global gate is held: %v", err)
		}
		if len(candidate.Positions) != 1 || candidate.Positions[0].CompatibleTargetTrackID == nil || *candidate.Positions[0].CompatibleTargetTrackID != graph.Tracks[0].ID {
			t.Fatalf("alias-compatible candidate: %+v", candidate)
		}
		digest, err = repo.PreviewLibraryReleaseRematch(previewCtx, intent)
		if err != nil {
			t.Fatalf("preview assigned tracks while the global gate is held: %v", err)
		}
	}) {
		return
	}
	confirmation := LibraryReleaseRematchConfirmation{RequestID: uuid.New(), PreviewDigest: digest}
	exec(`UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, position)
	if err := repo.ConfirmLibraryReleaseRematch(ctx, intent, confirmation); !errors.Is(err, ErrLibraryReleaseRematchConflict) {
		t.Fatalf("changed position accepted stale preview: %v", err)
	}
	digest, err = repo.PreviewLibraryReleaseRematch(ctx, intent)
	if err != nil {
		t.Fatal(err)
	}
	confirmation.PreviewDigest = digest
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES (?,'0.81')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, settings.MatchingPairThresholdKey)
	if err := repo.ConfirmLibraryReleaseRematch(ctx, intent, confirmation); !errors.Is(err, ErrLibraryReleaseRematchConflict) {
		t.Fatalf("changed pair threshold accepted stale preview: %v", err)
	}
	confirmation.PreviewDigest, err = repo.PreviewLibraryReleaseRematch(ctx, intent)
	if err != nil || confirmation.PreviewDigest == digest {
		t.Fatalf("changed pair threshold did not produce a new preview: %q, %v", confirmation.PreviewDigest, err)
	}

	// Both scopes protect the accepted pair against a manual rematch.
	editions := NewSetupManagerRepository(db)
	for _, pin := range []uuid.UUID{uuid.Nil, position} {
		if err := editions.SetMetadataEdition(ctx, local, pin, oldRelease); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.PreviewLibraryReleaseRematch(ctx, intent); !errors.Is(err, ErrLibraryReleaseRematchConflict) {
			t.Fatalf("preview with old edition pinned at %v: %v", pin, err)
		}
		if err := repo.ConfirmLibraryReleaseRematch(ctx, intent, confirmation); !errors.Is(err, ErrLibraryReleaseRematchConflict) {
			t.Fatalf("confirm with old edition pinned at %v: %v", pin, err)
		}
		var retained uuid.UUID
		if err := db.NewRaw(`SELECT provider_release_id FROM metadata_edition WHERE release_id=?
			AND position_id IS NOT DISTINCT FROM NULLIF(?::uuid,?::uuid) AND provider_id=? AND pinned`,
			local, pin, uuid.Nil, provider.ID).Scan(ctx, &retained); err != nil || retained != oldRelease {
			t.Fatalf("old edition pin at %v after conflict: %s, %v", pin, retained, err)
		}
		if err := editions.SetMetadataEdition(ctx, local, pin, uuid.Nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := editions.SetMetadataEdition(ctx, local, uuid.Nil, oldRelease, provider.ID); err != nil {
		t.Fatal(err)
	}
	original, err := readMetadataEdition(ctx, db, local, position)
	if err != nil || original.DecisionID == uuid.Nil || original.ProviderTrackID != oldTrack {
		t.Fatalf("initial rematch decision: %+v, %v", original, err)
	}
	// A retained first attempt remains the owner of its frozen output; rematch
	// should commit new binding debt rather than waiting for its worker.
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	// Preview with CURRENT already present so a digest mismatch cannot
	// masquerade as the legacy writer's publication guard.
	published, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = published.Rollback() }()
	if _, err := published.ExecContext(ctx, testpostgres.PublicationSourceCTE+`
		INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
			ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
		SELECT source_sha256,id,?,?,?,'album/track.flac','{}','{}','{}','{}',1,now() FROM fixture_probe`,
		position, epoch, uuid.New()); err != nil {
		t.Fatal(err)
	}
	legacy := LibraryRepository{db: published}
	currentDigest, err := legacy.PreviewLibraryReleaseRematch(ctx, intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.ConfirmLibraryReleaseRematch(ctx, intent, LibraryReleaseRematchConfirmation{
		RequestID: uuid.New(), PreviewDigest: currentDigest,
	}); !errors.Is(err, ErrLibraryReleaseRematchConflict) {
		t.Fatalf("legacy rematch on CURRENT: %v", err)
	}
	if err := published.Rollback(); err != nil {
		t.Fatal(err)
	}
	operation, candidateGeneration := uuid.New(), uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,safe_error,finished_at)
		VALUES (?,'publish_track_v1','failed','failed',
		jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'),'fixture',now())`,
		operation, position, epoch)
	exec(`INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
		VALUES (?,?,?,?,'audio','queued','{"fixture":"frozen"}','{"fixture":"path"}')`, operation, position, epoch, candidateGeneration)
	digest, err = repo.PreviewLibraryReleaseRematch(ctx, intent)
	if err != nil {
		t.Fatalf("preview with retained first attempt: %v", err)
	}
	confirmation.PreviewDigest = digest
	client := openPublicationRiver(t, db)
	injected := errors.New("injected edition artwork enqueue failure")
	repo.WithArtistPhotoJobs(failAfterArtistPhotoInsert{RiverInserter: client, err: injected})
	func() {
		// Pin a separate session before confirm. PostgreSQL lets a session
		// take an exclusive lock over its own leaked shared lock.
		probe, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := probe.Rollback(); err != nil {
				t.Error(err)
			}
		}()
		if err := repo.ConfirmLibraryReleaseRematch(ctx, intent, confirmation); !errors.Is(err, injected) {
			t.Fatalf("artwork admission did not fail the binding transaction: %v", err)
		}
		lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := lockOutputAdmissionGateExclusive(lockCtx, probe); err != nil {
			t.Fatalf("acquire exclusive output gate after failed rematch: %v", err)
		}
	}()
	assertProtection("failed rematch")
	if got, err := readMetadataEdition(ctx, db, local, position); err != nil || got != original {
		t.Fatalf("failed rematch changed accepted pair: %+v, %v", got, err)
	}
	var rolledBackBinding uuid.UUID
	if err := db.NewRaw(`SELECT provider_release_id FROM provider_local_release WHERE local_release_id=?`, local).
		Scan(ctx, &rolledBackBinding); err != nil || rolledBackBinding != oldRelease {
		t.Fatalf("failed artwork handoff committed release binding=%s: %v", rolledBackBinding, err)
	}
	var requests int
	if err := db.NewRaw(`SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`,
		epoch, position).Scan(ctx, &requests); err != nil || requests != 0 {
		t.Fatalf("failed rematch committed reconciliation demand: requests=%d err=%v", requests, err)
	}
	repo.WithArtistPhotoJobs(client)
	hook := &discographyCASRaceHook{target: "UPDATE MANUAL_TRACK_REVISION"}
	hook.change = func(ctx context.Context) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, position); err != nil {
				return err
			}
			return advanceManualPosition(ctx, tx, position)
		})
	}
	racing := NewLibraryRepository(db.WithQueryHook(hook))
	racing.WithArtistPhotoJobs(client)
	if err := racing.ConfirmLibraryReleaseRematch(ctx, intent, confirmation); !errors.Is(err, ErrLibraryReleaseRematchConflict) || !hook.fired || hook.err != nil {
		t.Fatalf("concurrent metadata change: fired=%t writer=%v err=%v", hook.fired, hook.err, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`,
		epoch, position).Scan(ctx, &requests); err != nil || requests != 0 {
		t.Fatalf("stale rematch retained demand: requests=%d err=%v", requests, err)
	}
	confirmation.PreviewDigest, err = repo.PreviewLibraryReleaseRematch(ctx, intent)
	if err != nil {
		t.Fatal(err)
	}
	writerCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if err := repo.ConfirmLibraryReleaseRematch(writerCtx, intent, confirmation); err != nil {
		t.Fatal(err)
	}
	assertProtection("committed rematch")
	var generation, dirtyGeneration int64
	var requiresCurrent bool
	if err := db.NewRaw(`SELECT r.requested_generation,r.requires_current,d.generation
		FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d
		ON (d.output_epoch,d.position_id)=(r.output_epoch,r.position_id) AND d.scope='binding_change'
		WHERE r.output_epoch=? AND r.position_id=?`, epoch, position).
		Scan(ctx, &generation, &requiresCurrent, &dirtyGeneration); err != nil || generation != 1 || dirtyGeneration != generation || requiresCurrent {
		t.Fatalf("rematch binding debt: generation=%d dirty=%d requires_current=%v err=%v", generation, dirtyGeneration, requiresCurrent, err)
	}
	if err := repo.ConfirmLibraryReleaseRematch(ctx, intent, confirmation); err != nil {
		t.Fatalf("replay: %v", err)
	}
	assertProtection("replay")
	var replayGeneration int64
	var operations, attempts int
	var unchanged bool
	if err := db.NewRaw(`SELECT r.requested_generation,(SELECT count(*) FROM operation WHERE id<>?),
		(SELECT count(*) FROM track_publication_attempt),
		EXISTS (SELECT 1 FROM track_publication_attempt WHERE operation_id=? AND position_id=? AND epoch=?
		AND candidate_generation=? AND frozen_inputs='{"fixture":"frozen"}'::jsonb AND namespace_manifest='{"fixture":"path"}'::jsonb)
		FROM publication_reconciliation_request r WHERE r.output_epoch=? AND r.position_id=?`,
		holdOperation, operation, position, epoch, candidateGeneration, epoch, position).
		Scan(ctx, &replayGeneration, &operations, &attempts, &unchanged); err != nil || replayGeneration != generation || operations != 1 || attempts != 1 || !unchanged {
		t.Fatalf("replay or rematch altered retained operation: generation=%d operations=%d attempts=%d unchanged=%v err=%v",
			replayGeneration, operations, attempts, unchanged, err)
	}
	var artworkJobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job j JOIN library_artwork_delivery d ON d.river_job_id=j.id
		WHERE j.kind=? AND j.args->>'release_mbid'=?`, (LibraryEditionArtworkArgs{}).Kind(), target.String()).
		Scan(ctx, &artworkJobs); err != nil || artworkJobs != 1 {
		t.Fatalf("rematch artwork jobs=%d, want one exact edition after replay: %v", artworkJobs, err)
	}
	var releaseID, trackID, positionTrack uuid.UUID
	var title string
	if err := db.NewRaw(`SELECT b.provider_release_id,t.provider_track_id,p.track_id,l.title FROM provider_local_release b JOIN provider_local_track t ON t.provider_id=b.provider_id AND t.local_track_id=? JOIN release_track p ON p.id=? JOIN local_release l ON l.id=b.local_release_id WHERE b.provider_id=? AND b.local_release_id=?`, localTrack, position, provider.ID, local).Scan(ctx, &releaseID, &trackID, &positionTrack, &title); err != nil {
		t.Fatal(err)
	}
	if releaseID != graph.Releases[0].ID || trackID != graph.Tracks[0].ID || positionTrack != localTrack || title != "local title" {
		t.Fatalf("unexpected moved state: %s %s %s %q", releaseID, trackID, positionTrack, title)
	}
	if got, err := readMetadataEdition(ctx, db, local, position); err != nil || !got.Admitted || got.Pinned ||
		got.DecisionID == original.DecisionID || got.ProviderReleaseID != releaseID || got.ProviderTrackID != trackID {
		t.Fatalf("confirmed rematch lost accepted pair: %+v, %v", got, err)
	}
	var receipts, issues, aliases int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM musicbrainz_manual_release_receipt WHERE request_id=?), (SELECT count(*) FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND mbid=?), (SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='release' AND old_mbid=?)`, confirmation.RequestID, source.ID, old, provider.ID, old).Scan(ctx, &receipts, &issues, &aliases); err != nil {
		t.Fatal(err)
	}
	if receipts != 1 || issues != 1 || aliases != 0 {
		t.Fatalf("receipts=%d issues=%d aliases=%d", receipts, issues, aliases)
	}
}
