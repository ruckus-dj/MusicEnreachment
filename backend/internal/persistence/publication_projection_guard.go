package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

var errPublicationProjectionChanged = errors.New("publication provider projection changed")

// ErrPublicationProjectionBusy indicates that a concurrent transaction holds a
// projection key needed to read the current publication inputs.
var ErrPublicationProjectionBusy = errors.New("publication provider projection is busy")

func publicationProjectionKey(kind, key string) string {
	return musicBrainzGraphKey(kind, key)
}

func lockPublicationProjectionRead(ctx context.Context, tx bun.Tx, providerID uuid.UUID, keys ...string) error {
	// Callers may hold a publication position, album or epoch that a
	// projection writer needs later for reconciliation. Lose the race rather
	// than waiting while holding an authority the writer needs to commit.
	if err := lockMusicBrainzGraphKeysMode(ctx, tx, providerID, true, true, keys); err != nil {
		if errors.Is(err, errMusicBrainzMergeStale) {
			err = errors.Join(ErrPublicationProjectionBusy, err)
		}
		return fmt.Errorf("guard publication provider projection: %w", errors.Join(ErrPublicationAdmissionConflict, errPublicationProjectionChanged, err))
	}
	return nil
}

func publicationProjectionArtistKeys(release MatchingRelease, track MatchingReleaseTrack, recordings []MatchingProjectionEntity) []string {
	keys := make(map[string]bool)
	add := func(artist string) {
		if artist != "" {
			keys[strings.ToLower(artist)] = true
		}
	}
	addCredits := func(raw json.RawMessage) {
		// Match the credit identifiers without requiring names or other fields
		// to be usable; tag validation and matching handle those separately.
		var entries []json.RawMessage
		if json.Unmarshal(raw, &entries) != nil {
			return
		}
		for _, entry := range entries {
			credit, _ := matchingRawObject(entry)
			artist, _ := matchingRawObject(credit["artist"])
			add(matchingJSONString(artist["id"]))
		}
	}
	addRecordingCredits := func(recording json.RawMessage) {
		fields, _ := matchingRawObject(recording)
		addCredits(fields["artist-credit"])
		for _, artist := range matchingRecordingArtistKeys(recording) {
			add(artist)
		}
	}
	addTrackCredits := func(credits *json.RawMessage, recording json.RawMessage) {
		if credits != nil {
			addCredits(*credits)
		}
		addRecordingCredits(recording)
	}
	for _, credit := range release.Credits {
		add(credit.ArtistProviderKey)
	}
	fields, _ := matchingRawObject(release.Fields)
	if hasProviderFieldEvidence(release.FieldEvidence, "artist-credit") {
		addCredits(fields["artist-credit"])
	}
	if track.ID != uuid.Nil {
		// Include both tag authority (exact accepted position) and the selected
		// track's matching evidence. Never take credits from other positions.
		if normalized := publicationNormalizedTrack(fields, release.FieldEvidence, track); normalized != nil {
			addTrackCredits(normalized.ArtistCredit, normalized.TrackRecording)
		} else if normalized, ok := matchingNormalizedTracks(release.Fields)[frozenMaterializationCoordinate(track.Medium, track.Position)]; ok &&
			strings.EqualFold(normalized.RecordingProviderKey, track.RecordingProviderKey) && matchingHasEmbeddedRecording(normalized.Recording) {
			addTrackCredits(normalized.ArtistCredit, normalized.Recording)
		}
	}
	for _, recording := range recordings {
		addRecordingCredits(recording.Fields)
	}
	return mapKeys(keys)
}

