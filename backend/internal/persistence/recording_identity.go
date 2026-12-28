package persistence

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

var (
	ErrRecordingIdentityInvalid  = errors.New("invalid recording identity command")
	ErrRecordingIdentityStale    = errors.New("recording identity preview is stale")
	ErrRecordingIdentityBlocked  = errors.New("recording identity change is blocked")
	ErrRecordingIdentityApproval = errors.New("manual recording binding approval required")
	ErrRecordingIdentityRequest  = errors.New("recording identity request already used")
)

// Keep methods on the pointer. Huma prepends $schema to responses embedding
// this value, and reflect.StructOf rejects value methods in that position.
type RecordingIdentityIntent struct {
	ReleaseID   uuid.UUID `json:"release_id"`
	RecordingID uuid.UUID `json:"recording_id"`
	Provider    string    `json:"provider"`
	CurrentID   uuid.UUID `json:"current_id"`
	TargetID    uuid.UUID `json:"target_id"`
}

func (i *RecordingIdentityIntent) valid() bool {
	return i.ReleaseID != uuid.Nil && i.RecordingID != uuid.Nil && i.CurrentID != uuid.Nil &&
		i.TargetID != uuid.Nil && i.CurrentID != i.TargetID && (i.Provider == "local" || i.Provider == "musicbrainz")
}

type RecordingIdentityConfirmation struct {
	RecordingIdentityIntent
	Token        string    `json:"token"`
	RequestID    uuid.UUID `json:"request_id"`
	AcceptManual bool      `json:"accept_manual"`
}

type RecordingIdentityReceipt struct {
	RecordingIdentityIntent
	RequestID         uuid.UUID `json:"request_id"`
	AffectedPositions int       `json:"affected_positions"`
	AffectedReleases  int       `json:"affected_releases"`
}

type RecordingIdentityKey struct {
	Provider        string    `json:"provider"`
	EditionID       uuid.UUID `json:"edition_id"`
	ProviderTrackID uuid.UUID `json:"provider_track_id"`
}

type RecordingIdentityRecording struct {
	Namespace string    `json:"namespace"`
	ID        uuid.UUID `json:"id"`
	Label     string    `json:"label"`
}

type RecordingIdentityCurrent struct {
	OutputEpoch  uuid.UUID             `json:"output_epoch"`
	Generation   uuid.UUID             `json:"generation"`
	RelativePath string                `json:"relative_path"`
	Source       *RecordingIdentityKey `json:"source"`
	Tags         map[string][]string   `json:"tags"`
}

type RecordingIdentityProjection struct {
	Tags         map[string][]string `json:"tags"`
	RelativePath *string             `json:"relative_path"`
}

type RecordingIdentityEffects struct {
	Complete bool                         `json:"complete"`
	File     string                       `json:"file" enum:"unchanged,unpublished,blocked"`
	Before   *RecordingIdentityProjection `json:"before"`
	After    *RecordingIdentityProjection `json:"after"`
}

type RecordingIdentityPosition struct {
	ReleaseID            uuid.UUID                   `json:"release_id"`
	PositionID           uuid.UUID                   `json:"position_id"`
	Medium               int                         `json:"medium"`
	Position             int                         `json:"position"`
	TrackID              uuid.UUID                   `json:"track_id"`
	RecordingID          uuid.UUID                   `json:"recording_id"`
	Live                 *RecordingIdentityKey       `json:"live"`
	Album                *RecordingIdentityKey       `json:"album"`
	Pin                  *RecordingIdentityKey       `json:"pin"`
	Effective            *RecordingIdentityKey       `json:"effective"`
	Current              *RecordingIdentityCurrent   `json:"current"`
	Published            bool                        `json:"published"`
	OriginUnknown        bool                        `json:"origin_unknown"`
	Pending              bool                        `json:"pending"`
	PendingSource        *RecordingIdentityKey       `json:"pending_source"`
	PendingProven        bool                        `json:"pending_proven"`
	ProviderRecording    *RecordingIdentityRecording `json:"provider_recording"`
	RecordingBoundBefore bool                        `json:"recording_bound_before"`
	RecordingBoundAfter  bool                        `json:"recording_bound_after"`
	Effects              RecordingIdentityEffects    `json:"effects"`
}

type RecordingIdentityBlocker struct {
	Code       string    `json:"code"`
	ReleaseID  uuid.UUID `json:"release_id"`
	PositionID uuid.UUID `json:"position_id"`
}

type RecordingIdentityPreview struct {
	RecordingIdentityIntent
	Current           RecordingIdentityRecording  `json:"current"`
	Target            RecordingIdentityRecording  `json:"target"`
	MethodBefore      string                      `json:"method_before"`
	NeedsApproval     bool                        `json:"needs_approval"`
	Complete          bool                        `json:"complete"`
	Token             string                      `json:"token,omitempty"`
	AffectedPositions int                         `json:"affected_positions"`
	AffectedReleases  int                         `json:"affected_releases"`
	Positions         []RecordingIdentityPosition `json:"positions"`
	Blockers          []RecordingIdentityBlocker  `json:"blockers"`
}

// Only persistence can supply these proofs. Both readers use the caller's
// transaction. Locked reads must fence dependencies outside the album graph.
// AfterMove reads the actual destination without requiring it to be vacant.
// Digest covers stable inputs, excluding clocks, locks and the move itself.
type RecordingIdentityProofs interface {
	recordingIdentityCards(context.Context, bun.Tx, recordingIdentityScope) (recordingIdentityCards, error)
	recordingIdentityEffects(context.Context, bun.Tx, recordingIdentityScope, []recordingIdentityAlbum, []RecordingIdentityPosition) (recordingIdentityEffects, error)
}

type recordingIdentityScope struct {
	RecordingIdentityIntent
	ProviderID, OldEntityID, TargetEntityID uuid.UUID
	OldKey, TargetKey                       string
	MethodBefore, OriginBefore              string
	Source                                  catalogdb.Source
	Locked, AfterMove                       bool
}

type recordingIdentityCards struct {
	CurrentLabel, TargetLabel string
	Digest, Blocker           string
}

type recordingIdentityAlbum struct {
	ReleaseID uuid.UUID
	Inputs    metadataSourceInputs
	Rows      []catalogMatchRow
}

// Return one result per position, including unpublished positions. Rebuild
// both projections after MOVE using the actual binding for the after side.
type recordingIdentityEffects struct {
	Digest    string
	Positions map[uuid.UUID]recordingIdentityEffect
}

type recordingIdentityEffect struct {
	Effects              RecordingIdentityEffects
	ProviderRecording    *RecordingIdentityRecording
	RecordingBoundBefore bool
	RecordingBoundAfter  bool
	PendingProven        bool
	Blocker              string
}
