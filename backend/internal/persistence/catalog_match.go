package persistence

import (
	"context"
	"errors"
	"math"
	"slices"

	"github.com/google/uuid"
)

var (
	ErrCatalogMatchInvalid  = errors.New("invalid catalog match")
	ErrCatalogMatchStale    = errors.New("catalog match preview is stale")
	ErrCatalogMatchBlocked  = errors.New("catalog match is blocked")
	ErrCatalogMatchApproval = errors.New("manual catalog match approval required")
	ErrCatalogMatchRequest  = errors.New("catalog match request already used")
)

type CatalogMatchPair struct {
	PositionID      uuid.UUID `json:"position_id"`
	ProviderTrackID uuid.UUID `json:"provider_track_id"`
	Explicit        bool      `json:"explicit"`
}

type CatalogMatchIntent struct {
	ReleaseID uuid.UUID          `json:"release_id"`
	Provider  string             `json:"provider"`
	EditionID uuid.UUID          `json:"edition_id"`
	Pairs     []CatalogMatchPair `json:"pairs"`
}

type CatalogMatchConfirmation struct {
	CatalogMatchIntent
	Token        string    `json:"token"`
	RequestID    uuid.UUID `json:"request_id"`
	AcceptManual bool      `json:"accept_manual"`
}

type CatalogMatchReceipt struct {
	RequestID uuid.UUID `json:"request_id"`
	ReleaseID uuid.UUID `json:"release_id"`
	Token     string    `json:"token"`
	Changed   int       `json:"changed"`
	NewManual int       `json:"new_manual"`
}

type CatalogMatchRecording struct {
	Namespace string    `json:"namespace"`
	ID        uuid.UUID `json:"id"`
	Label     string    `json:"label,omitempty"`
}

type CatalogMatchTarget struct {
	ProviderTrackID uuid.UUID              `json:"provider_track_id"`
	Medium          int                    `json:"medium"`
	Position        int                    `json:"position"`
	DisplayedNumber string                 `json:"displayed_number"`
	Title           string                 `json:"title"`
	Recording       *CatalogMatchRecording `json:"recording"`
}

type CatalogMatchEffects struct {
	Tags string `json:"tags" enum:"unchanged,blocked,unpublished"`
	Path string `json:"path" enum:"unchanged,blocked,unpublished"`
	File string `json:"file" enum:"unchanged,blocked,unpublished"`
}

type CatalogMatchPosition struct {
	PositionID        uuid.UUID              `json:"position_id"`
	RecordingID       uuid.UUID              `json:"recording_id"`
	Medium            int                    `json:"medium"`
	Position          int                    `json:"position"`
	Title             string                 `json:"title"`
	Before            *MetadataSourceKey     `json:"before"`
	After             *MetadataSourceKey     `json:"after"`
	AssignmentBefore  *string                `json:"assignment_before"`
	AssignmentAfter   *string                `json:"assignment_after"`
	Album             *MetadataSourceKey     `json:"album"`
	Pin               *MetadataSourceKey     `json:"pin"`
	Current           *MetadataSourceKey     `json:"current"`
	RelativePath      string                 `json:"relative_path"`
	PendingSource     *MetadataSourceKey     `json:"pending_source"`
	PendingProven     bool                   `json:"pending_proven"`
	Published         bool                   `json:"published"`
	OriginUnknown     bool                   `json:"origin_unknown"`
	Pending           bool                   `json:"pending"`
	Explicit          bool                   `json:"explicit"`
	Weak              bool                   `json:"weak"`
	Score             *float64               `json:"score"`
	RecordingBound    bool                   `json:"recording_bound"`
	CurrentRecording  *CatalogMatchRecording `json:"current_recording"`
	ProposedRecording *CatalogMatchRecording `json:"proposed_recording"`
	Comparison        string                 `json:"comparison" enum:"same,different,unknown"`
	NeedsApproval     bool                   `json:"needs_approval"`
	Effects           CatalogMatchEffects    `json:"effects"`
}

type CatalogMatchBlocker struct {
	PositionID uuid.UUID `json:"position_id"`
	Code       string    `json:"code"`
}

type CatalogMatchPreview struct {
	Token         string                 `json:"token"`
	ReleaseID     uuid.UUID              `json:"release_id"`
	Provider      string                 `json:"provider"`
	EditionID     uuid.UUID              `json:"edition_id"`
	BeforeEdition *uuid.UUID             `json:"before_edition"`
	AlbumPinned   bool                   `json:"album_pinned"`
	NeedsApproval bool                   `json:"needs_approval"`
	Threshold     float64                `json:"threshold"`
	Targets       []CatalogMatchTarget   `json:"targets"`
	Positions     []CatalogMatchPosition `json:"positions"`
	Blockers      []CatalogMatchBlocker  `json:"blockers"`
}

// The service scores the full matrix and marks the matching assignment.
// Missing scores are weak. Only candidate may fill gaps. Preview and confirm
// use exactly the submitted pairs, so removing a suggestion survives preview.
type CatalogMatchScore struct {
	PositionID      uuid.UUID
	ProviderTrackID uuid.UUID
	Score           float64
	Suggested       bool
}