// readPublicationProviderProjection preserves the release layout for totals
// and matching, but hydrates independent recording data only for trackKey.
func readPublicationProviderProjection(ctx context.Context, tx bun.Tx, source ProviderSource, releaseKey, trackKey string, lockRows bool) (ProviderMatchingSnapshot, error) {
	if lockRows {
		if err := lockPublicationProjectionRead(ctx, tx, source.ProviderID, publicationProjectionKey("release", releaseKey)); err != nil {
			return ProviderMatchingSnapshot{}, err
		}
	}
	snapshot := ProviderMatchingSnapshot{Source: source}
	if err := readMatchingReleases(ctx, tx, source.ID, source.ProviderID, []string{releaseKey}, &snapshot.Releases); err != nil {
		return ProviderMatchingSnapshot{}, fmt.Errorf("read publication release graph: %w", err)
	}
	if len(snapshot.Releases) != 1 {
		return snapshot, nil // The caller handles missing or ambiguous release graphs.
	}
	release := &snapshot.Releases[0]
	var selected *MatchingReleaseTrack
	for i := range release.Tracks {
		track := &release.Tracks[i]
		// readMatchingReleases supplies a live recording title for matching
		// callers. Siblings here are release-owned coordinates only.
		track.RecordingTitle = ""
		if track.ID.String() == trackKey {
			selected = track
		}
	}
	var recordings []MatchingProjectionEntity
	var position MatchingReleaseTrack
	if selected != nil {
		position = *selected
	}
	if position.RecordingProviderKey != "" {
		if lockRows {
			// Guard even an absent recording projection before discovering any
			// of its artist keys. The release guard already fixes the position.
			if err := lockPublicationProjectionRead(ctx, tx, source.ProviderID, publicationProjectionKey("recording", position.RecordingProviderKey)); err != nil {
				return ProviderMatchingSnapshot{}, err
			}
		}
		if err := readPublicationProjectionEntities(ctx, tx, source, "recording", []string{position.RecordingProviderKey}, &recordings); err != nil {
			return ProviderMatchingSnapshot{}, err
		}
	}
	artists := publicationProjectionArtistKeys(*release, position, recordings)
	if lockRows && len(artists) != 0 {
		keys := make([]string, 0, len(artists))
		for _, artist := range artists {
			keys = append(keys, publicationProjectionKey("artist", artist))
		}
		if err := lockPublicationProjectionRead(ctx, tx, source.ProviderID, keys...); err != nil {
			return ProviderMatchingSnapshot{}, err
		}
		// Relational release credits can fall back to artist projection names.
		// Refresh those names now that the artist dependencies are locked.
		var confirmed []MatchingRelease
		if err := readMatchingReleases(ctx, tx, source.ID, source.ProviderID, []string{releaseKey}, &confirmed); err != nil {
			return ProviderMatchingSnapshot{}, fmt.Errorf("confirm publication release credits: %w", err)
		}
		if len(confirmed) != 1 || !slices.Equal(artists, publicationProjectionArtistKeys(confirmed[0], position, recordings)) {
			return ProviderMatchingSnapshot{}, errors.Join(ErrPublicationAdmissionConflict, errPublicationProjectionChanged)
		}
		release.Credits = confirmed[0].Credits
	}
	snapshot.ProjectionEntities = recordings
	if len(artists) != 0 {
		if err := readPublicationProjectionEntities(ctx, tx, source, "artist", artists, &snapshot.ProjectionEntities); err != nil {
			return ProviderMatchingSnapshot{}, err
		}
	}
	if selected != nil {
		selectedRelease := *release
		selectedRelease.Tracks = []MatchingReleaseTrack{position}
		applyMatchingTrackProjections([]MatchingRelease{selectedRelease}, snapshot.ProjectionEntities)
		*selected = selectedRelease.Tracks[0]
	}
	return snapshot, nil
}

func readPublicationProjectionEntities(ctx context.Context, tx bun.Tx, source ProviderSource, kind string, keys []string, result *[]MatchingProjectionEntity) error {
	var entities []MatchingProjectionEntity
	if err := tx.NewRaw(`SELECT entity_kind AS kind, provider_key, name, fields, field_evidence, raw_source, authority, fetch_order, complete
		FROM provider_source_entity WHERE provider_source_id=? AND provider_id=? AND entity_kind=? AND provider_key IN (?)
		ORDER BY provider_key`, source.ID, source.ProviderID, kind, bun.List(keys)).Scan(ctx, &entities); err != nil {
		return fmt.Errorf("read publication %s projections: %w", kind, err)
	}
	*result = append(*result, entities...)
	return nil
}
