package persistence

import "github.com/google/uuid"

// MatchingRecheckObservation captures output and destination identity before
// publication preparation; the winning transaction must revalidate it.
type MatchingRecheckObservation struct {
	Epoch uuid.UUID
	// Generations includes every observed position. A negative generation
	// (absentPublicationRequestGeneration) means no request row; a missing key
	// means the position was not observed.
	Generations map[uuid.UUID]int64
	// DestinationLocalReleaseID is nil if the selected provider release had no Local mapping.
	DestinationLocalReleaseID uuid.UUID
	// DestinationSlots includes all positions in the mapped release, including
	// those unused by the winning decision.
	DestinationSlots map[MatchingRecheckSlot]uuid.UUID
}

// MatchingRecheckSlot identifies a position within the mapped Local release.
type MatchingRecheckSlot struct {
	Medium   int
	Position int
}
