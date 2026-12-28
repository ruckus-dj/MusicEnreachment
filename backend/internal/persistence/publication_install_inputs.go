package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Use the existing transaction lock namespace. Only changes to the effective
// lyrics policy need to exclude fresh retry permits.
const lyricsRetryPolicyGateKey int32 = 6

func lockLyricsRetryPolicy(ctx context.Context, tx bun.Tx) error {
	if err := advisoryXactLock(ctx, tx, true, toolsCoordinationNamespace, lyricsRetryPolicyGateKey); err != nil {
		return fmt.Errorf("lock lyrics retry policy: %w", err)
	}
	return nil
}

// A permit has no TTL. River cancellation can precede writer return, and
// recovery can retain the receipt for inspection without authority to rename.
const activeLyricsRetryPermitSQL = `SELECT 1 FROM publication_ordinary_install_permit i
	JOIN track_publication_attempt a ON a.operation_id=i.operation_id AND a.position_id=i.position_id
		AND a.epoch=i.epoch AND a.candidate_generation=i.candidate_generation
	JOIN publication_execution_claim c ON c.operation_id=i.operation_id AND c.application_attempt=i.application_attempt
		AND c.epoch=i.epoch AND c.river_job_id=i.river_job_id AND c.river_attempt=i.river_attempt
		AND c.claim_uuid=i.claim_uuid AND c.boot_uuid=i.boot_uuid AND c.delivery_token=i.delivery_token
	WHERE c.state='executing' AND i.recovery_river_job_id IS NULL
		AND a.frozen_inputs->>'automatic_lyrics_retry' IS NOT NULL`

// Capture only authority used for a fresh native mutation. Binding changes
// and unrelated sources create more work; they do not revoke this permit.
// In particular, a pending cover draft is not a new selected cover.
func readInstallInputs(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) (string, error) {
	if input.AutomaticLyricsRetry != nil || input.checkProviderLyrics() {
		ok, err := validateAutomaticLyricsRetryCurrentAuthority(ctx, tx, attempt, input)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", ErrPublicationAdmissionConflict
		}
	}
	audio := input.Audio
	cover := input.ManualCover != nil || audio != nil && input.AudioUpgrade == nil
	lyrics := input.checkProviderLyrics() || input.InitialLyrics != nil || input.ManualLyrics != nil || input.AutomaticLyricsRetry != nil || input.SourceRepublish != nil
	var witness string
	var release uuid.UUID
	err := tx.NewRaw(`SELECT p.release_id,jsonb_build_array(
		p.release_id,p.track_id,
		CASE WHEN ? THEN p.metadata_revision END,
		CASE WHEN ? THEN (SELECT selected_generation FROM release_publication_cover WHERE release_id=p.release_id) END,
		CASE WHEN ? THEN (SELECT setting_value FROM app_setting WHERE setting_name='publication_format') END,
		CASE WHEN ? THEN (
			SELECT jsonb_build_array(h.hold_uuid,r.status,r.configured_path,r.inventory_path,
				l.relative_path,l.size_bytes,l.mtime,l.media_variant_id,
				w.current_location_id,w.invalidated_at,i.media_variant_id,s.state,s.success_probe_result_id,
				a.id,a.selected,a.compatible,a.decision_method)
			FROM publication_source_hold h
			JOIN source_root r ON r.id=h.source_root_id
			JOIN source_location l ON l.id=h.source_location_id
			JOIN source_analysis_work w ON w.id=h.work_id
			JOIN source_work_variant_identity i ON i.work_id=w.id
			JOIN source_analysis_step s ON s.work_id=w.id AND s.step='probe'
			JOIN track_source a ON a.track_id=p.track_id AND a.media_variant_id=i.media_variant_id
				AND (CASE WHEN h.receipt_track_source_id IS NULL THEN a.selected ELSE a.id=h.receipt_track_source_id END)
			WHERE h.operation_id=?
		) END
	)::text FROM release_track p WHERE p.id=?`,
		lyrics, cover, audio != nil, audio != nil, attempt.OperationID, attempt.PositionID).Scan(ctx, &release, &witness)
	if err != nil {
		return "", fmt.Errorf("read publication installation inputs: %w", err)
	}
	if source := input.metadataSource(); source != (PublicationMetadataSource{}) || input.SourceRepublish != nil ||
		attempt.CurrentFirstScope != nil || audio != nil && audio.MatchingRecheckID != nil {
		if err := source.checkSelection(ctx, tx, release, attempt.PositionID); err != nil {
			return "", err
		}
	}
	return witness, nil
}

// Read again after the permit and endpoint writes. At READ COMMITTED this
// includes changes committed while those writes waited. Never perform this
// freshness check during inspection or settlement of a prior native mutation.
func checkInstallInputs(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs, expected string) error {
	if expected == "" {
		return nil
	}
	if input.AutomaticLyricsRetry != nil {
		// Read both authorities in a fresh snapshot after acquiring the locks.
		// Once this transaction commits, the ordinary permit protects the rename.
		if err := lockLyricsRetryPolicy(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR SHARE`, attempt.PositionID); err != nil {
			return fmt.Errorf("lock lyrics retry position: %w", err)
		}
	}
	actual, err := readInstallInputs(ctx, tx, attempt, input)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("publication installation inputs changed: %w", ErrPublicationAdmissionConflict)
	}
	return nil
}
