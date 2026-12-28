//go:build integration

package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// These destructive fixture mutations model lost execution authority only
// after the real Local workflow has admitted its durable publication.
func verifyMatchingRecheckPublicationLostAuthority(t *testing.T, ctx context.Context, fixture analysisDispatchFixture,
	recheck, position uuid.UUID, outputPath string, mode localRecheckProviderMode, releaseID, localEdition uuid.UUID,
) {
	t.Helper()
	var operation uuid.UUID
	var jobID int64
	var currentBefore string
	if err := fixture.database.NewRaw(`SELECT m.operation_id,o.river_job_id,to_jsonb(p)::text
		FROM matching_local_recheck_publication m
		JOIN operation o ON o.id=m.operation_id
		JOIN track_publication_attempt a ON a.operation_id=o.id
		JOIN track_publication p ON p.position_id=m.position_id AND p.generation=m.predecessor_generation
		WHERE m.recheck_id=? AND m.position_id=? AND m.predecessor_position_id=m.position_id
		AND a.intent_kind='rewrite' AND jsonb_typeof(a.frozen_inputs->'provider_tags')='object'`,
		recheck, position).Scan(ctx, &operation, &jobID, &currentBefore); err != nil {
		t.Fatalf("read admitted Local publication: %v", err)
	}
	fileBefore, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode == localRecheckPinAfterAdmission {
		err = fixture.setup.SetMetadataEdition(ctx, releaseID, position, localEdition)
	} else {
		err = fixture.database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := persistence.AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			if mode == localRecheckProviderManualChange {
				_, err := tx.NewRaw(`UPDATE release_track SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb,true),
					metadata_revision=metadata_revision+1 WHERE id=?`,
					`{"version":1,"scope":"position","desired":{"title":{"state":"value","value":"Manual after admission","authority":"manual","provenance":{"kind":"manual"}}}}`, position).Exec(ctx)
				return err
			}
			// Keep the live binding valid: an accidental fallback to the ordinary
			// provider rewrite would otherwise be rejected for an unrelated reason.
			result, err := tx.NewRaw(`DELETE FROM matching_local_recheck_publication WHERE operation_id=?`, operation).Exec(ctx)
			if err != nil {
				return err
			}
			if count, err := result.RowsAffected(); err != nil || count != 1 {
				return fmt.Errorf("remove receipt: rows=%d err=%v", count, err)
			}
			return nil
		})
	}
	if err != nil {
		t.Fatalf("change publication authority: %v", err)
	}
	setMatchingRiverJobRunning(t, ctx, fixture.database, jobID)
	executor := service.NewPublicationExecutor(persistence.NewSetupManagerRepository(fixture.database), fixture.registry,
		tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH},
		publication.NewCoordinator(), uuid.New(), matchingRecheckHashCommands{})
	worker := NewPublicationWorker(executor, nil)
	deliveryErr := worker.Work(ctx, &river.Job[publication.TrackArgs]{JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1}, Args: publication.TrackArgs{OperationID: operation}})
	// A refused execution can be translated to a postponement or even a
	// handled result; durable CURRENT and its file are the safety assertion.
	fileAfter, err := os.ReadFile(outputPath)
	if err != nil || !bytes.Equal(fileBefore, fileAfter) {
		t.Fatalf("lost authority modified CURRENT file: delivery=%v read=%v", deliveryErr, err)
	}
	var currentAfter string
	if err := fixture.database.NewRaw(`SELECT to_jsonb(p)::text FROM track_publication p WHERE position_id=?`, position).Scan(ctx, &currentAfter); err != nil || currentAfter != currentBefore {
		t.Fatalf("lost authority replaced CURRENT: delivery=%v read=%v before=%s after=%s", deliveryErr, err, currentBefore, currentAfter)
	}
}

