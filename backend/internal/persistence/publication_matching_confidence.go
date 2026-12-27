package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PublicationMatchingScorer calculates one pair without acquiring external
// evidence or writing state. Admission owns the data and the frozen score.
type PublicationMatchingScorer func(IncomingGroupingCapture, PublicationProviderTagContext) (*float64, error)

// PublicationLayoutMatchingScorer evaluates one exact Local capture against a
// single selected provider position. The bool reports an available score.
type PublicationLayoutMatchingScorer func(IncomingGroupingCapture, PublicationProviderTagContext) (*float64, bool, error)

func (repository *SetupManagerRepository) SetPublicationMatchingScorer(scorer PublicationMatchingScorer) {
	repository.publicationScorer = scorer
}

func (repository *SetupManagerRepository) calculatePublicationMatchingConfidence(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, input PublicationInputs) (*float64, error) {
	if repository.publicationScorer == nil {
		return nil, nil
	}
	capture, err := publicationMatchingCapture(ctx, tx, positionID, input)
	if err != nil || capture == nil {
		return nil, err
	}
	provider, err := publicationMatchingProvider(ctx, tx, releaseID, positionID)
	if err != nil || provider == nil {
		return nil, err
	}
	score, err := repository.publicationScorer(*capture, *provider)
	if err != nil {
		return nil, err
	}
	if score != nil && (math.IsNaN(*score) || *score < 0 || *score > 1) {
		return nil, fmt.Errorf("invalid calculated publication matching confidence")
	}
	return score, nil
}

func publicationMatchingCapture(ctx context.Context, tx bun.Tx, positionID uuid.UUID, input PublicationInputs) (*IncomingGroupingCapture, error) {
	if audio := input.Audio; audio != nil {
		if audio.AnalysedMetadata == nil {
			return nil, nil
		}
		captures, err := loadIncomingGroupingCapturesForLocations(ctx, tx, []uuid.UUID{audio.LocationID})
		if err != nil || len(captures) != 1 {
			return nil, err
		}
		capture := &captures[0]
		if !capture.Ready || capture.CaptureAnalysisID == nil || *capture.CaptureAnalysisID != audio.AnalysedMetadata.MetadataResultID ||
			capture.MediaVariantID == nil || *capture.MediaVariantID != audio.MediaVariantID || capture.WorkID != audio.WorkID {
			return nil, nil
		}
		return capture, loadMatchingIdentification(ctx, tx, captures, true)
	}
	if input.Rewrite == nil {
		return nil, nil
	}
	return publicationRewriteCapture(ctx, tx, positionID, input.Rewrite.CurrentGeneration, true)
}

func publicationRewriteCapture(ctx context.Context, tx bun.Tx, positionID, generation uuid.UUID, lock bool) (*IncomingGroupingCapture, error) {
	// A rewrite scores the original recording. Neither the selected path nor
	// CURRENT's rewritten tags identify the generation's source.
	var capture IncomingGroupingCapture
	err := tx.NewRaw(`SELECT v.source_sha256 AS variant_id, v.source_sha256 AS media_variant_id, v.size_bytes, p.source_filename AS relative_path,
		m.id AS capture_analysis_id, m.observed_tags AS tags, m.tag_encoding,
		m.winning_result_id AS metadata_winner, m.observed_at AS metadata_observed_at,
		m.provenance AS metadata_provenance, probe.ffprobe_json AS probe_result,
		probe.id AS probe_winner, probe.ffprobe_version AS probe_version,
		probe.analysis_policy_version AS probe_policy, probe.inspected_at AS probe_inspected_at,
		f.id AS fingerprint_result_id, f.fingerprint, f.reported_duration AS fingerprint_duration,
		f.winning_result_id AS fingerprint_winner, f.fpcalc_version AS fingerprint_version,
		f.algorithm_namespace AS fingerprint_algorithm_namespace, f.algorithm_id AS fingerprint_algorithm_id,
		f.parser_contract_version AS fingerprint_parser_version,
		true AS ready
		FROM track_publication p
		JOIN media_variant v ON v.source_sha256=p.source_sha256
		JOIN media_probe_result probe ON probe.id=p.source_probe_result_id
		JOIN media_metadata_result m ON m.source_sha256=v.source_sha256
		LEFT JOIN media_fingerprint_result f ON f.source_sha256=v.source_sha256
		WHERE p.position_id=? AND p.generation=? AND probe.ffprobe_json IS NOT NULL`,
		positionID, generation).Scan(ctx, &capture)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read original publication analysis for matching: %w", err)
	}
	captures := []IncomingGroupingCapture{capture}
	return &captures[0], loadMatchingIdentification(ctx, tx, captures, lock)
}

func publicationMatchingProvider(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID) (*PublicationProviderTagContext, error) {
	var source ProviderSource
	err := tx.NewRaw(`SELECT source.id,source.endpoint,source.configuration_identity
		FROM provider_source source
		JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
		JOIN app_setting config ON config.setting_name='musicbrainz_config_identity'
			AND config.setting_value=source.configuration_identity
		ORDER BY source.id LIMIT 1`).Scan(ctx, &source)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read provider scope for publication matching: %w", err)
	}
	if err == nil {
		var provider *PublicationProviderTagContext
		var pending bool
		err := readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, positionID, source.Endpoint, source.ConfigurationIdentity, &provider, &pending)
		if err != nil && !errors.Is(err, ErrPublicationAdmissionConflict) {
			return nil, fmt.Errorf("read provider facts for publication matching: %w", err)
		}
		if provider != nil || pending {
			return provider, nil
		}
	}

	var binding struct {
		ProviderReleaseID uuid.UUID `bun:"provider_release_id"`
		ProviderTrackID   uuid.UUID `bun:"provider_track_id"`
	}
	err = tx.NewRaw(`SELECT bound_release.provider_release_id,bound_track.provider_track_id
		FROM release_track position
		JOIN provider_local_release bound_release ON bound_release.local_release_id=position.release_id AND bound_release.provider_id=?
		JOIN provider_local_track bound_track ON bound_track.local_track_id=position.track_id AND bound_track.provider_id=bound_release.provider_id
		JOIN provider_release_track track ON track.id=bound_track.provider_track_id AND track.release_id=bound_release.provider_release_id AND track.present
		WHERE position.id=? AND position.release_id=?`, localProviderID, positionID, releaseID).Scan(ctx, &binding)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read Local position for publication matching: %w", err)
	}
	snapshot, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, []uuid.UUID{binding.ProviderReleaseID})
	if err != nil {
		return nil, err
	}
	for _, release := range snapshot.Releases {
		for _, track := range release.Tracks {
			if track.ID == binding.ProviderTrackID {
				return &PublicationProviderTagContext{Release: release, Position: track}, nil
			}
		}
	}
	return nil, nil
}
