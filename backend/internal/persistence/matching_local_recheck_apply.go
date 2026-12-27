package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// MatchingLocalRecheckPublicationCandidate is one incumbent library position of
// a waiting Local recheck that currently has a published CURRENT output. It is
// read-only preflight evidence for the bounded same-position republication
// preparation; it is never admission authority.
type MatchingLocalRecheckPublicationCandidate struct {
	PositionID   uuid.UUID
	ReleaseID    uuid.UUID
	Generation   uuid.UUID
	RelativePath string
}

// MatchingLocalRecheckPublicationPreflight contains same-position candidates
// and the output state observed in the same read-only snapshot.
type MatchingLocalRecheckPublicationPreflight struct {
	Candidates  []MatchingLocalRecheckPublicationCandidate
	Observation MatchingRecheckObservation
}

// ReadMatchingLocalRecheckPublicationCandidates enumerates the same-position
// CURRENT publications and observes reconciliation generations for the full
// incumbent and potential destination scope. The winning transaction
// re-derives the authoritative coverage and rejects stale observations.
func (repository *IncomingMatchCandidateRepository) ReadMatchingLocalRecheckPublicationCandidates(
	ctx context.Context, expected MatchingLocalRecheckTarget, decision MatchingLayoutDecision, providerSourceID uuid.UUID,
) (MatchingLocalRecheckPublicationPreflight, error) {
	if repository == nil || repository.db == nil {
		return MatchingLocalRecheckPublicationPreflight{}, errors.New("read Local recheck publication candidates: repository is unavailable")
	}
	if expected.ID == uuid.Nil || decision.ProviderReleaseID == nil || providerSourceID == uuid.Nil {
		return MatchingLocalRecheckPublicationPreflight{}, ErrIncomingMatchConflict
	}
	preflight := MatchingLocalRecheckPublicationPreflight{Candidates: make([]MatchingLocalRecheckPublicationCandidate, 0)}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var stored struct {
			State    string          `bun:"state"`
			Next     time.Time       `bun:"next_recheck_at"`
			Snapshot json.RawMessage `bun:"incumbent_snapshot"`
		}
		err := tx.NewRaw(`SELECT state,next_recheck_at,incumbent_snapshot
			FROM matching_local_recheck WHERE id=?`, expected.ID).Scan(ctx, &stored)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		if err != nil {
			return fmt.Errorf("read Local recheck publication candidates: read obligation: %w", err)
		}
		if stored.State != "waiting" || !stored.Next.Equal(expected.Next) {
			return ErrIncomingMatchConflict
		}
		var incumbent matchingLocalRecheckSnapshot
		if err := json.Unmarshal(stored.Snapshot, &incumbent); err != nil || incumbent.Version != 1 ||
			incumbent.ProviderReleaseID == uuid.Nil || incumbent.LocalReleaseID == uuid.Nil || len(incumbent.Sources) == 0 {
			return errors.New("read Local recheck publication candidates: incumbent is invalid")
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
			return fmt.Errorf("read Local recheck publication candidates: read output epoch: %w", err)
		}
		if epoch == uuid.Nil {
			return ErrIncomingMatchConflict
		}
		observation, err := readMatchingRecheckObservationTx(ctx, tx, incumbent, *decision.ProviderReleaseID, epoch)
		if err != nil {
			return err
		}
		preflight.Observation = observation
		seen := make(map[uuid.UUID]bool, len(incumbent.Sources))
		tracks := make(map[domain.MediaVariantID]uuid.UUID, len(decision.Assignments))
		for _, assignment := range decision.Assignments {
			tracks[assignment.FileMemberID] = assignment.ProviderTrackID
		}
		positions := make([]uuid.UUID, 0, len(incumbent.Sources))
		for _, source := range incumbent.Sources {
			if source.Capture.VariantID == nil {
				return ErrIncomingMatchConflict
			}
			if seen[source.ReleaseTrackID] {
				continue
			}
			seen[source.ReleaseTrackID] = true
			var samePosition bool
			if err := tx.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM release_track position
				JOIN provider_local_release rel ON rel.local_release_id=position.release_id
				JOIN provider p ON p.id=rel.provider_id AND p.code='musicbrainz'
				JOIN provider_local_track binding ON binding.provider_id=p.id AND binding.local_track_id=position.track_id
				JOIN provider_source_release_track track ON track.track_id=binding.provider_track_id AND track.provider_id=p.id
				WHERE track.provider_source_id=? AND position.id=? AND rel.provider_release_id=? AND track.track_id=? AND track.release_id=rel.provider_release_id
					AND track.present AND track.medium=position.medium AND track.position=position.position
			)`, providerSourceID, source.ReleaseTrackID, *decision.ProviderReleaseID, tracks[*source.Capture.VariantID]).Scan(ctx, &samePosition); err != nil {
				return fmt.Errorf("read exact MusicBrainz same-position candidate: %w", err)
			}
			if !samePosition {
				continue
			}
			positions = append(positions, source.ReleaseTrackID)
		}
		sort.Slice(positions, func(i, j int) bool { return positions[i].String() < positions[j].String() })
		for _, position := range positions {
			var releaseID uuid.UUID
			if err := tx.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, position).Scan(ctx, &releaseID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrIncomingMatchConflict
				}
				return fmt.Errorf("read Local recheck publication candidates: read incumbent position: %w", err)
			}
			var current struct {
				Generation   uuid.UUID `bun:"generation"`
				RelativePath string    `bun:"relative_path"`
			}
			err := tx.NewRaw(`SELECT generation,relative_path FROM track_publication
				WHERE position_id=? AND epoch=?`, position, epoch).Scan(ctx, &current)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read Local recheck publication candidates: read CURRENT: %w", err)
			}
			preflight.Candidates = append(preflight.Candidates, MatchingLocalRecheckPublicationCandidate{
				PositionID: position, ReleaseID: releaseID,
				Generation: current.Generation, RelativePath: current.RelativePath,
			})
		}
		return nil
	})
	if err != nil {
		return MatchingLocalRecheckPublicationPreflight{}, err
	}
	return preflight, nil
}

func readMatchingRecheckObservationTx(ctx context.Context, tx bun.Tx, incumbent matchingLocalRecheckSnapshot, providerReleaseID, epoch uuid.UUID) (MatchingRecheckObservation, error) {
	observation := MatchingRecheckObservation{
		Epoch:            epoch,
		Generations:      make(map[uuid.UUID]int64, len(incumbent.Sources)),
		DestinationSlots: make(map[MatchingRecheckSlot]uuid.UUID),
	}
	for _, source := range incumbent.Sources {
		observation.Generations[source.ReleaseTrackID] = absentPublicationRequestGeneration
	}
	err := tx.NewRaw(`SELECT binding.local_release_id FROM provider_local_release binding
		JOIN provider p ON p.id=binding.provider_id AND p.code='musicbrainz'
		WHERE binding.provider_release_id=?`, providerReleaseID).Scan(ctx, &observation.DestinationLocalReleaseID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return MatchingRecheckObservation{}, fmt.Errorf("read Local recheck observation: read selected release mapping: %w", err)
	}
	if observation.DestinationLocalReleaseID != uuid.Nil {
		var slots []struct {
			ID       uuid.UUID `bun:"id"`
			Medium   int       `bun:"medium"`
			Position int       `bun:"position"`
		}
		if err := tx.NewRaw(`SELECT id,medium,position FROM release_track WHERE release_id=?`,
			observation.DestinationLocalReleaseID).Scan(ctx, &slots); err != nil {
			return MatchingRecheckObservation{}, fmt.Errorf("read Local recheck observation: read selected release positions: %w", err)
		}
		for _, slot := range slots {
			observation.DestinationSlots[MatchingRecheckSlot{Medium: slot.Medium, Position: slot.Position}] = slot.ID
			observation.Generations[slot.ID] = absentPublicationRequestGeneration
		}
	}
	positions := make([]uuid.UUID, 0, len(observation.Generations))
	for position := range observation.Generations {
		positions = append(positions, position)
	}
	var requests []struct {
		PositionID uuid.UUID `bun:"position_id"`
		Generation int64     `bun:"requested_generation"`
	}
	if err := tx.NewRaw(`SELECT position_id,requested_generation FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id IN (?)`, epoch, bun.List(positions)).Scan(ctx, &requests); err != nil {
		return MatchingRecheckObservation{}, fmt.Errorf("read Local recheck observation: read requested generations: %w", err)
	}
	for _, request := range requests {
		observation.Generations[request.PositionID] = request.Generation
	}
	return observation, nil
}

// ApplyMatchingLocalRecheck applies a winning comparison calculated by
// the recovery worker. The accepted provider projection and exact incumbent are
// rechecked before materializing anything. Same-position CURRENT publications
// are admitted with their prepared provider-tag rewrites (or exact no-op proofs)
// in this one transaction. A cross-position CURRENT requires an exact move;
// unaccounted outputs fail closed. No caller-named position is trusted:
// destinations are derived from the winning decision itself.
func (repository *IncomingMatchCandidateRepository) ApplyMatchingLocalRecheck(
	ctx context.Context, expected MatchingLocalRecheckTarget,
	evidence []MatchingProviderLayoutEvidence, decision MatchingLayoutDecision,
	plan MatchingRecheckPublicationPlan, client RiverInserter,
) error {
	if len(evidence) == 0 || decision.Status != MatchingLayoutDecisionSelected || decision.ProviderReleaseID == nil {
		return ErrIncomingMatchConflict
	}
	if err := plan.validate(); err != nil {
		return err
	}
	prepared := make([]matchingRecheckPreparedPublication, 0, len(plan.Publications))
	for _, admission := range plan.Publications {
		if admission.reconciliationGuard != nil || admission.firstAdmission != nil ||
			admission.sourceRepublishAdmission != nil || admission.validatedAudioUpgrade ||
			admission.validatedManualLyrics || admission.validatedManualCover ||
			admission.validatedAutomaticLyricsRetry {
			return fmt.Errorf("apply Local recheck publication: private capability is not allowed: %w", ErrIncomingMatchConflict)
		}
		input, err := admission.prepareProviderTagAdmission(client)
		if err != nil {
			return fmt.Errorf("apply Local recheck publication: %w", err)
		}
		prepared = append(prepared, matchingRecheckPreparedPublication{admission: admission, input: input})
	}
	manager := &SetupManagerRepository{db: repository.db}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingRecheckSources(ctx, tx, expected.ID, plan.PrepareMove != nil); err != nil {
			return err
		}
		if err := validateMatchingLocalRecheckEvidenceTx(ctx, tx, evidence); err != nil {
			return err
		}
		target, incumbent, err := lockMatchingLocalRecheckTargetTx(ctx, tx, expected, false)
		if err != nil {
			return err
		}
		if target.generation != 0 {
			// A fully linked group can ACK a later wake without replacing
			// the original Local receipt. Fence both identities independently.
			apply := incumbent.ApplyDecision
			digest, err := digestCurrentArtistValues("matching:catalog:local", []string{apply.OutageRunID.String(), apply.DecisionDigest})
			if err != nil {
				return err
			}
			receipt, err := json.Marshal(incumbent.catalogReceipt(target.ID, digest))
			if err != nil {
				return err
			}
			var owned bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM incoming_matching_generation m
				LEFT JOIN incoming_group g ON g.id=m.group_id
				LEFT JOIN incoming_group_matching_authority a ON a.group_id=m.group_id
				WHERE m.group_id=? AND m.requested_generation=? AND m.requested_generation=m.reconciled_generation
				AND m.requested_generation>=? AND m.current_run_id=? AND m.catalog_apply_receipt=?::jsonb
				AND g.manual IS NOT TRUE AND COALESCE(a.mode,'automatic')='automatic')`,
				apply.GroupID, target.generation, apply.ObservedRequestGeneration, apply.OutageRunID, string(receipt)).Scan(ctx, &owned); err != nil {
				return err
			}
			if !owned {
				return ErrIncomingMatchConflict
			}
		}
		if !target.MusicBrainzPreferred {
			return ErrIncomingMatchConflict
		}
		threshold, err := observeMatchingRecheckThreshold(ctx, tx, target.Threshold)
		if err != nil {
			return err
		}
		last := evidence[len(evidence)-1]
		snapshot, err := matchingRecheckDecisionSnapshot(ctx, tx, target, last, decision)
		if err != nil {
			return err
		}
		if err := guardLocalRecheckAttempts(ctx, tx, incumbent.LocalReleaseID, uuid.Nil); err != nil {
			return err
		}
		if err := lockMatchingRecheckManualAuthority(ctx, tx, incumbent); err != nil {
			if target.Published && errors.Is(err, ErrMatchingManualProtection) {
				return ErrMatchingAlbumReview
			}
			return err
		}
		var epoch uuid.UUID
		// The output admission gate excludes reset for this transaction.
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
			return err
		}
		transition, err := newMatchingRecheckTransition(plan.Observation, epoch, incumbent)
		if err != nil {
			return err
		}
		positions := make([]uuid.UUID, 0, len(target.Assignments)+len(incumbent.Sources))
		for _, source := range incumbent.Sources {
			positions = append(positions, source.ReleaseTrackID)
		}
		incumbentSlots, err := readMatchingRecheckPublicationSlots(ctx, tx, positions)
		if err != nil {
			return err
		}
		if err := guardMatchingAlbumReplacement(ctx, tx, incumbent, target.Published, uuid.Nil, plan.Observation, decision, snapshot); err != nil {
			return err
		}
		bindings := make(matchingBindingChanges)
		destinations, err := materializeMatchingRecheckPositions(ctx, tx, client, snapshot, last, decision, bindings, transition)
		if err != nil {
			return fmt.Errorf("materialize matching recheck positions: %w", err)
		}
		for _, position := range destinations {
			positions = append(positions, position)
		}
		slots, err := readMatchingRecheckPublicationSlots(ctx, tx, positions)
		if err != nil {
			return err
		}
		// Incumbent ownership must survive materialization. A publication that
		// appeared during that work was not a predecessor of the transition.
		slotsByID := make(map[uuid.UUID]matchingRecheckPublicationSlot, len(slots))
		for _, slot := range slots {
			slotsByID[slot.PositionID] = slot
		}
		for _, slot := range incumbentSlots {
			if slotsByID[slot.PositionID] != slot {
				return ErrPublicationAdmissionConflict
			}
		}
		blocked, err := matchingRecheckPublicationUsesPosition(ctx, tx, epoch, positions...)
		if err != nil {
			return err
		}
		if blocked {
			return ErrPublicationAdmissionConflict
		}
		if err := transition.validateDestinationSlots(ctx, tx); err != nil {
			return err
		}
		// Validate the projection against the proposed choice. A failed
		// proof rolls the choice back together with the entire transition.
		if err := selectMatchingAlbumEdition(ctx, tx, transition.releaseID, *decision.ProviderReleaseID, target.Published); err != nil {
			return err
		}
		covered := incumbent
		covered.Sources = nil
		for _, source := range incumbent.Sources {
			if destinations[*source.Capture.VariantID] != uuid.Nil {
				covered.Sources = append(covered.Sources, source)
			}
		}
		moves, err := readMatchingRecheckMovesTx(ctx, tx, covered, destinations, epoch)
		if err != nil {
			return fmt.Errorf("read matching recheck moves: %w", err)
		}
		if len(moves) != 0 && plan.PrepareMove == nil {
			return ErrPublicationAdmissionConflict
		}
		movePositions := make(map[uuid.UUID]uuid.UUID, len(moves))
		admittedPositions := make(map[uuid.UUID]bool, len(prepared)+2*len(moves))
		for _, publication := range prepared {
			admittedPositions[publication.admission.PositionID] = true
		}
		for _, move := range moves {
			movePositions[move.previous.PositionID] = move.destination
			admittedPositions[move.previous.PositionID] = true
			admittedPositions[move.destination] = true
		}
		// Positions not claimed by an admission still participate in the source
		// transfer. Fence those slots so a concurrent publication cannot bypass
		// the no-op or no-CURRENT proof.
		for _, slot := range slots {
			if !admittedPositions[slot.PositionID] {
				if err := claimPublicationSlot(ctx, tx, slot.PositionID, slot.ReleaseID, slot.TrackID, slot.Revision, ""); err != nil {
					return err
				}
			}
		}
		transfer, err := transferMatchingLocalRecheckSourcesTx(ctx, tx, incumbent, destinations, last.ProviderID, last.ProviderSourceID, decision, movePositions)
		if err != nil {
			return fmt.Errorf("transfer matching recheck associations: %w", err)
		}
		// A transfer with an existing publication needs the owning publication
		// barrier; do not consume the veto or commit any partial transfer.
		if transfer.SelectionBarrier {
			return fmt.Errorf("matching recheck associations have unresolved publication selection: %w", ErrIncomingMatchConflict)
		}
		for _, move := range moves {
			if err := admitMatchingRecheckMoveTx(ctx, tx, manager, target.ID, move, plan.PrepareMove, client); err != nil {
				return err
			}
		}
		// Keep ordinary predecessor writes possible during move planning.
		// Fence the whole album and repeat the proof before committing any
		// transfer, including when a first CURRENT appeared during planning.
		var final MatchingLocalRecheckTarget
		if err := readMatchingAlbumPolicy(ctx, tx, incumbent.LocalReleaseID, &final, true); err != nil {
			return err
		}
		if final.Published != target.Published || !final.MusicBrainzPreferred || !slices.Equal(final.publications, target.publications) {
			return ErrIncomingMatchConflict
		}
		if err := guardLocalRecheckAttempts(ctx, tx, incumbent.LocalReleaseID, target.ID); err != nil {
			return err
		}
		if err := guardMatchingAlbumReplacement(ctx, tx, incumbent, final.Published, target.ID, plan.Observation, decision, snapshot); err != nil {
			return err
		}
		if err := validateMatchingRecheckPublicationPlanTx(ctx, tx, covered, destinations, epoch, plan); err != nil {
			return fmt.Errorf("validate matching recheck publication plan: %w", err)
		}
		publishing := len(prepared) > 0 || len(moves) > 0
		if publishing {
			if err := admitMatchingRecheckPublicationsTx(ctx, tx, manager, target.ID, target.Next, epoch, prepared, client, threshold); err != nil {
				return err
			}
		}
		// Admission has its own CAS, but starts from a later observation than the
		// transfer. Require precisely our one increment on every observed slot.
		if err := validateMatchingRecheckPublicationSlots(ctx, tx, positions, slots); err != nil {
			return err
		}
		if err := deleteLocalAutomaticAlbumGrantTx(ctx, tx, incumbent.LocalApplyOperationID); err != nil {
			return err
		}
		// A CURRENT already owns its destination through a move, rewrite
		// or no-op. Only other accepted positions need a first admission.
		first := covered
		if target.Published {
			existing := make(map[uuid.UUID]bool)
			for _, current := range target.publications {
				existing[current.PositionID] = true
				existing[movePositions[current.PositionID]] = true
			}
			first.Sources = slices.DeleteFunc(slices.Clone(covered.Sources), func(source matchingLocalRecheckSnapshotSource) bool {
				return existing[destinations[*source.Capture.VariantID]]
			})
		}
		if len(first.Sources) > 0 {
			if err := requestRecoveredAlbum(ctx, tx, client, first, transfer, decision, last.ProviderSourceID, epoch, target.generation); err != nil {
				return err
			}
		}
		if !publishing {
			rows, err := deleteTrackedMatchingLocalRechecks(ctx, tx, `DELETE FROM matching_local_recheck
				WHERE id=? AND state='waiting' AND next_recheck_at=? AND `+matchingRecheckThresholdCondition,
				target.ID, target.Next, appsettings.MatchingPairThresholdKey, threshold)
			if err != nil {
				return fmt.Errorf("apply Local recheck: count settled obligation: %w", err)
			}
			if rows != 1 {
				return ErrIncomingMatchConflict
			}
		}
		// Binding writes may also affect sibling positions. The positions
		// whose assignment changed get only the observed-generation request.
		var addedTracks []uuid.UUID
		for _, association := range transfer.Associations {
			if association.DestinationCreated {
				addedTracks = append(addedTracks, association.DestinationLocalTrackID)
			}
		}
		if err := bindings.requestWithSources(ctx, tx, positions, addedTracks); err != nil {
			return err
		}
		_, err = recordObservedPublicationReconciliationRequests(ctx, tx, plan.Observation.Epoch, transition.generations, []string{publicationBindingChangeScope})
		if err != nil {
			return err
		}
		return validateMatchingRecheckTransferBindings(ctx, tx, incumbent, last.ProviderSourceID, transfer.Associations)
	})
}