// bindRecheckPositionToMusicBrainz establishes an exact existing provider
// binding without changing the Local assignment. The provider track UUID is
// taken from the accepted source projection, not the transport MBID.
func bindRecheckPositionToMusicBrainz(t *testing.T, ctx context.Context, db *bun.DB, position uuid.UUID, releaseMBID string) {
	t.Helper()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		q := `SELECT release.id, release.provider_id, track.track_id, track.recording_id
			FROM provider_release release
			JOIN provider_source_release_track track ON track.provider_id=release.provider_id AND track.release_id=release.id
			WHERE release.provider_key=? AND track.present`
		var release, provider, track, recording uuid.UUID
		if err := tx.NewRaw(q, releaseMBID).Scan(ctx, &release, &provider, &track, &recording); err != nil {
			return err
		}
		var localRelease, localTrack, localRecording uuid.UUID
		if err := tx.NewRaw(`SELECT release_id,track_id,recording_id FROM release_track WHERE id=?`, position).
			Scan(ctx, &localRelease, &localTrack, &localRecording); err != nil {
			return err
		}
		if err := testpostgres.SeedCatalogRevisionsTx(ctx, tx); err != nil {
			return err
		}
		for _, binding := range []struct {
			kind  string
			id    uuid.UUID
			local uuid.UUID
		}{
			{"release", release, localRelease},
			{"track", track, localTrack},
			{"recording", recording, localRecording},
		} {
			if err := bindingidentity.ProvisionEntity(ctx, tx, binding.kind, provider, binding.id); err != nil {
				return err
			}
			query := bindingidentity.InsertProvisionedSQL(binding.kind, `VALUES (?,?,?,'automatic',?)`, "")
			if _, err := persistence.WriteCatalogBindingForTest(ctx, tx, binding.kind, query,
				provider, binding.id, binding.local, persistence.DecisionOriginLocalFallback); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("bind exact MusicBrainz position: %v", err)
	}
}

type matchingRecheckHashCommands struct{}

type matchingRecheckNoLyrics struct{}

func (matchingRecheckNoLyrics) Lookup(context.Context, lrclib.Metadata) (lrclib.LookupResult, error) {
	return lrclib.LookupResult{Outcome: lrclib.LookupNotFound}, nil
}

type captureLocalFallbackCommit struct {
	*persistence.IncomingMatchCandidateRepository
	commit   persistence.AutomaticLocalFallbackCommit
	before   func(context.Context, persistence.AutomaticLocalFallbackCommit)
	applyErr error
}

func (capture *captureLocalFallbackCommit) ApplyAutomaticLocalFallback(ctx context.Context, commit persistence.AutomaticLocalFallbackCommit) (persistence.AutomaticLocalFallbackResult, error) {
	capture.commit = commit
	if capture.before != nil {
		capture.before(ctx, commit)
	}
	result, err := capture.IncomingMatchCandidateRepository.ApplyAutomaticLocalFallback(ctx, commit)
	capture.applyErr = err
	return result, err
}

// capturedLocalFallbackTarget is the exact revision evidence the automatic
// calculator observed. A manual decision made between capture and apply must
// present the same revisions so it is a real operation on that target rather
// than a fabricated intent.
type capturedLocalFallbackTarget struct {
	Target struct {
		GroupRevision       string `json:"group_revision"`
		ActiveGroupRevision string `json:"active_group_revision"`
		AuthorityRevision   int64  `json:"authority_revision"`
	} `json:"target"`
}

func confirmMatchingLocalFromFallbackCommit(
	t *testing.T, ctx context.Context, candidates *persistence.IncomingMatchCandidateRepository,
	commit persistence.AutomaticLocalFallbackCommit,
) persistence.MatchingLocalPreview {
	t.Helper()
	var target capturedLocalFallbackTarget
	if err := json.Unmarshal(commit.LayoutTarget, &target); err != nil {
		t.Fatalf("decode captured automatic Local target: %v", err)
	}
	revision := target.Target.ActiveGroupRevision
	if revision == "" {
		revision = target.Target.GroupRevision
	}
	intent := persistence.MatchingLocalIntent{
		ProviderReleaseID:         commit.ProviderReleaseID,
		ExpectedGroupRevision:     revision,
		ExpectedAuthorityRevision: target.Target.AuthorityRevision,
		Assignments:               append([]persistence.MatchingLocalAssignment(nil), commit.Assignments...),
	}
	preview, err := candidates.PreviewMatchingLocal(ctx, commit.GroupID, intent)
	if err != nil {
		t.Fatalf("preview manual Local decision from the captured automatic intent: %v", err)
	}
	receipt, err := candidates.ConfirmMatchingLocal(ctx, commit.GroupID, intent, preview.PreviewDigest, uuid.New())
	if err != nil {
		t.Fatalf("confirm manual Local decision from the captured automatic intent: %v", err)
	}
	return receipt
}

