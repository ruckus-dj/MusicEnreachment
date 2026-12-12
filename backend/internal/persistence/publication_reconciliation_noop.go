package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

type PublicationReconciliationAction uint8

const (
	AudioUpgradeRequired PublicationReconciliationAction = iota + 1
	AllNoop
)

// PublicationReconciliationNoop is an ephemeral evaluation capability. It is
// never persisted; acknowledgement repeats the audio-quality decision in its transaction.
type PublicationReconciliationNoop struct {
	guard         PendingPublicationUpdate
	releaseID     uuid.UUID
	endpoint      string
	configuration string
	digest        string
}

type PublicationReconciliationDecision struct {
	Action PublicationReconciliationAction
	Noop   *PublicationReconciliationNoop
}

func (repository *SetupManagerRepository) EvaluatePublicationReconciliationCurrent(ctx context.Context, releaseID uuid.UUID, guard PendingPublicationUpdate, endpoint, configuration string) (PublicationReconciliationDecision, error) {
	var decision PublicationReconciliationDecision
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		decision, err = repository.evaluatePublicationReconciliationCurrentTx(ctx, tx, releaseID, guard, endpoint, configuration)
		return err
	})
	if err != nil {
		return PublicationReconciliationDecision{}, err
	}
	return decision, nil
}

func (repository *SetupManagerRepository) AcknowledgePublicationReconciliationNoop(ctx context.Context, guard PendingPublicationUpdate, witness *PublicationReconciliationNoop) (bool, error) {
	if witness == nil || witness.guard != guard {
		return false, fmt.Errorf("acknowledge publication no-op: invalid witness")
	}
	var acknowledged bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		decision, err := repository.evaluatePublicationReconciliationCurrentTx(ctx, tx, witness.releaseID, guard, witness.endpoint, witness.configuration)
		if err != nil {
			return err
		}
		if decision.Action != AllNoop || decision.Noop == nil || *decision.Noop != *witness {
			return nil
		}
		acknowledged, err = repository.AcknowledgePendingPublicationUpdateWith(ctx, tx, guard)
		return err
	})
	return acknowledged && err == nil, err
}

type reconciliationPosition struct {
	ReleaseID   uuid.UUID  `bun:"release_id,type:uuid"`
	TrackID     uuid.UUID  `bun:"track_id,type:uuid"`
	RecordingID *uuid.UUID `bun:"recording_id,type:uuid,nullzero"`
}