const matchingRecheckThresholdCondition = `(SELECT setting_value FROM app_setting WHERE setting_name=?) IS NOT DISTINCT FROM ?`

func observeMatchingRecheckThreshold(ctx context.Context, tx bun.Tx, expected float64) (*string, error) {
	var raw string
	err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`, appsettings.MatchingPairThresholdKey).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		if expected != *appsettings.DefaultRuntimeSettingsExpected().MatchingPairThreshold {
			return nil, ErrIncomingMatchConflict
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read matching recheck threshold: %w", err)
	}
	if threshold, err := parseMatchingLayoutPairThreshold(strings.TrimSpace(raw)); err != nil || threshold != expected {
		return nil, ErrIncomingMatchConflict
	}
	return &raw, nil
}

type matchingRecheckPublicationSlot struct {
	PositionID  uuid.UUID `bun:"id"`
	ReleaseID   uuid.UUID
	TrackID     uuid.UUID
	RecordingID string
	Medium      int
	Position    int
	Revision    int64
}

func readMatchingRecheckPublicationSlots(ctx context.Context, tx bun.Tx, positions []uuid.UUID) ([]matchingRecheckPublicationSlot, error) {
	var slots []matchingRecheckPublicationSlot
	if err := tx.NewRaw(`SELECT p.id,p.release_id,p.track_id,COALESCE(p.recording_id::text,'') AS recording_id,
		p.medium,p.position,COALESCE(r.revision,0) AS revision
		FROM release_track p LEFT JOIN publication_owner_revision r ON r.position_id=p.id
		WHERE p.id IN (?) ORDER BY p.id`, bun.List(positions)).Scan(ctx, &slots); err != nil {
		return nil, fmt.Errorf("read matching recheck publication slots: %w", err)
	}
	required := make(map[uuid.UUID]struct{}, len(positions))
	for _, id := range positions {
		required[id] = struct{}{}
	}
	if len(slots) != len(required) {
		return nil, ErrPublicationAdmissionConflict
	}
	return slots, nil
}

func validateMatchingRecheckPublicationSlots(ctx context.Context, tx bun.Tx, positions []uuid.UUID, observed []matchingRecheckPublicationSlot) error {
	current, err := readMatchingRecheckPublicationSlots(ctx, tx, positions)
	if err != nil {
		return err
	}
	for i, expected := range observed {
		expected.Revision++
		if current[i] != expected {
			return fmt.Errorf("matching recheck publication slot changed: %w", ErrPublicationAdmissionConflict)
		}
	}
	return nil
}

func materializeMatchingRecheckPositions(
	ctx context.Context, tx bun.Tx, client RiverInserter, snapshot ProviderMatchingSnapshot, evidence MatchingProviderLayoutEvidence, decision MatchingLayoutDecision, bindings matchingBindingChanges,
	transition *matchingRecheckTransition,
) (map[domain.MediaVariantID]uuid.UUID, error) {
	evaluation, err := BuildFrozenMatchingLayoutEvaluation(&decision, FrozenMatchingReviewReleases(snapshot.Releases))
	if err != nil {
		return nil, err
	}
	persisted := persistedMatchingDecision{Assignments: evaluation.Assignments}
	persisted.SelectedRelease = &struct {
		ProviderReleaseID  uuid.UUID `json:"provider_release_id"`
		ProviderReleaseKey string    `json:"provider_release_key"`
	}{*decision.ProviderReleaseID, evaluation.SelectedRelease}
	group := IncomingMatchGroupEvaluation{}
	for _, assignment := range decision.Assignments {
		group.Members = append(group.Members, IncomingMatchMemberFence{FileMemberID: assignment.FileMemberID})
	}
	fence := IncomingMatchProviderFence{
		ProviderID: evidence.ProviderID, ProviderSourceID: evidence.ProviderSourceID, ReleaseKeys: evidence.ReleaseKeys,
		AcceptedProjectionRevision: snapshot.AcceptedProjectionRevision,
	}
	destinations := make(map[domain.MediaVariantID]uuid.UUID, len(group.Members))
	_, err = materializeMatchingDecision(ctx, tx, client, group, persisted, fence, DecisionOriginLocalFallback, transition.acceptRelease,
		func(member IncomingMatchMemberFence, releaseID, trackID uuid.UUID, medium, position int, trackCreated bool) error {
			var id uuid.UUID
			err := tx.NewRaw(`SELECT id FROM release_track WHERE release_id=? AND track_id=? AND medium=? AND position=?`,
				releaseID, trackID, medium, position).Scan(ctx, &id)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPublicationAdmissionConflict
			}
			if err != nil {
				return fmt.Errorf("read exact musicbrainz recovery destination: %w", err)
			}
			if err := transition.acceptPosition(id, MatchingRecheckSlot{Medium: medium, Position: position}, trackCreated); err != nil {
				return err
			}
			destinations[member.FileMemberID] = id
			return nil
		}, bindings, true)
	return destinations, matchingRecheckMaterializationConflict(err)
}

// lockMatchingRecheckManualAuthority checks for manual protection. A mutating
// caller holds the incumbent variant and grouping fences to exclude competing
// authority writes.
func lockMatchingRecheckManualAuthority(ctx context.Context, tx bun.Tx, incumbent matchingLocalRecheckSnapshot) error {
	ids := make([]uuid.UUID, 0, len(incumbent.Sources))
	variants := make([]domain.MediaVariantID, 0, len(incumbent.Sources))
	for _, item := range incumbent.Sources {
		ids = append(ids, item.SourceLocationID)
		variants = append(variants, item.MediaVariantID)
	}
	var manual bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM incoming_group_member_location loc
		JOIN incoming_group g ON g.id=loc.group_id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE loc.location_id IN (?) AND (g.manual OR COALESCE(a.mode,'automatic')<>'automatic')
		UNION ALL SELECT 1 FROM track_source WHERE media_variant_id IN (?) AND decision_method='manual'
	)`, bun.List(ids), bun.List(variants)).Scan(ctx, &manual); err != nil {
		return err
	}
	if manual {
		return ErrMatchingManualProtection
	}
	return nil
}