const matchingRecheckAudio = `{"index":0,"codec_type":"audio","codec_name":"flac","sample_rate":"48000","channels":2,"channel_layout":"stereo","bits_per_raw_sample":"24"}`
const matchingRecheckProbe = `{"format":{"format_name":"flac","duration":"1.500"},"streams":[` + matchingRecheckAudio + `]}`

func (matchingRecheckHashCommands) Run(_ context.Context, executable string, args ...string) (service.PublicationCommandResult, error) {
	result := service.PublicationCommandResult{QuiescenceEstablished: true}
	switch {
	case slices.Contains(args, "hash"):
		result.Output = []byte("SHA256=" + strings.Repeat("a", 64))
	case slices.Contains(args, "format=duration"):
		result.Output = []byte(`{"format":{"duration":"1.500"}}`)
	case slices.Contains(args, "-version"):
		name := strings.TrimSuffix(filepath.Base(executable), ".exe")
		result.Output = []byte(name + " version " + analysisDispatchRelease)
	case slices.Contains(args, "-protocols"):
		result.Output = []byte("Input:\n fd\n file\nOutput:\n file\n")
	default:
		return result, fmt.Errorf("unexpected publication command: %v", args)
	}
	return result, nil
}

func (matchingRecheckHashCommands) RunFile(context.Context, tools.FileCommandRequest) (service.PublicationCommandResult, error) {
	// The CURRENT FLAC fixture contains two attached pictures.
	const probe = `{"format":{"format_name":"flac"},"streams":[` + matchingRecheckAudio + `,
		{"index":1,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}},
		{"index":2,"codec_type":"video","codec_name":"mjpeg","disposition":{"attached_pic":1}}]}`
	return service.PublicationCommandResult{QuiescenceEstablished: true, Output: []byte(probe)}, nil
}

