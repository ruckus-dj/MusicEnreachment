package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

// matchingRecheckTransition collects exact CAS targets without modifying or
// refreshing the preflight observation.
type matchingRecheckTransition struct {
	observation  MatchingRecheckObservation
	generations  map[uuid.UUID]int64
	releaseID    uuid.UUID
	destinations map[uuid.UUID]MatchingRecheckSlot
}

func newMatchingRecheckTransition(observation MatchingRecheckObservation, epoch uuid.UUID, incumbent matchingLocalRecheckSnapshot) (*matchingRecheckTransition, error) {
	if epoch == uuid.Nil || observation.Epoch != epoch {
		return nil, fmt.Errorf("apply Local recheck: observed output epoch changed: %w", ErrPublicationAdmissionConflict)
	}
	generations := make(map[uuid.UUID]int64, len(incumbent.Sources))
	for _, source := range incumbent.Sources {
		id := source.ReleaseTrackID
		generation, ok := observation.Generations[id]
		if !ok || id == uuid.Nil || generation < absentPublicationRequestGeneration {
			return nil, fmt.Errorf("apply Local recheck: incumbent position %s was not observed: %w", id, ErrPublicationAdmissionConflict)
		}
		generations[id] = generation
	}
	return &matchingRecheckTransition{
		observation:  observation,
		generations:  generations,
		destinations: make(map[uuid.UUID]MatchingRecheckSlot),
	}, nil
}

func (transition *matchingRecheckTransition) acceptRelease(id uuid.UUID, created bool) error {
	expected := transition.observation.DestinationLocalReleaseID
	if id == uuid.Nil || (expected == uuid.Nil && !created) || (expected != uuid.Nil && (created || id != expected)) {
		return fmt.Errorf("apply Local recheck: selected release mapping changed: %w", ErrPublicationAdmissionConflict)
	}
	transition.releaseID = id
	return nil
}

func (transition *matchingRecheckTransition) acceptPosition(id uuid.UUID, slot MatchingRecheckSlot, created bool) error {
	expectedID, observedSlot := transition.observation.DestinationSlots[slot]
	generation, observedPosition := transition.observation.Generations[id]
	switch {
	case id == uuid.Nil:
		return ErrPublicationAdmissionConflict
	case observedSlot:
		if id != expectedID || created || !observedPosition || generation < absentPublicationRequestGeneration {
			return fmt.Errorf("apply Local recheck: observed destination no longer matches slot %+v: %w", slot, ErrPublicationAdmissionConflict)
		}
	case created && !observedPosition:
		// A successful track creation inserted this exact release_track.
		generation = absentPublicationRequestGeneration
	default:
		// More than one member can use a slot created earlier by this
		// materialization. An unrelated pre-existing position is not proof.
		if prior, ok := transition.destinations[id]; !ok || prior != slot || observedPosition {
			return fmt.Errorf("apply Local recheck: destination slot %+v was not observed: %w", slot, ErrPublicationAdmissionConflict)
		}
		generation = absentPublicationRequestGeneration
	}
	transition.destinations[id] = slot
	transition.generations[id] = generation
	return nil
}

func (transition *matchingRecheckTransition) validateDestinationSlots(ctx context.Context, tx bun.Tx) error {
	positions := make([]uuid.UUID, 0, len(transition.destinations))
	for id := range transition.destinations {
		positions = append(positions, id)
	}
	var rows []struct {
		ID        uuid.UUID `bun:"id"`
		ReleaseID uuid.UUID `bun:"release_id"`
		Medium    int       `bun:"medium"`
		Position  int       `bun:"position"`
	}
	if err := tx.NewRaw(`SELECT id,release_id,medium,position FROM release_track WHERE id IN (?)`,
		bun.List(positions)).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("apply Local recheck: recheck destination slots: %w", err)
	}
	if len(rows) != len(positions) {
		return ErrPublicationAdmissionConflict
	}
	for _, row := range rows {
		slot := transition.destinations[row.ID]
		if row.ReleaseID != transition.releaseID || row.Medium != slot.Medium || row.Position != slot.Position {
			return fmt.Errorf("apply Local recheck: destination slot moved before position lock: %w", ErrPublicationAdmissionConflict)
		}
	}
	return nil
}

func matchingRecheckMaterializationConflict(err error) error {
	// A concurrent materialization can win the release/track mapping key or
	// occupy the exact release slot before ensureLocalTrack inserts it.
	var pgErr *pgconn.PgError
	if errors.Is(err, ErrIncomingMatchConflict) ||
		(errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "release_track_pkey") {
		return fmt.Errorf("destination materialization lost authority: %w", errors.Join(ErrPublicationAdmissionConflict, err))
	}
	return err
}