func matchingRecheckDecisionSnapshot(ctx context.Context, tx bun.Tx, target *MatchingLocalRecheckTarget,
	last MatchingProviderLayoutEvidence, decision MatchingLayoutDecision,
) (ProviderMatchingSnapshot, error) {
	keys, err := validateMatchingProviderLayoutEvidence(last)
	if err != nil {
		return ProviderMatchingSnapshot{}, err
	}
	var snapshot ProviderMatchingSnapshot
	if last.CanonicalScoringDependencies != nil {
		snapshot, err = readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, last.Endpoint, last.ConfigurationIdentity, last.ReleaseKeys, keys, false)
	} else {
		snapshot, err = readMusicBrainzMatchingSnapshot(ctx, tx, last.Endpoint, last.ConfigurationIdentity, last.ReleaseKeys, keys, false)
	}
	if err != nil {
		return ProviderMatchingSnapshot{}, err
	}
	ready := make([]domain.MediaVariantID, 0, len(target.Assignments))
	for _, assignment := range target.Assignments {
		ready = append(ready, assignment.FileMemberID)
	}
	if err := decision.Validate(target.Threshold, ready, snapshot.Releases); err != nil {
		return ProviderMatchingSnapshot{}, fmt.Errorf("validate musicbrainz recovery decision: %w", err)
	}
	return snapshot, nil
}

