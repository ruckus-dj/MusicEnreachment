package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

type PublicationReconciliationAction uint8

const (
	AudioUpgradeRequired PublicationReconciliationAction = iota + 1
	AllNoop
	BindingCheckedWithoutAutomaticAction
)

// PublicationReconciliationNoop is an ephemeral evaluation capability. It is
// never persisted. Only the exact request and CURRENT may be acknowledged.
type PublicationReconciliationNoop struct {
	guard             PendingPublicationUpdate
	releaseID         uuid.UUID
	currentGeneration uuid.UUID
	ownerRevision     int64
	action            PublicationReconciliationAction
	digest            string
}

type PublicationReconciliationDecision struct {
	Action PublicationReconciliationAction
	Noop   *PublicationReconciliationNoop
}

var errInvalidPublicationReconciliationFormat = errors.New("evaluate publication reconciliation: publication format is invalid")

func (repository *SetupManagerRepository) AcknowledgePublicationReconciliationNoop(ctx context.Context, guard PendingPublicationUpdate, witness *PublicationReconciliationNoop) (bool, error) {
	if witness == nil || witness.guard != guard {
		return false, fmt.Errorf("acknowledge publication no-op: invalid witness")
	}
	// Manual changes need not schedule automatic work. Check their digest
	// without holding any input through the acknowledgement transaction.
	var decision PublicationReconciliationDecision
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		decision, err = evaluatePublicationReconciliationCurrentTx(ctx, tx, witness.releaseID, guard)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrPublicationAdmissionConflict) {
		return false, nil
	}
	if err != nil || decision.Noop == nil || *decision.Noop != *witness {
		return false, err
	}
	return repository.acknowledgeObservedPublication(ctx, guard, witness.releaseID, witness.currentGeneration, witness.ownerRevision)
}

type reconciliationPosition struct {
	Edition     metadataEdition `bun:"-"`
	ReleaseID   uuid.UUID       `bun:"release_id,type:uuid"`
	TrackID     uuid.UUID       `bun:"track_id,type:uuid"`
	RecordingID *uuid.UUID      `bun:"recording_id,type:uuid,nullzero"`
}