func (repository *SetupManagerRepository) evaluatePublicationReconciliationCurrentTx(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, guard PendingPublicationUpdate, endpoint, configuration string) (PublicationReconciliationDecision, error) {
	if releaseID == uuid.Nil || guard.PositionID == uuid.Nil {
		return PublicationReconciliationDecision{}, fmt.Errorf("evaluate publication reconciliation: position and release are required")
	}
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	var selector reconciliationPosition
	if err := tx.NewRaw(`SELECT release_id,track_id,recording_id FROM release_track WHERE id=?`, guard.PositionID).Scan(ctx, &selector); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if selector.ReleaseID != releaseID || selector.TrackID == uuid.Nil {
		return PublicationReconciliationDecision{}, ErrPublicationAdmissionConflict
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	// No projection data participates in this decision. Close the binding
	// predicates from the local FK side, even when there is no provider row.
	if err := lockPublicationLocalBinding(ctx, tx, "release", releaseID); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	position, err := lockPublicationPosition(ctx, tx, releaseID, guard.PositionID)
	if err != nil || !reflect.DeepEqual(position, selector) {
		return PublicationReconciliationDecision{}, errors.Join(err, ErrPublicationAdmissionConflict)
	}
	if err := lockPublicationLocalBinding(ctx, tx, "track", position.TrackID); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if position.RecordingID != nil {
		if err := lockPublicationLocalBinding(ctx, tx, "recording", *position.RecordingID); err != nil {
			return PublicationReconciliationDecision{}, err
		}
	}
	var activeConfiguration string
	err = tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &activeConfiguration)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return PublicationReconciliationDecision{}, err
	}
	bindings, err := readReconciliationBindingWitness(ctx, tx, position)
	if err != nil {
		return PublicationReconciliationDecision{}, err
	}
	owners, err := readReconciliationLocalOwners(ctx, tx, releaseID, guard.PositionID, selector)
	if err != nil {
		return PublicationReconciliationDecision{}, err
	}
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil || epoch != guard.OutputEpoch {
		return PublicationReconciliationDecision{}, errors.Join(err, ErrPublicationAdmissionConflict)
	}
	var format string
	if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_format' FOR SHARE`).Scan(ctx, &format); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if format != string(publication.AudioFormatSource) && format != string(publication.AudioFormatMKA) && format != string(publication.AudioFormatM4A) {
		return PublicationReconciliationDecision{}, fmt.Errorf("evaluate publication reconciliation: publication format is invalid")
	}
	var current TrackPublication
	if err := tx.NewSelect().Model(&current).Where("position_id=?", guard.PositionID).For("UPDATE").Scan(ctx); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if current.Epoch != epoch || current.QualityPolicyVersion != publication.QualityPolicyVersion {
		return PublicationReconciliationDecision{}, ErrPublicationAdmissionConflict
	}
	var retained bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication_attempt WHERE position_id=?)`, guard.PositionID).Scan(ctx, &retained); err != nil || retained {
		return PublicationReconciliationDecision{}, errors.Join(err, ErrPublicationAdmissionConflict)
	}
	var authority PositionSourceAuthority
	var audioRequired bool
	var audioWitness string
	var audioErr error
	var hasIndependentWork bool
	if err := tx.NewRaw(`SELECT COALESCE(bool_or(scope NOT IN (?,?)),false)
		FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND generation<=?`,
		musicbrainzMetadataReconciliationScope, providerRefreshReconciliationScope,
		guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration).Scan(ctx, &hasIndependentWork); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if !hasIndependentWork {
		// A canonical metadata change alone grants no permission to pick
		// new audio, even if a better source is already in the library.
		audioWitness = musicbrainzMetadataReconciliationScope
	} else if err := tx.NewSelect().Model(&authority).Where("position_id=?", guard.PositionID).For("UPDATE").Scan(ctx); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return PublicationReconciliationDecision{}, err
		}
		audioErr = fmt.Errorf("evaluate publication reconciliation: current source authority is required: %w", err)
	} else {
		if authority.Mode == "automatic" {
			if err := lockPublicationTrackSources(ctx, tx, position.TrackID, false); err != nil {
				return PublicationReconciliationDecision{}, err
			}
			if err := lockPublicationSourceCandidateFacts(ctx, tx, position.TrackID); err != nil {
				return PublicationReconciliationDecision{}, err
			}
		}
		audioRequired, audioWitness, audioErr = publicationReconciliationAudioUpgradeRequired(ctx, tx, position.TrackID, current, authority, publication.AudioPublicationFormat(format))
	}
	action := AllNoop
	if audioRequired {
		action = AudioUpgradeRequired
	}
	if action == AllNoop && audioErr != nil {
		return PublicationReconciliationDecision{}, audioErr
	}
	// The pending generation lock is last, after domain and policy facts. No-op ACK
	// subsequently reuses this exact guard, not a newer requested generation.
	pending, err := lockPendingPublicationUpdate(ctx, tx, guard)
	if err != nil || !pending {
		return PublicationReconciliationDecision{}, errors.Join(err, ErrPublicationAdmissionConflict)
	}
	decision := PublicationReconciliationDecision{Action: action}
	if action == AllNoop {
		encoded, err := json.Marshal([]any{current, authority, format, activeConfiguration, bindings, owners, audioWitness, publication.QualityPolicyVersion})
		if err != nil {
			return PublicationReconciliationDecision{}, err
		}
		digest := sha256.Sum256(encoded)
		decision.Noop = &PublicationReconciliationNoop{guard: guard, releaseID: releaseID, endpoint: endpoint, configuration: configuration, digest: hex.EncodeToString(digest[:])}
	}
	return decision, nil
}

type reconciliationBinding struct {
	Kind          string
	ProviderID    uuid.UUID
	BoundID       uuid.UUID
	Method        string
	PolicyVersion *string
}

func readReconciliationBindingWitness(ctx context.Context, tx bun.Tx, position reconciliationPosition) ([]reconciliationBinding, error) {
	var bindings []reconciliationBinding
	err := tx.NewRaw(`SELECT links.kind,links.provider_id,links.bound_id,links.method,links.policy_version
		FROM (
			SELECT 'release' AS kind,provider_id,provider_release_id AS bound_id,method,policy_version
			FROM provider_local_release WHERE local_release_id=?
			UNION ALL
			SELECT 'track',provider_id,provider_track_id,method,policy_version FROM provider_local_track WHERE local_track_id=?
			UNION ALL
			SELECT 'recording',provider_id,provider_recording_id,method,policy_version FROM provider_local_recording WHERE local_recording_id=?
		) links JOIN provider ON provider.id=links.provider_id AND provider.code='musicbrainz'
		ORDER BY links.kind,links.provider_id,links.bound_id`, position.ReleaseID, position.TrackID, position.RecordingID).Scan(ctx, &bindings)
	return bindings, err
}

type reconciliationOwner struct {
	ID       uuid.UUID       `bun:"id,type:uuid"`
	Metadata json.RawMessage `bun:"metadata,type:jsonb"`
	Revision int64           `bun:"metadata_revision"`
}

func readReconciliationLocalOwners(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, position reconciliationPosition) ([]reconciliationOwner, error) {
	owners := []reconciliationOwner{}
	for _, selected := range []struct {
		table string
		id    uuid.UUID
	}{{"local_release", releaseID}, {"release_track", positionID}, {"local_track", position.TrackID}} {
		var owner reconciliationOwner
		if err := tx.NewRaw(`SELECT id,metadata,metadata_revision FROM `+selected.table+` WHERE id=?`, selected.id).Scan(ctx, &owner); err != nil {
			return nil, err
		}
		owners = append(owners, owner)
	}
	if position.RecordingID != nil {
		var owner reconciliationOwner
		if err := tx.NewRaw(`SELECT id,metadata,metadata_revision FROM local_recording WHERE id=?`, *position.RecordingID).Scan(ctx, &owner); err != nil {
			return nil, err
		}
		owners = append(owners, owner)
	}
	return owners, nil
}