func seedLocalRecheckCurrent(t *testing.T, ctx context.Context, fixture analysisDispatchFixture,
	position uuid.UUID,
) (native, digest string) {
	t.Helper()
	root, configured, err := fixture.registry.GetOutputDirectory(ctx)
	if err != nil || !configured {
		t.Fatalf("read fixture output root: %v", err)
	}
	const relative = "local.flac"
	native = filepath.Join(root, relative)
	audio, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, audio, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (metadata.Writer{}).Write(ctx, native, map[string][]string{
		"TITLE": {"Local before recovery"}, "CATALOGNUMBER": {"LOCAL-1"}, "X-USER": {"keep"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	capture, err := (metadata.Reader{}).Read(ctx, native, metadata.ReadRequest{CoverInspection: true})
	if err != nil {
		t.Fatal(err)
	}
	assets, err := service.ObservePublicationAssets(capture)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(native)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(native)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	digest = hex.EncodeToString(sum[:])
	size, mtime := info.Size(), info.ModTime().UnixMicro()
	lossless, channels, rate, depth := true, 2, 48000, 24
	enc := func(value any) string {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	ownership := enc(persistence.PublicationCurrentOwnership{Version: 1,
		Identity: persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: digest}})
	observed := enc(persistence.PublicationCurrentAudio{Version: 1, Facts: persistence.PersistedAudioFacts{
		StreamIndex: 0, Codec: "flac", Lossless: &lossless, Channels: &channels, ChannelLayout: "stereo",
		SampleRate: &rate, BitDepth: &depth, Container: "flac", SupportedSourceContainer: true,
	}})
	keyHash := sha256.Sum256([]byte(relative))
	claim, generation := uuid.New(), uuid.New()
	if _, err := fixture.database.NewRaw(`WITH current AS (
		INSERT INTO track_publication(position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,
			actual_assets,quality_policy_version,validated_at,source_sha256,source_probe_result_id)
		SELECT ?,output_epoch,?,?,?::jsonb,?::jsonb,?::jsonb,?::jsonb,?,now(),probe.source_sha256,probe.id
		FROM publication_namespace_state
		CROSS JOIN source_analysis_step step
		JOIN media_probe_result probe ON probe.id=step.success_probe_result_id
		WHERE step.work_id=? AND step.step='probe'
		RETURNING position_id,epoch,generation
	), file_claim AS (
		INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
		SELECT ?,epoch,?,?,?,'file',position_id FROM current RETURNING id
	) INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation)
	SELECT file_claim.id,current.position_id,current.generation FROM file_claim,current`,
		position, generation, relative, ownership, observed, enc(persistence.PublicationCommitMetadata{Version: 1, Tags: capture.Tags}),
		enc(assets), publication.QualityPolicyVersion, fixture.work.ID, claim, keyHash[:], relative, relative).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	return native, digest
}

func prepareMatchingPublicationAdmissionFixture(t *testing.T, ctx context.Context, fixture analysisDispatchFixture) {
	t.Helper()
	result, err := fixture.database.NewRaw(`UPDATE media_probe_result SET ffprobe_json=?::jsonb
		WHERE id=(SELECT success_probe_result_id FROM source_analysis_step WHERE work_id=? AND step='probe')`,
		matchingRecheckProbe, fixture.work.ID).Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("complete saved probe facts for the exact work: rows=%d err=%v", rows, err)
	}
	if err := fixture.settings.SetMany(ctx, map[string]string{
		settings.PublicationFormatKey: "source", settings.PublicationPathTemplateKey: "MusicBrainz.{EXT}",
	}); err != nil {
		t.Fatal(err)
	}
}

func grantMatchingMovePredecessorSource(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, association, position uuid.UUID) {
	t.Helper()
	if _, err := fixture.database.NewRaw(`WITH selected AS (
		UPDATE track_source SET selected=true WHERE id=? RETURNING media_variant_id
	) INSERT INTO position_source_authority(position_id,mode,revision,publication_epoch,publication_generation,source_location_id,media_variant_id)
	SELECT p.position_id,'automatic',?,p.epoch,p.generation,?,s.media_variant_id
	FROM track_publication p,selected s WHERE p.position_id=?`, association, uuid.New(), fixture.track.ID, position).Exec(ctx); err != nil {
		t.Fatal(err)
	}
}

func verifyMatchingMoveAdmission(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, client persistence.RiverInserter, recheck, predecessor uuid.UUID, predecessorHash string, samePath bool) {
	t.Helper()
	var task struct {
		OperationID uuid.UUID `bun:"operation_id"`
		JobID       int64     `bun:"river_job_id"`
	}
	if err := fixture.database.NewRaw(`SELECT o.id AS operation_id, o.river_job_id
		FROM matching_local_recheck r
		JOIN matching_local_recheck_publication m ON m.recheck_id=r.id
		JOIN operation o ON o.id=m.operation_id
		JOIN river_job j ON j.id=o.river_job_id
		JOIN track_publication_attempt a ON a.operation_id=m.operation_id
		JOIN publication_source_hold h ON h.operation_id=m.operation_id
		JOIN track_publication old ON old.position_id=m.predecessor_position_id AND old.generation=m.predecessor_generation
		JOIN release_track dest ON dest.id=m.position_id
		JOIN metadata_edition e ON e.release_id=dest.release_id AND e.position_id IS NULL AND NOT e.pinned
		JOIN provider c ON c.id=e.provider_id AND c.code='musicbrainz'
		JOIN provider_local_track t ON t.provider_id=e.provider_id AND t.local_track_id=dest.track_id
			AND t.binding_release_id=e.provider_release_id
		JOIN metadata_edition_track pair ON pair.decision_id=e.decision_id AND pair.position_id=dest.id
			AND pair.provider_track_id=t.provider_track_id
			AND a.frozen_inputs->'metadata_source'=jsonb_build_object('provider_id',e.provider_id,
				'edition_id',e.provider_release_id,'provider_track_id',pair.provider_track_id)
		JOIN matching_local_recheck_source s ON s.recheck_id=r.id AND s.work_id=h.work_id AND s.source_location_id=h.source_location_id
			AND s.media_variant_id=h.media_variant_id
		JOIN operation_tool_read_hold tool ON tool.operation_id=m.operation_id
		WHERE r.id=? AND r.state='publishing' AND m.predecessor_position_id=? AND m.position_id<>old.position_id AND m.same_path=?
		AND old.ownership->'identity'->>'sha256'=?
		AND a.position_id=m.position_id AND a.candidate_generation=m.candidate_generation
		AND a.expected_generation IS NULL AND a.frozen_inputs->>'source_authority_mode'='automatic'
		AND o.state='queued' AND j.kind=? AND j.queue=? AND a.intent_kind='audio'
		AND h.work_id=? AND h.source_location_id=? AND tool.installation_id=?
		AND NOT EXISTS(SELECT 1 FROM track_publication WHERE position_id=m.position_id)`,
		recheck, predecessor, samePath, predecessorHash, (publication.AssetsArgs{}).Kind(), publication.AssetsQueue,
		fixture.work.ID, fixture.track.ID, fixture.installationID).Scan(ctx, &task); err != nil {
		t.Fatalf("winning recheck did not atomically admit moved asset preparation and hold: %v", err)
	}
	setMatchingRiverJobRunning(t, ctx, fixture.database, task.JobID)
	preparer := service.NewPublicationAssetPreparer(fixture.setup, client,
		service.NewPublicationLyricsResolver(fixture.registry, nil), fixture.registry, tools.Platform{}, nil)
	if err := preparer.PreparePublicationAssets(ctx, task.OperationID, task.JobID, 1); err != nil {
		t.Fatalf("prepare moved publication: %v", err)
	}
	var ready bool
	if err := fixture.database.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM operation o JOIN river_job j ON j.id=o.river_job_id
		JOIN publication_source_hold h ON h.operation_id=o.id AND h.river_job_id=j.id
		WHERE o.id=? AND j.id<>? AND j.kind=? AND j.queue=?)`,
		task.OperationID, task.JobID, (publication.TrackArgs{}).Kind(), publication.Queue).Scan(ctx, &ready); err != nil || !ready {
		t.Fatalf("prepared moved publication did not hand off its source hold: %t, %v", ready, err)
	}
}

func verifyMatchingRecheckSamePositionPublication(t *testing.T, ctx context.Context, fixture analysisDispatchFixture,
	coordinator *publication.Coordinator, recheck, association, position uuid.UUID, outputPath, beforeHash string, changeBinding bool,
) uuid.UUID {
	t.Helper()
	type delivery struct {
		OperationID uuid.UUID `bun:"operation_id"`
		JobID       int64     `bun:"river_job_id"`
		Generation  uuid.UUID `bun:"candidate_generation"`
		Predecessor uuid.UUID `bun:"predecessor_generation"`
		Frozen      string    `bun:"frozen_inputs"`
	}
	const currentDelivery = `SELECT m.operation_id,o.river_job_id,m.candidate_generation,m.predecessor_generation,a.frozen_inputs::text
		FROM matching_local_recheck_publication m
		JOIN matching_local_recheck r ON r.id=m.recheck_id AND r.state='publishing'
		JOIN operation o ON o.id=m.operation_id JOIN river_job j ON j.id=o.river_job_id
		JOIN track_publication_attempt a ON a.operation_id=o.id AND a.expected_generation=m.predecessor_generation
		JOIN track_publication p ON p.position_id=m.position_id AND p.generation=m.predecessor_generation
		JOIN publication_namespace_reservation n ON n.namespace_claim_id=m.predecessor_claim_id AND n.generation=p.generation AND n.position_id=p.position_id
		WHERE m.recheck_id=? AND m.position_id=? AND m.predecessor_position_id=m.position_id AND m.same_path
		AND p.ownership->'identity'->>'sha256'=? AND a.intent_kind='rewrite' AND jsonb_typeof(a.frozen_inputs->'provider_tags')='object'
		AND a.position_id=m.position_id AND a.candidate_generation=m.candidate_generation
		AND j.kind=? AND j.queue=? AND j.args->>'operation_id'=o.id::text AND o.state='queued'
		AND EXISTS(SELECT 1 FROM matching_local_recheck_source s WHERE s.recheck_id=r.id AND s.work_id=?)
		AND NOT EXISTS(SELECT 1 FROM publication_source_hold h WHERE h.operation_id=m.operation_id)`
	var task delivery
	if err := fixture.database.NewRaw(currentDelivery+` AND a.prepared_lyrics IS NULL`,
		recheck, position, beforeHash, (publication.AssetsArgs{}).Kind(), publication.AssetsQueue, fixture.work.ID).Scan(ctx, &task); err != nil {
		t.Fatalf("same position did not admit an exact provider-tag rewrite: %v", err)
	}
	var generation int64
	var replacement uuid.UUID
	var priorKey string
	frozen, err := persistence.DecodePublicationInputs([]byte(task.Frozen))
	if err != nil || frozen.ProviderTags == nil || frozen.ProviderTags.ReleaseKey == "" {
		t.Fatalf("read frozen provider authority: input=%+v err=%v", frozen.ProviderTags, err)
	}
	source := frozen.ProviderTags.MetadataSource
	if changeBinding {
		if !slices.Equal(frozen.ProviderTags.Current.Tags["CATALOGNUMBER"], []string{"LOCAL-1"}) ||
			frozen.ProviderTags.Patch["CATALOGNUMBER"] == nil || len(frozen.ProviderTags.Patch["CATALOGNUMBER"]) != 0 {
			t.Fatalf("missing Local catalog number clear: %+v", frozen.ProviderTags)
		}
		replacement, generation, priorKey = rebindMatchingRecheckRelease(t, ctx, fixture, position)
		if priorKey != frozen.ProviderTags.ReleaseKey {
			t.Fatalf("admitted release key %q differs from original binding %q", frozen.ProviderTags.ReleaseKey, priorKey)
		}
		var liveKey string
		if err := fixture.database.NewRaw(`SELECT r.provider_key FROM provider_local_release b
			JOIN provider_release r ON r.id=b.provider_release_id AND r.provider_id=b.provider_id
			JOIN release_track p ON p.release_id=b.local_release_id
			WHERE p.id=? AND b.provider_release_id=?`, position, replacement).Scan(ctx, &liveKey); err != nil || liveKey == "" || liveKey == priorKey {
			t.Fatalf("live release key %q did not diverge from prior key %q: %v", liveKey, priorKey, err)
		}
		var frozenAfter string
		if err := fixture.database.NewRaw(`SELECT frozen_inputs::text FROM track_publication_attempt WHERE operation_id=?`, task.OperationID).Scan(ctx, &frozenAfter); err != nil || task.Frozen != frozenAfter {
			t.Fatalf("binding change modified frozen publication inputs: %v", err)
		}
	}
	setMatchingRiverJobRunning(t, ctx, fixture.database, task.JobID)
	platform := tools.Platform{GOOS: fixture.platform.Platform.GOOS, GOARCH: fixture.platform.Platform.GOARCH}
	preparer := service.NewPublicationAssetPreparer(fixture.setup, newMatchingHandoffInserter(t, fixture.database),
		service.NewPublicationLyricsResolver(fixture.registry, matchingRecheckNoLyrics{}), fixture.registry, platform, matchingRecheckHashCommands{})
	if err := preparer.PreparePublicationAssets(ctx, task.OperationID, task.JobID, 1); err != nil {
		t.Fatalf("prepare same-position provider-tag rewrite: %v", err)
	}
	var install delivery
	if err := fixture.database.NewRaw(currentDelivery+` AND jsonb_typeof(a.prepared_lyrics)='object'`,
		recheck, position, beforeHash, (publication.TrackArgs{}).Kind(), publication.Queue, fixture.work.ID).Scan(ctx, &install); err != nil {
		t.Fatalf("prepared rewrite did not hand off to installation with CURRENT intact: %v", err)
	}
	if install.JobID == task.JobID || install.OperationID != task.OperationID || install.Generation != task.Generation ||
		install.Predecessor != task.Predecessor || install.Frozen != task.Frozen {
		t.Fatalf("rewrite handoff changed frozen authority or reused the preparation job: operation=%s jobs=%d/%d", task.OperationID, task.JobID, install.JobID)
	}
	data, err := os.ReadFile(outputPath)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != beforeHash {
		t.Fatalf("asset preparation changed CURRENT before installation: %v", err)
	}
	setMatchingRiverJobRunning(t, ctx, fixture.database, install.JobID)
	repository := fixture.setup
	if changeBinding {
		repository = persistence.NewSetupManagerRepository(fixture.database)
		coordinator = publication.NewCoordinator()
	}
	executor := service.NewPublicationExecutor(repository, fixture.registry, platform,
		coordinator, uuid.New(), matchingRecheckHashCommands{})
	var deliveryErr error
	if changeBinding {
		worker := NewPublicationWorker(executor, nil)
		deliveryErr = worker.Work(ctx, &river.Job[publication.TrackArgs]{JobRow: &rivertype.JobRow{ID: install.JobID, Attempt: 1}, Args: publication.TrackArgs{OperationID: task.OperationID}})
	} else {
		deliveryErr = executor.ExecutePublicationDelivery(ctx, task.OperationID, install.JobID, 1)
	}
	if err := deliveryErr; err != nil {
		t.Fatalf("execute same-position provider-tag rewrite: %v", err)
	}
	var settled bool
	if err := fixture.database.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND generation=?
		AND ownership->'identity'->>'sha256'<>?
		AND (metadata_provider_id,metadata_release_id,metadata_track_id)=(?,?,?)
		AND (source_sha256,source_probe_result_id)=(SELECT probe.source_sha256,probe.id
			FROM source_analysis_step step JOIN media_probe_result probe ON probe.id=step.success_probe_result_id
			WHERE step.work_id=? AND step.step='probe'))
		AND EXISTS(SELECT 1 FROM track_source WHERE id=?)
		AND NOT EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)
		AND NOT EXISTS(SELECT 1 FROM track_publication_attempt WHERE operation_id=?)`,
		position, task.Generation, beforeHash, source.ProviderID, source.EditionID, source.ProviderTrackID,
		fixture.work.ID, association, recheck, task.OperationID).Scan(ctx, &settled); err != nil || !settled {
		t.Fatalf("same-position rewrite did not preserve the audio source, probe and Local association: %v, %v", settled, err)
	}
	capture, err := (metadata.Reader{}).Read(ctx, outputPath, metadata.ReadRequest{})
	_, hasCatalogNumber := capture.Tags["CATALOGNUMBER"]
	if err != nil || !slices.Equal(capture.Tags["TITLE"], []string{"Fixture Track"}) ||
		hasCatalogNumber || !slices.Equal(capture.Tags["X-USER"], []string{"keep"}) {
		t.Fatalf("physical same-position tags=%v, %v", capture.Tags, err)
	}
	if changeBinding {
		for key, expected := range frozen.ProviderTags.Patch {
			if !slices.Equal(capture.Tags[key], expected) {
				t.Fatalf("physical frozen tag %s=%q, want %q", key, capture.Tags[key], expected)
			}
		}
		var survives bool
		if err := fixture.database.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM publication_reconciliation_request r
			JOIN publication_reconciliation_dirty_scope d ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id
			WHERE r.position_id=? AND r.requested_generation=? AND r.reconciled_generation<r.requested_generation
			AND d.scope='binding_change' AND d.generation=?)
			AND EXISTS(SELECT 1 FROM provider_local_release b JOIN release_track p ON p.release_id=b.local_release_id
				WHERE p.id=? AND b.provider_release_id=?)
			AND NOT EXISTS(SELECT 1 FROM matching_local_recheck_publication WHERE operation_id=?)
			AND NOT EXISTS(SELECT 1 FROM publication_source_hold WHERE operation_id=?)`,
			position, generation, generation, position, replacement, task.OperationID, task.OperationID).Scan(ctx, &survives); err != nil || !survives {
			t.Fatalf("newer binding-change reconciliation demand was lost: survives=%v err=%v", survives, err)
		}
	}
	return task.Generation
}