func evaluatePublicationReconciliationCurrentTx(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, guard PendingPublicationUpdate) (PublicationReconciliationDecision, error) {
	if releaseID == uuid.Nil || guard.PositionID == uuid.Nil {
		return PublicationReconciliationDecision{}, fmt.Errorf("evaluate publication reconciliation: position and release are required")
	}
	var selector reconciliationPosition
	if err := tx.NewRaw(`SELECT release_id,track_id,recording_id FROM release_track WHERE id=?`, guard.PositionID).Scan(ctx, &selector); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if selector.ReleaseID != releaseID || selector.TrackID == uuid.Nil {
		return PublicationReconciliationDecision{}, ErrPublicationAdmissionConflict
	}
	var activeConfiguration string
	err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &activeConfiguration)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return PublicationReconciliationDecision{}, err
	}
	selector.Edition, err = readMetadataEdition(ctx, tx, releaseID, guard.PositionID)
	if err != nil {
		return PublicationReconciliationDecision{}, err
	}
	bindings, err := readReconciliationBindingWitness(ctx, tx, selector)
	if err != nil {
		return PublicationReconciliationDecision{}, err
	}
	owners, err := readReconciliationLocalOwners(ctx, tx, releaseID, guard.PositionID, selector)
	if err != nil {
		return PublicationReconciliationDecision{}, err
	}
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if epoch != guard.OutputEpoch {
		return PublicationReconciliationDecision{}, ErrPublicationAdmissionConflict
	}
	var hasAudioWork, hasBindingChange bool
	if err := tx.NewRaw(`SELECT COALESCE(bool_or(scope IN `+publicationAudioReconciliationScopes+`),false),
		COALESCE(bool_or(scope=?),false)
		FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND generation<=?`,
		publicationBindingChangeScope, guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration).
		Scan(ctx, &hasAudioWork, &hasBindingChange); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	bindingCheckOnly := hasBindingChange && !hasAudioWork
	var format string
	if !bindingCheckOnly {
		formatQuery := `SELECT setting_value FROM app_setting WHERE setting_name='publication_format'`
		if err := tx.NewRaw(formatQuery).Scan(ctx, &format); err != nil {
			return PublicationReconciliationDecision{}, err
		}
		if format != string(publication.AudioFormatSource) && format != string(publication.AudioFormatMKA) && format != string(publication.AudioFormatM4A) {
			return PublicationReconciliationDecision{}, errInvalidPublicationReconciliationFormat
		}
	}
	var current TrackPublication
	currentQuery := tx.NewSelect().Model(&current).Where("position_id=?", guard.PositionID)
	if err := currentQuery.Scan(ctx); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if current.Epoch != epoch {
		return PublicationReconciliationDecision{}, ErrPublicationAdmissionConflict
	}
	if !bindingCheckOnly && current.QualityPolicyVersion != publication.QualityPolicyVersion {
		return PublicationReconciliationDecision{}, ErrPublicationAdmissionConflict
	}
	var retained bool
	var revision int64
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication_attempt WHERE position_id=?),
		COALESCE((SELECT revision FROM publication_owner_revision WHERE position_id=?),0)`, guard.PositionID, guard.PositionID).Scan(ctx, &retained, &revision); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if retained {
		return PublicationReconciliationDecision{}, ErrPublicationAdmissionConflict
	}
	var bindingFacts *publicationBindingChangeFacts
	if hasBindingChange {
		bindingFacts, err = readPublicationBindingChangeFacts(ctx, tx, guard.PositionID, selector)
		if err != nil {
			return PublicationReconciliationDecision{}, fmt.Errorf("observe publication binding change: %w", err)
		}
	}
	if bindingCheckOnly {
		return publicationReconciliationNoopDecision(
			guard, releaseID, current.Generation, revision, BindingCheckedWithoutAutomaticAction,
			selector, bindings, owners, bindingFacts,
		)
	}
	var authority PositionSourceAuthority
	var audioRequired bool
	// Provider-only work cannot authorize picking audio, even when there is
	// already a better source in the library.
	audioWitness := musicbrainzMetadataReconciliationScope
	if hasAudioWork {
		authorityQuery := tx.NewSelect().Model(&authority).Where("position_id=?", guard.PositionID)
		if err := authorityQuery.Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = fmt.Errorf("evaluate publication reconciliation: current source authority is required: %w", err)
			}
			return PublicationReconciliationDecision{}, err
		}
		audioRequired, audioWitness, err = publicationReconciliationAudioUpgradeRequired(
			ctx, tx, selector.TrackID, current, authority, publication.AudioPublicationFormat(format),
		)
		if !audioRequired && err != nil {
			return PublicationReconciliationDecision{}, err
		}
	}
	action := AllNoop
	if audioRequired {
		action = AudioUpgradeRequired
	}
	return publicationReconciliationNoopDecision(
		guard, releaseID, current.Generation, revision, action,
		current, authority, format, activeConfiguration, selector.Edition, bindings, owners, audioWitness, publication.QualityPolicyVersion, bindingFacts,
	)
}

func publicationReconciliationNoopDecision(
	guard PendingPublicationUpdate,
	releaseID, currentGeneration uuid.UUID,
	revision int64,
	action PublicationReconciliationAction,
	facts ...any,
) (PublicationReconciliationDecision, error) {
	if action == AudioUpgradeRequired {
		return PublicationReconciliationDecision{Action: action}, nil
	}
	encoded, err := json.Marshal(facts)
	if err != nil {
		return PublicationReconciliationDecision{}, err
	}
	digest := sha256.Sum256(encoded)
	return PublicationReconciliationDecision{
		Action: action,
		Noop: &PublicationReconciliationNoop{
			guard: guard, releaseID: releaseID, currentGeneration: currentGeneration, ownerRevision: revision, action: action,
			digest: hex.EncodeToString(digest[:]),
		},
	}, nil
}

type reconciliationBinding struct {
	Kind           string
	ProviderID     uuid.UUID
	BoundID        uuid.UUID
	Method         string
	DecisionOrigin *string
}

func readReconciliationBindingWitness(ctx context.Context, tx bun.Tx, position reconciliationPosition) ([]reconciliationBinding, error) {
	var bindings []reconciliationBinding
	err := tx.NewRaw(`SELECT links.kind,links.provider_id,links.bound_id,links.method,links.decision_origin
		FROM (
			SELECT 'release' AS kind,provider_id,provider_release_id AS bound_id,method,decision_origin
			FROM provider_local_release WHERE local_release_id=? AND provider_release_id=?
			UNION ALL
			SELECT 'track',provider_id,provider_track_id,method,decision_origin FROM provider_local_track WHERE local_track_id=? AND provider_track_id=?
			UNION ALL
			SELECT 'recording',provider_id,provider_recording_id,method,decision_origin FROM provider_local_recording WHERE local_recording_id=?
		) links
		ORDER BY links.kind,links.provider_id,links.bound_id`, position.ReleaseID, position.Edition.ProviderReleaseID,
		position.TrackID, position.Edition.ProviderTrackID, position.RecordingID).Scan(ctx, &bindings)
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