func lockMatchingLocalRecheckEvidence(ctx context.Context, tx bun.Tx, evidence []MatchingProviderLayoutEvidence) error {
	if err := lockToolsMoveGateShared(ctx, tx); err != nil {
		return err
	}
	return validateMatchingLocalRecheckEvidenceTx(ctx, tx, evidence)
}

func validateMatchingLocalRecheckEvidenceTx(ctx context.Context, tx bun.Tx, evidence []MatchingProviderLayoutEvidence) error {
	if len(evidence) == 0 {
		return ErrIncomingMatchConflict
	}
	for _, stage := range evidence {
		if stage.ProviderSourceID != evidence[0].ProviderSourceID {
			return ErrIncomingMatchConflict
		}
		for _, deps := range []*MatchingCanonicalDependencies{stage.CanonicalDependencies, stage.CanonicalScoringDependencies} {
			if deps == nil {
				continue
			}
			if deps.Scope.ProviderSourceID != stage.ProviderSourceID ||
				deps.Scope.ConfigurationIdentity != stage.ConfigurationIdentity {
				return ErrIncomingMatchConflict
			}
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *deps); err != nil {
				if errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
					return ErrIncomingMatchConflict
				}
				return err
			}
		}
		if err := validateMatchingLocalRecheckProviderEvidenceTx(ctx, tx, stage); err != nil {
			return err
		}
	}
	return nil
}
