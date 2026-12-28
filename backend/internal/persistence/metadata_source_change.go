package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/google/uuid"
)

// Zero PositionID addresses the album. Zero ProviderReleaseID removes a pin.
type MetadataSourceIntent struct {
	ReleaseID         uuid.UUID `json:"release_id"`
	PositionID        uuid.UUID `json:"position_id"`
	ProviderReleaseID uuid.UUID `json:"provider_release_id"`
}

type MetadataSourceKey struct {
	Provider          string    `json:"provider"`
	ProviderReleaseID uuid.UUID `json:"provider_release_id"`
	ProviderTrackID   uuid.UUID `json:"provider_track_id"`
}

// Saved is the decision stored at this scope. An inherited selection has
// no position row. Effective describes catalog selection, never file origin.
type MetadataSourceState struct {
	Effective *MetadataSourceKey `json:"effective"`
	Saved     *MetadataSourceKey `json:"saved"`
	Pinned    bool               `json:"pinned"`
}

type MetadataSourceChange struct {
	PositionID uuid.UUID           `json:"position_id"`
	Before     MetadataSourceState `json:"before"`
	After      MetadataSourceState `json:"after"`
}

type MetadataSourcePreview struct {
	replaceAlbum           bool
	Token                  string                   `json:"token"`
	Intent                 MetadataSourceIntent     `json:"intent"`
	Selection              MetadataSourceChange     `json:"selection"`
	Affected               []MetadataSourceChange   `json:"affected"`
	HiddenAlbumChanges     []MetadataSourceChange   `json:"hidden_album_changes,omitempty" doc:"Inherited pairs before and after the album decision, masked by unchanged position pins."`
	FileDiff               []MetadataSourceFileDiff `json:"file_diff"`
	RequiresFullProjection bool                     `json:"requires_full_projection"`
	ActiveReview           bool                     `json:"active_review"`
	Blockers               []MetadataSourceBlocker  `json:"blockers"`
}

type MetadataSourceBlocker struct {
	PositionID uuid.UUID `json:"position_id"`
	Reason     string    `json:"reason"`
}

type MetadataSourceLyrics struct {
	State     string `json:"state" enum:"needsPreparation,preparing,found,absent,instrumental,failed,disabled"`
	Effect    string `json:"effect" enum:"pending,keep,replace,remove,none"`
	Retryable bool   `json:"retryable"`
}

type MetadataSourceFileDiff struct {
	Lyrics        MetadataSourceLyrics         `json:"lyrics"`
	PositionID    uuid.UUID                    `json:"position_id"`
	Generation    uuid.UUID                    `json:"generation"`
	OriginUnknown bool                         `json:"origin_unknown"`
	BeforePath    string                       `json:"before_path"`
	AfterPath     string                       `json:"after_path"`
	Tags          map[string]MetadataTagChange `json:"tags"`
	Empty         bool                         `json:"empty"`
}

type MetadataTagChange struct {
	Before []string `json:"before"`
	After  []string `json:"after"` // [] removes a tag.
}

func (preview *MetadataSourcePreview) block(position uuid.UUID, reason string) {
	preview.Blockers = append(preview.Blockers, MetadataSourceBlocker{position, reason})
}

