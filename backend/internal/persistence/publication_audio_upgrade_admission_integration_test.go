//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestAudioUpgradeAdmissionDoesNotLockCatalogEvidencePostgreSQL(t *testing.T) {
	for _, mode := range []string{"automatic", "manual receipt"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			db := testpostgres.OpenMigratedWithRiver(t)
			base := newFirstAdmissionFixture(t, ctx, db)
			f := seedSourceRepublishAdmissionFixture(t, base, mode)
			input, err := DecodePublicationInputs(f.request.FrozenInputs)
			if err != nil {
				t.Fatal(err)
			}
			current := input.SourceRepublish.Current
			association := input.SourceRepublish.Association.ID
			root := t.TempDir()
			write := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			write(`INSERT INTO app_setting(setting_name,setting_value) VALUES
				('publication_format','mka'),('active_ffmpeg_installation_id',?),('output_directory',?)
				ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, input.Tools[0].InstallationID.String(), root)
			write(`UPDATE media_probe_result SET ffprobe_json=jsonb_set(ffprobe_json,'{streams,0,channel_layout}','"stereo"') WHERE id=?`, input.Audio.ProbeResultID)
			input.Audio.AudioFacts.ChannelLayout = "stereo"
			current.AudioFacts = PersistedAudioFacts{Lossless: boolPointer(false), Codec: "mp3", Channels: new(2),
				ChannelLayout: "stereo", Container: publication.AudioContainerMKA, SupportedSourceContainer: true}
			write(`UPDATE track_publication SET actual_audio=?::jsonb WHERE position_id=?`,
				string(mustPublicationJSON(PublicationCurrentAudio{Version: 1, Facts: current.AudioFacts})), f.position)
			input.Version = PublicationAudioUpgradeInputsVersion
			input.SourceRepublish = nil
			input.AudioUpgrade = &PublicationAudioUpgradeInput{SourceAuthorityRevision: f.authority.Revision, Current: current}
			request := f.request
			request.NamespaceManifest = []PublicationNamespaceNode{
				{NodeKind: "dir", RelativePath: path.Dir(current.RelativePath), CanonicalKey: path.Dir(current.RelativePath), DirectoryScope: request.ExpectedReleaseID.String()},
				{NodeKind: "file", RelativePath: current.RelativePath, CanonicalKey: current.RelativePath},
			}
			var receipt MatchingReceiptPublicationSource
			var claim uuid.UUID
			if mode == "automatic" {
				f.authority.Mode = "automatic"
				write(`UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, f.position)
			} else {
				f.authority.MediaVariantID = domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
				write(`UPDATE position_source_authority SET media_variant_id=? WHERE position_id=?`, f.authority.MediaVariantID, f.position)
				write(`UPDATE track_source SET selected=false WHERE id=?`, association)
				group := uuid.New()
				receipt = MatchingReceiptPublicationSource{Kind: MatchingReceiptKindLocal, RequestID: uuid.New(), TrackSourceID: association}
				write(`INSERT INTO incoming_group(id,manual,revision) VALUES (?,true,'receipt-audio-upgrade')`, group)
				write(`INSERT INTO local_matching_receipt(request_id,group_id,intent_hash,preview_digest,response) VALUES (?,?,?,?,?::jsonb)`,
					receipt.RequestID, group, strings.Repeat("a", 64), strings.Repeat("b", 64), string(mustPublicationJSON(map[string]any{
						"local_release_id": request.ExpectedReleaseID,
						"confirmed_sources": []MatchingConfirmedSource{{FileMemberID: base.variantID,
							PositionID: f.position, TrackSourceID: association, MediaVariantID: base.variantID}},
					})))
				if err := db.NewRaw(`SELECT id FROM publication_namespace_claim WHERE epoch=? AND owner_position_id=? AND relative_path=?`,
					request.ExpectedEpoch, f.position, current.RelativePath).Scan(ctx, &claim); err != nil {
					t.Fatal(err)
				}
				input.AudioUpgrade.ReceiptTrackSourceID = &association
			}
			input.SourceAuthorityMode = f.authority.Mode
			request.FrozenInputs = mustPublicationJSON(input)
			phantomVariant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
			write(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,100,now(),'SHA-256')`, phantomVariant)
			requestDemand := func(ctx context.Context) error {
				return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='300ms'`); err != nil {
						return err
					}
					return base.repo.RequestPublicationReconciliationWith(ctx, tx, request.ExpectedEpoch, []uuid.UUID{f.position}, []string{"source_selection"})
				})
			}
			inserter := &pausedFirstInserter{beforeReturn: func(ctx context.Context) error {
				// This variant is not yet a quality candidate. The catalog writer
				// must be able to link it while admission owns its namespace.
				err := publicationGuardWriteWithTimeout(ctx, db, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
					VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), f.track, phantomVariant)
				if err != nil {
					return fmt.Errorf("insert association during audio upgrade admission: %w", err)
				}
				if err := publicationGuardWriteWithTimeout(ctx, db, `UPDATE media_probe_result SET observed_tags='{"comment":["during admission"]}' WHERE id=?`, input.Audio.ProbeResultID); err != nil {
					return fmt.Errorf("update probe result during audio upgrade admission: %w", err)
				}
				return requestDemand(ctx)
			}}
			var operation uuid.UUID
			var observedGeneration int64
			if mode == "automatic" {
				if err := requestDemand(ctx); err != nil {
					t.Fatal(err)
				}
				pending, pendingErr := base.repo.ReadPendingPublicationUpdate(ctx, request.ExpectedEpoch, f.position)
				if pendingErr != nil || pending == nil {
					t.Fatalf("read pending update: %+v, %v", pending, pendingErr)
				}
				observedGeneration = pending.ObservedGeneration
				stale := *pending
				stale.ObservedGeneration++
				if _, err := base.repo.AdmitAutomaticAudioUpgradeFromReconciliation(ctx, request, stale, inserter); !errors.Is(err, ErrPublicationAdmissionConflict) {
					t.Fatalf("automatic admission accepted an unobserved request generation: %v", err)
				}
				operation, err = base.repo.AdmitAutomaticAudioUpgradeFromReconciliation(ctx, request, *pending, inserter)
			} else {
				admission := MatchingReceiptAudioUpgradeAdmission{PublicationAdmission: request, Receipt: receipt,
					ExpectedAuthority: f.authority, CurrentClaimID: uuid.New(), OutputRoot: root}
				if _, err := base.repo.AdmitMatchingReceiptAudioUpgrade(ctx, admission, inserter); !errors.Is(err, ErrPublicationAdmissionConflict) {
					t.Fatalf("receipt admission accepted another CURRENT claim: %v", err)
				}
				admission.CurrentClaimID = claim
				operation, err = base.repo.AdmitMatchingReceiptAudioUpgrade(ctx, admission, inserter)
			}
			if err != nil || operation == uuid.Nil {
				t.Fatalf("admit audio upgrade: operation=%s error=%v", operation, err)
			}
			var selected, held bool
			if err := db.NewRaw(`SELECT selected, EXISTS (
				SELECT 1 FROM publication_source_hold WHERE operation_id=? AND media_variant_id=?
					AND receipt_track_source_id IS NOT DISTINCT FROM ?::uuid)
				FROM track_source WHERE id=?`, operation, base.variantID, input.AudioUpgrade.ReceiptTrackSourceID, association).
				Scan(ctx, &selected, &held); err != nil || !held || selected != (mode == "automatic") {
				t.Fatalf("source selection=%v, exact hold=%v, error=%v", selected, held, err)
			}
			var pending int64
			if err := db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
				WHERE output_epoch=? AND position_id=? AND requested_generation>reconciled_generation`,
				request.ExpectedEpoch, f.position).Scan(ctx, &pending); err != nil || pending != observedGeneration+1 {
				t.Fatalf("demand recorded during upgrade was lost: pending=%d, observed=%d, error=%v", pending, observedGeneration, err)
			}
		})
	}
}
