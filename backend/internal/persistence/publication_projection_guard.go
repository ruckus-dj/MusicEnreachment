package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

var errPublicationProjectionChanged = errors.New("publication provider projection changed")

// ErrPublicationProjectionBusy is retained for compatibility with callers
// classifying historical projection contention. Snapshot reads do not emit it.
var ErrPublicationProjectionBusy = errors.New("publication provider projection is busy")

// A publication reads the accepted projection; it never owns those keys.
// Changes after a coherent observation remain the producer's next iteration.
func validatePublicationProjection(ctx context.Context, tx bun.Tx, evidence *musicBrainzGraphCapture) error {
	if err := evidence.validateCardWrites(ctx, tx); err != nil {
		if errors.Is(err, errMusicBrainzMergeStale) {
			return errors.Join(ErrPublicationAdmissionConflict, errPublicationProjectionChanged, err)
		}
		return err
	}
	return nil
}

func publicationProjectionArtistKeys(release catalogdb.MatchingRelease, track catalogdb.MatchingReleaseTrack, recordings []MatchingProjectionEntity) []string {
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
// Observe the relevant cards before reading them so READ COMMITTED callers
// detect a committed refresh that races the multi-statement snapshot.
func readPublicationProviderProjection(ctx context.Context, tx bun.Tx, source ProviderSource, releaseKey, trackKey string) (ProviderMatchingSnapshot, error) {
	evidence := musicBrainzGraphCapture{sourceID: source.ID}
	if err := evidence.observe(ctx, tx, "release", releaseKey); err != nil {
		return ProviderMatchingSnapshot{}, err
	}
	snapshot := ProviderMatchingSnapshot{Source: source}
	if err := readMatchingReleases(ctx, tx, source.ID, source.ProviderID, []string{releaseKey}, &snapshot.Releases); err != nil {
		return ProviderMatchingSnapshot{}, fmt.Errorf("read publication release graph: %w", err)
	}
	if len(snapshot.Releases) != 1 {
		// The caller handles missing or ambiguous graphs, but only after
		// confirming the observation, which can include absence.
		return snapshot, validatePublicationProjection(ctx, tx, &evidence)
	}
	release := &snapshot.Releases[0]
	var selected *catalogdb.MatchingReleaseTrack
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
	var position catalogdb.MatchingReleaseTrack
	if selected != nil {
		position = *selected
	}
	if position.RecordingProviderKey != "" {
		if err := evidence.observe(ctx, tx, "recording", position.RecordingProviderKey); err != nil {
			return ProviderMatchingSnapshot{}, err
		}
		if err := readPublicationProjectionEntities(ctx, tx, source, "recording", []string{position.RecordingProviderKey}, &recordings); err != nil {
			return ProviderMatchingSnapshot{}, err
		}
	}
	artists := publicationProjectionArtistKeys(*release, position, recordings)
	if len(artists) != 0 {
		if err := evidence.observe(ctx, tx, "artist", artists...); err != nil {
			return ProviderMatchingSnapshot{}, err
		}
		// Relational release credits can fall back to artist projection names.
		// Refresh those names after observing the artist dependencies.
		var confirmed []catalogdb.MatchingRelease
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
		selectedRelease.Tracks = []catalogdb.MatchingReleaseTrack{position}
		applyMatchingTrackProjections([]catalogdb.MatchingRelease{selectedRelease}, snapshot.ProjectionEntities)
		*selected = selectedRelease.Tracks[0]
	}
	return snapshot, validatePublicationProjection(ctx, tx, &evidence)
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