func metadataDigest(values ...any) (string, error) {
	data, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (snapshot metadataSourceSnapshot) candidate(position uuid.UUID, edition *uuid.UUID) *MetadataSourceKey {
	if edition == nil {
		return nil
	}
	for _, bound := range snapshot.album.Editions {
		if bound.ProviderReleaseID != *edition {
			continue
		}
		key := &MetadataSourceKey{Provider: bound.Code, ProviderReleaseID: *edition}
		for _, row := range snapshot.rows {
			if row.ID == position && row.CoveredID != nil && *row.CoveredID == *edition && row.ProviderTrackID != nil {
				key.ProviderTrackID = *row.ProviderTrackID
				break
			}
		}
		return key
	}
	return nil
}

func (snapshot metadataSourceSnapshot) automatic() *uuid.UUID {
	// readCatalogPolicies orders enabled candidates by priority and MB first on ties.
	for _, policy := range snapshot.policies {
		for _, bound := range snapshot.album.Editions {
			if policy.Enabled && policy.Code == bound.Code {
				return &bound.ProviderReleaseID
			}
		}
	}
	return nil
}

// A saved gap remains uncovered even if a live pair now exists.
func (snapshot metadataSourceSnapshot) accepted(position uuid.UUID, pin *uuid.UUID) *MetadataSourceKey {
	if pin == nil && snapshot.album.AlbumVersion == "" {
		return snapshot.candidate(position, snapshot.album.Selected)
	}
	var track uuid.UUID
	for _, row := range snapshot.rows {
		if row.ID == position {
			if pin != nil {
				return &MetadataSourceKey{row.PinCode, *pin, row.PinTrackID}
			}
			track = row.AlbumTrackID
			break
		}
	}
	current := snapshot.album.Current
	if current == nil {
		return nil
	}
	return &MetadataSourceKey{current.Code, current.ProviderReleaseID, track}
}

func (snapshot metadataSourceSnapshot) state(position uuid.UUID, pin *uuid.UUID) MetadataSourceState {
	state := MetadataSourceState{Effective: snapshot.accepted(position, pin), Pinned: pin != nil}
	if state.Pinned || position == uuid.Nil && snapshot.album.AlbumVersion != "" {
		state.Saved = state.Effective
	}
	return state
}

func sameMetadataKey(a, b *MetadataSourceKey) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func (snapshot metadataSourceSnapshot) simulate(intent MetadataSourceIntent, tracks []MetadataSourceTrack) MetadataSourcePreview {
	preview := MetadataSourcePreview{
		Intent: intent, Affected: []MetadataSourceChange{}, FileDiff: []MetadataSourceFileDiff{}, Blockers: []MetadataSourceBlocker{},
	}
	position := intent.PositionID
	var pin *uuid.UUID
	if intent.ProviderReleaseID != uuid.Nil {
		pin = &intent.ProviderReleaseID
		key := snapshot.candidate(position, pin)
		if key == nil || position != uuid.Nil && key.ProviderTrackID == uuid.Nil {
			preview.block(position, "unbound_edition")
		}
	}
	var next *uuid.UUID
	if position == uuid.Nil {
		before := snapshot.state(uuid.Nil, snapshot.album.AlbumPin)
		after := before
		next = pin
		if pin == nil && before.Pinned {
			next = snapshot.automatic()
			after.Pinned = false
			if next == nil && !snapshot.album.Admitted {
				after = MetadataSourceState{}
			}
		}
		if next != nil {
			after = MetadataSourceState{Effective: snapshot.candidate(uuid.Nil, next), Pinned: pin != nil}
			if after.Pinned || snapshot.album.Admitted {
				after.Saved = after.Effective
			}
		}
		preview.Selection = MetadataSourceChange{position, before, after}
	}
	seen := make(map[uuid.UUID]bool)
	for _, track := range tracks {
		if position != uuid.Nil && position != track.ID {
			continue
		}
		before := snapshot.state(track.ID, track.Pinned)
		after := before
		if position != uuid.Nil {
			after = snapshot.state(track.ID, nil)
			if pin != nil {
				key := snapshot.candidate(track.ID, pin)
				after = MetadataSourceState{Effective: key, Saved: key, Pinned: true}
			}
			preview.Selection = MetadataSourceChange{track.ID, before, after}
		} else {
			if next != nil {
				key := snapshot.candidate(track.ID, next)
				if key != nil && key.ProviderTrackID != uuid.Nil {
					if seen[key.ProviderTrackID] {
						preview.block(track.ID, "incomplete_coverage")
					}
					seen[key.ProviderTrackID] = true
				}
				if !sameMetadataKey(snapshot.accepted(track.ID, nil), key) {
					preview.replaceAlbum = true
				}
				after = MetadataSourceState{Effective: key}
			} else if preview.Selection.After.Effective == nil {
				after = MetadataSourceState{}
			}
			if track.Pinned != nil {
				if next != nil || preview.Selection.After.Effective == nil {
					inherited := snapshot.state(track.ID, nil)
					if !sameMetadataKey(inherited.Effective, after.Effective) {
						preview.HiddenAlbumChanges = append(preview.HiddenAlbumChanges, MetadataSourceChange{track.ID, inherited, after})
					}
				}
				continue
			}
		}
		if !sameMetadataKey(before.Effective, after.Effective) {
			preview.Affected = append(preview.Affected, MetadataSourceChange{track.ID, before, after})
		}
	}
	if preview.Selection.PositionID != position {
		preview.block(position, "unknown_position")
	}
	return preview
}

func (preview MetadataSourcePreview) changesDecision() bool {
	change := preview.Selection
	return preview.replaceAlbum || change.Before.Pinned != change.After.Pinned ||
		!sameMetadataKey(change.Before.Saved, change.After.Saved)
}

func metadataTagChanges(before, after map[string][]string) map[string]MetadataTagChange {
	changes := make(map[string]MetadataTagChange)
	for key, old := range before {
		if !slices.Equal(old, after[key]) {
			changes[key] = MetadataTagChange{old, append([]string{}, after[key]...)}
		}
	}
	for key, values := range after {
		if _, exists := before[key]; !exists && len(values) != 0 {
			changes[key] = MetadataTagChange{[]string{}, values}
		}
	}
	return changes
}
