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
	BindingCheckedWithoutAutomaticAction
)

// PublicationReconciliationNoop is an ephemeral evaluation capability. It is
// never persisted; acknowledgement repeats the observed decision in its transaction.
type PublicationReconciliationNoop struct {
	guard             PendingPublicationUpdate
	releaseID         uuid.UUID
	currentGeneration uuid.UUID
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
	var acknowledged bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		decision, err := evaluatePublicationReconciliationCurrentTx(ctx, tx, witness.releaseID, guard, true)
		if err != nil {
			return err
		}
		if decision.Noop == nil || *decision.Noop != *witness {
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

// Planning validates the pending generation inside a read-only snapshot before
// calling this evaluator. Acknowledgement instead locks and revalidates it last.
func evaluatePublicationReconciliationCurrentTx(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, guard PendingPublicationUpdate, lockInputs bool) (PublicationReconciliationDecision, error) {
	if releaseID == uuid.Nil || guard.PositionID == uuid.Nil {
		return PublicationReconciliationDecision{}, fmt.Errorf("evaluate publication reconciliation: position and release are required")
	}
	if lockInputs {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return PublicationReconciliationDecision{}, err
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return PublicationReconciliationDecision{}, err
		}
	}
	var selector reconciliationPosition
	if err := tx.NewRaw(`SELECT release_id,track_id,recording_id FROM release_track WHERE id=?`, guard.PositionID).Scan(ctx, &selector); err != nil {
		return PublicationReconciliationDecision{}, err
	}
	if selector.ReleaseID != releaseID || selector.TrackID == uuid.Nil {
		return PublicationReconciliationDecision{}, ErrPublicationAdmissionConflict
	}
	if lockInputs {
		if err := lockPublicationReconciliationOwners(ctx, tx, guard.PositionID, selector); err != nil {
			return PublicationReconciliationDecision{}, err
		}
	}
	var activeConfiguration string
	err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &activeConfiguration)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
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
		if lockInputs {
			err = errors.Join(err, ErrPublicationAdmissionConflict)
		}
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
		if lockInputs {
			formatQuery += ` FOR SHARE`
		}
		if err := tx.NewRaw(formatQuery).Scan(ctx, &format); err != nil {
			return PublicationReconciliationDecision{}, err
		}
		if format != string(publication.AudioFormatSource) && format != string(publication.AudioFormatMKA) && format != string(publication.AudioFormatM4A) {
			return PublicationReconciliationDecision{}, errInvalidPublicationReconciliationFormat
		}
	}
	var current TrackPublication
	currentQuery := tx.NewSelect().Model(&current).Where("position_id=?", guard.PositionID)
	if lockInputs {
		currentQuery.For("UPDATE")
	}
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
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication_attempt WHERE position_id=?)`, guard.PositionID).Scan(ctx, &retained); err != nil {
		if lockInputs {
			err = errors.Join(err, ErrPublicationAdmissionConflict)
		}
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
			ctx, tx, guard, releaseID, current.Generation, BindingCheckedWithoutAutomaticAction, lockInputs,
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
		if lockInputs {
			authorityQuery.For("UPDATE")
		}
		if err := authorityQuery.Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = fmt.Errorf("evaluate publication reconciliation: current source authority is required: %w", err)
			}
			return PublicationReconciliationDecision{}, err
		}
		if lockInputs && authority.Mode == "automatic" {
			if err := lockPublicationTrackSources(ctx, tx, selector.TrackID, false); err != nil {
				return PublicationReconciliationDecision{}, err
			}
			if err := lockPublicationSourceCandidateFacts(ctx, tx, selector.TrackID); err != nil {
				return PublicationReconciliationDecision{}, err
			}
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
		ctx, tx, guard, releaseID, current.Generation, action, lockInputs,
		current, authority, format, activeConfiguration, bindings, owners, audioWitness, publication.QualityPolicyVersion, bindingFacts,
	)
}

func publicationReconciliationNoopDecision(
	ctx context.Context,
	tx bun.Tx,
	guard PendingPublicationUpdate,
	releaseID, currentGeneration uuid.UUID,
	action PublicationReconciliationAction,
	lockInputs bool,
	facts ...any,
) (PublicationReconciliationDecision, error) {
	// The pending generation lock is last, after domain and policy facts. No-op ACK
	// subsequently reuses this exact guard, not a newer requested generation.
	if lockInputs {
		pending, err := lockPendingPublicationUpdate(ctx, tx, guard)
		if err != nil || !pending {
			return PublicationReconciliationDecision{}, errors.Join(err, ErrPublicationAdmissionConflict)
		}
	}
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
			guard: guard, releaseID: releaseID, currentGeneration: currentGeneration, action: action,
			digest: hex.EncodeToString(digest[:]),
		},
	}, nil
}

func lockPublicationReconciliationOwners(ctx context.Context, tx bun.Tx, positionID uuid.UUID, selector reconciliationPosition) error {
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
		return err
	}
	// No projection data participates in this decision. Close the binding
	// predicates from the local FK side, even when there is no provider row.
	if err := lockPublicationLocalBinding(ctx, tx, "release", selector.ReleaseID); err != nil {
		return err
	}
	position, err := lockPublicationPosition(ctx, tx, selector.ReleaseID, positionID)
	if err != nil || !reflect.DeepEqual(position, selector) {
		return errors.Join(err, ErrPublicationAdmissionConflict)
	}
	if err := lockPublicationLocalBinding(ctx, tx, "track", position.TrackID); err != nil {
		return err
	}
	if position.RecordingID != nil {
		return lockPublicationLocalBinding(ctx, tx, "recording", *position.RecordingID)
	}
	return nil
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
		) links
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