type CatalogMatchScorer func(context.Context, string, PublishedAlbum) ([]CatalogMatchScore, error)

func (intent CatalogMatchIntent) ordered() CatalogMatchIntent {
	intent.Pairs = append([]CatalogMatchPair{}, intent.Pairs...)
	slices.SortFunc(intent.Pairs, func(a, b CatalogMatchPair) int {
		return compareMatchingUUIDs(a.PositionID, b.PositionID)
	})
	return intent
}

func (preview *CatalogMatchPreview) block(id uuid.UUID, code string) {
	preview.Blockers = append(preview.Blockers, CatalogMatchBlocker{id, code})
}

func (plan *catalogMatchPlan) assign(intent CatalogMatchIntent, scores []CatalogMatchScore, candidate bool) error {
	preview := &plan.preview
	positions := make(map[uuid.UUID]bool)
	for _, row := range plan.rows {
		positions[row.PositionID] = true
	}
	targets := make(map[uuid.UUID]CatalogMatchTarget)
	for _, track := range preview.Targets {
		targets[track.ProviderTrackID] = track
	}
	pairs := make(map[uuid.UUID]CatalogMatchPair)
	used := make(map[uuid.UUID]bool)
	for _, pair := range intent.Pairs {
		id, track := pair.PositionID, pair.ProviderTrackID
		if id == uuid.Nil || track == uuid.Nil || pairs[id].PositionID != uuid.Nil {
			return ErrCatalogMatchInvalid
		}
		if !positions[id] {
			preview.block(id, "unknown_position")
		}
		if used[track] {
			preview.block(id, "duplicate_track")
		}
		pairs[id], used[track] = pair, true
	}
	matrix := make(map[[2]uuid.UUID]CatalogMatchScore)
	for _, score := range scores {
		id, track := score.PositionID, score.ProviderTrackID
		key := [2]uuid.UUID{id, track}
		if _, exists := matrix[key]; exists || !positions[id] || targets[track].ProviderTrackID == uuid.Nil ||
			math.IsNaN(score.Score) || score.Score < 0 || score.Score > 1 {
			return ErrCatalogMatchInvalid
		}
		matrix[key] = score
		if candidate && score.Suggested && score.Score >= preview.Threshold && !used[track] && pairs[id].PositionID == uuid.Nil {
			pairs[id], used[track] = CatalogMatchPair{id, track, false}, true
		}
	}
	replaced := preview.BeforeEdition != nil && *preview.BeforeEdition != intent.EditionID
	for i, row := range plan.rows {
		p := &preview.Positions[i]
		id := p.PositionID
		if p.Before != nil {
			method := "automatic"
			if row.Manual {
				method = "manual"
			}
			p.AssignmentBefore = &method
		}
		pair := pairs[id]
		track := pair.ProviderTrackID
		target, found := targets[track]
		switch {
		case track == uuid.Nil:
			preview.block(id, "incomplete_coverage")
		case !found:
			preview.block(id, "track_unavailable")
		default:
			p.After = &MetadataSourceKey{intent.Provider, intent.EditionID, track}
			p.Explicit = pair.Explicit
			p.ProposedRecording = target.Recording
			// A Local edition can reference a MusicBrainz recording.
			if target.Recording != nil {
				p.CurrentRecording = catalogRecording(target.Recording.Namespace, row.BoundLocalID, row.BoundMBKey, "")
			}
			score, scored := matrix[[2]uuid.UUID{id, track}]
			if scored {
				p.Score = &score.Score
			}
			p.Weak = !scored || score.Score < preview.Threshold
			if !pair.Explicit && (p.Weak || !score.Suggested) {
				preview.block(id, "explicit_required")
			}
			if a, b := p.CurrentRecording, p.ProposedRecording; a != nil && b != nil && a.Namespace == b.Namespace {
				p.Comparison = "different"
				if a.ID == b.ID {
					p.Comparison = "same"
				}
			}
		}
		changed := p.After != nil && !sameMetadataKey(p.Before, p.After)
		if p.After != nil {
			p.AssignmentAfter = p.AssignmentBefore
			if changed || p.Explicit {
				p.AssignmentAfter = new("manual")
				if !row.Manual {
					plan.newManual++
				}
			}
		}
		p.NeedsApproval = replaced && plan.manual || changed && row.Manual
		preview.NeedsApproval = preview.NeedsApproval || p.NeedsApproval
		if changed {
			plan.changed++
		}
		status := "unchanged"
		if !p.Published {
			status = "unpublished"
		}
		if row.Shared {
			preview.block(id, "shared_local_track")
		}
		if row.ForeignEdge {
			preview.block(id, "foreign_binding")
		}
		if !row.Proven {
			preview.block(id, "missing_proof")
			status = "blocked"
		}
		if row.Busy {
			preview.block(id, "publication_in_progress")
			status = "blocked"
		} else if p.Pending && !p.PendingProven {
			preview.block(id, "pending_unverified")
			status = "blocked"
		}
		p.Effects = CatalogMatchEffects{status, status, status}
	}
	return nil
}
