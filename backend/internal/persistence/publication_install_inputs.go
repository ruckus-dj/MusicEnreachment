package persistence

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

// Capture only authority used for a fresh native mutation. Binding changes
// and unrelated sources create more work; they do not revoke this permit.
// In particular, a pending cover draft is not a new selected cover.
func readInstallInputs(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs) (string, error) {
	if input.checkProviderLyrics() {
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
	err := tx.NewRaw(`SELECT jsonb_build_array(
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
		lyrics, cover, audio != nil, audio != nil, attempt.OperationID, attempt.PositionID).Scan(ctx, &witness)
	if err != nil {
		return "", fmt.Errorf("read publication installation inputs: %w", err)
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
	actual, err := readInstallInputs(ctx, tx, attempt, input)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("publication installation inputs changed: %w", ErrPublicationAdmissionConflict)
	}
	return nil
}
