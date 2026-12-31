package service

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// NormalizeMusicBrainzReleaseSearch converts SDK projections to the persisted
// provider graph. The raw SDK entity, rather than a re-marshalled DTO, is the
// source of unknown fields and nested ordering.
func NormalizeMusicBrainzReleaseSearch(result musicbrainz.SearchResult) (persistence.ProviderGraph, error) {
	seen := make(musicbrainz.SearchHits, len(result.Items))
	graph := persistence.ProviderGraph{}
	for _, entity := range result.Items {
		var raw map[string]json.RawMessage
		if json.Unmarshal(entity.Raw, &raw) != nil || !seen.Accept(stringField(raw, "id"), stringField(raw, "title")) {
			return persistence.ProviderGraph{}, musicbrainz.ErrInvalidResponse
		}
		if err := normalizeReleaseFields(entity.Raw, raw, &graph, true, false, 2); err != nil {
			return persistence.ProviderGraph{}, err
		}
	}
	return graph, nil
}

// NormalizeMusicBrainzArtistSearch records artist shortlist evidence and raw
// artist projections without inferring any release or recording completeness.
func NormalizeMusicBrainzArtistSearch(result musicbrainz.SearchResult) (persistence.ProviderGraph, error) {
	seen := make(musicbrainz.SearchHits, len(result.Items))
	graph := persistence.ProviderGraph{}
	for _, entity := range result.Items {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(entity.Raw, &raw); err != nil {
			return persistence.ProviderGraph{}, fmt.Errorf("decode MusicBrainz artist: %w", err)
		}
		id, name := stringField(raw, "id"), stringField(raw, "name")
		if !seen.Accept(id, name) || entity.Title != "" {
			return persistence.ProviderGraph{}, fmt.Errorf("MusicBrainz artist is missing a valid id or name")
		}
		key := strings.ToLower(id)
		graph.Artists = appendUniqueArtist(graph.Artists, persistence.ProviderArtist{
			ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:"+key)), ProviderKey: key,
			Name: name, RawSource: cloneJSON(entity.Raw),
		})
		if err := appendSourceEntity(&graph, "artist", id, name, raw, 2, false); err != nil {
			return persistence.ProviderGraph{}, err
		}
	}
	return graph, nil
}

// NormalizeMusicBrainzArtistLookup retains the direct artist card independently
// of the partial artist evidence embedded in other responses.
func NormalizeMusicBrainzArtistLookup(result musicbrainz.LookupResult) (persistence.ProviderGraph, error) {
	if err := musicbrainz.ValidateLookupPayload("artist", result.Entity.ID, result.Entity.Raw); err != nil {
		return persistence.ProviderGraph{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(result.Entity.Raw, &raw); err != nil {
		return persistence.ProviderGraph{}, fmt.Errorf("decode MusicBrainz artist: %w", err)
	}
	id, name := stringField(raw, "id"), stringField(raw, "name")
	if !validProviderMBID(id) || name == "" {
		return persistence.ProviderGraph{}, fmt.Errorf("MusicBrainz artist is missing a valid id or name")
	}
	key := strings.ToLower(id)
	graph := persistence.ProviderGraph{
		Artists: []persistence.ProviderArtist{{
			ID:          uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:"+key)),
			ProviderKey: key, Name: name, RawSource: cloneJSON(result.Entity.Raw),
		}},
	}
	if err := appendSourceEntity(&graph, "artist", id, name, raw, 3, true); err != nil {
		return persistence.ProviderGraph{}, err
	}
	return graph, nil
}

// NormalizeMusicBrainzArtistReleaseBrowse adds only sparse release summaries;
// an absent media/tracklist in a browse response is not evidence of deletion.
func NormalizeMusicBrainzArtistReleaseBrowse(result musicbrainz.SearchResult) (persistence.ProviderGraph, error) {
	graph := persistence.ProviderGraph{}
	for _, entity := range result.Items {
		if err := normalizeRelease(entity.Raw, &graph, false, false, 1); err != nil {
			return persistence.ProviderGraph{}, err
		}
	}
	return graph, nil
}

// NormalizeMusicBrainzRecordingSearch normalizes search-hit recordings and
// their deliberately partial release summaries.
func NormalizeMusicBrainzRecordingSearch(result musicbrainz.SearchResult) (persistence.ProviderGraph, error) {
	seen := make(musicbrainz.SearchHits, len(result.Items))
	graph := persistence.ProviderGraph{}
	for _, entity := range result.Items {
		if err := normalizeRecording(entity.Raw, &graph, 2, false); err != nil {
			return persistence.ProviderGraph{}, err
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(entity.Raw, &raw); err != nil {
			return persistence.ProviderGraph{}, fmt.Errorf("decode MusicBrainz recording: %w", err)
		}
		if !seen.Accept(stringField(raw, "id"), stringField(raw, "title")) {
			return persistence.ProviderGraph{}, musicbrainz.ErrInvalidResponse
		}
		var releases []json.RawMessage
		if len(raw["releases"]) > 0 && string(raw["releases"]) != "null" {
			if err := json.Unmarshal(raw["releases"], &releases); err != nil {
				return persistence.ProviderGraph{}, fmt.Errorf("decode MusicBrainz recording releases: %w", err)
			}
		}
		for _, release := range releases {
			var summary map[string]json.RawMessage
			if json.Unmarshal(release, &summary) != nil {
				return persistence.ProviderGraph{}, musicbrainz.ErrInvalidResponse
			}
			// ID-only references stay in the frozen search response for
			// discovery. They are not release cards or shared metadata.
			if summary["title"] == nil {
				if !validProviderMBID(stringField(summary, "id")) || !musicbrainz.ValidReleaseTagIDs(release) {
					return persistence.ProviderGraph{}, musicbrainz.ErrInvalidResponse
				}
				continue
			}
			if err := normalizeReleaseFields(release, summary, &graph, false, false, 1); err != nil {
				return persistence.ProviderGraph{}, err
			}
		}
	}
	return graph, nil
}

// NormalizeMusicBrainzReleaseLookup marks only the requested top-level release
// complete. Nested release summaries never become complete by implication.
func NormalizeMusicBrainzReleaseLookup(result musicbrainz.LookupResult) (persistence.ProviderGraph, error) {
	if err := musicbrainz.ValidateLookupPayload("release", result.Entity.ID, result.Entity.Raw); err != nil {
		return persistence.ProviderGraph{}, err
	}
	var graph persistence.ProviderGraph
	if err := normalizeRelease(result.Entity.Raw, &graph, true, true, 3); err != nil {
		return persistence.ProviderGraph{}, err
	}
	graph.Complete = true
	return graph, nil
}

// NormalizeMusicBrainzRecordingLookup stores the directly observed recording.
// Embedded releases contribute identities, not release cards.
func NormalizeMusicBrainzRecordingLookup(result musicbrainz.LookupResult) (persistence.ProviderGraph, error) {
	if err := musicbrainz.ValidateLookupPayload("recording", result.Entity.ID, result.Entity.Raw); err != nil {
		return persistence.ProviderGraph{}, err
	}
	var graph persistence.ProviderGraph
	if err := normalizeRecording(result.Entity.Raw, &graph, 3, true); err != nil {
		return persistence.ProviderGraph{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(result.Entity.Raw, &raw); err != nil {
		return persistence.ProviderGraph{}, fmt.Errorf("decode MusicBrainz recording: %w", err)
	}
	var releases []json.RawMessage
	if len(raw["releases"]) > 0 && string(raw["releases"]) != "null" {
		if err := json.Unmarshal(raw["releases"], &releases); err != nil {
			return persistence.ProviderGraph{}, fmt.Errorf("decode MusicBrainz recording releases: %w", err)
		}
	}
	for _, release := range releases {
		var summary map[string]json.RawMessage
		if err := json.Unmarshal(release, &summary); err != nil {
			return persistence.ProviderGraph{}, fmt.Errorf("decode MusicBrainz release: %w", err)
		}
		id := stringField(summary, "id")
		if !validProviderMBID(id) {
			return persistence.ProviderGraph{}, fmt.Errorf("MusicBrainz release is missing a valid id")
		}
		key := strings.ToLower(id)
		graph.Releases = appendUniqueRelease(graph.Releases, persistence.ProviderRelease{
			ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+key)), ProviderKey: key,
		})
	}
	return graph, nil
}

func normalizeRelease(data json.RawMessage, graph *persistence.ProviderGraph, withTracks, complete bool, authority int) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("decode MusicBrainz release: %w", err)
	}
	return normalizeReleaseFields(data, raw, graph, withTracks, complete, authority)
}

func normalizeReleaseFields(data json.RawMessage, raw map[string]json.RawMessage, graph *persistence.ProviderGraph, withTracks, complete bool, authority int) error {
	id, title := stringField(raw, "id"), stringField(raw, "title")
	if !validProviderMBID(id) || title == "" {
		return fmt.Errorf("MusicBrainz release is missing a valid id or title")
	}
	if !complete && !musicbrainz.ValidReleaseTagIDs(data) {
		return musicbrainz.ErrInvalidResponse
	}
	title = domain.ReleaseTitle(title, stringField(raw, "disambiguation"))
	// Credits are one ordered observation. At equal authority keep the first
	// present list; a sparse summary must not replace its raw source or edges.
	credit, present := raw["artist-credit"]
	acceptCredits := present && string(credit) != "null"
	var previousRaw json.RawMessage
	existingRelease := false
	for _, entity := range graph.Entities {
		if entity.Kind == "release" && entity.ProviderKey == strings.ToLower(id) {
			existingRelease = true
			if evidence, exists := entity.FieldEvidence["artist-credit"]; exists {
				previousRaw = cloneJSON(entity.RawSource)
				acceptCredits = acceptCredits && authority > evidence.Authority
			}
			break
		}
	}
	mergeRaw := raw
	if !acceptCredits && present {
		mergeRaw = make(map[string]json.RawMessage, len(raw))
		for key, value := range raw {
			if key != "artist-credit" {
				mergeRaw[key] = value
			}
		}
	}
	graph.Releases = appendUniqueRelease(graph.Releases, persistence.ProviderRelease{
		ID:          uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+strings.ToLower(id))),
		ProviderKey: strings.ToLower(id), Title: title, RawSource: cloneJSON(data),
	})
	if err := appendSourceEntity(graph, "release", id, title, mergeRaw, authority, complete); err != nil {
		return err
	}
	for index := range graph.Entities {
		entity := &graph.Entities[index]
		if entity.Kind == "release" && entity.ProviderKey == strings.ToLower(id) {
			if acceptCredits || !existingRelease {
				entity.RawSource = cloneJSON(data)
			} else if previousRaw != nil {
				entity.RawSource = previousRaw
			}
			break
		}
	}
	if acceptCredits {
		for index := range graph.Releases {
			if graph.Releases[index].ProviderKey == strings.ToLower(id) {
				graph.Releases[index].RawSource = cloneJSON(data)
				break
			}
		}
		if err := normalizeCredits(id, credit, graph); err != nil {
			return err
		}
	}
	if !withTracks {
		return setReleaseRelations(graph, id, mergeRaw, authority)
	}
	var media []json.RawMessage
	if len(raw["media"]) == 0 || string(raw["media"]) == "null" {
		return setReleaseRelations(graph, id, mergeRaw, authority)
	}
	if err := json.Unmarshal(raw["media"], &media); err != nil {
		return fmt.Errorf("decode MusicBrainz release media: %w", err)
	}
	normalizedTracks := make([]persistence.ProviderNormalizedTrack, 0)
	trackCollectionComplete := true
	mediaReordered := false
	for mediumIndex, medium := range media {
		var mediumRaw map[string]json.RawMessage
		if err := json.Unmarshal(medium, &mediumRaw); err != nil {
			return fmt.Errorf("decode MusicBrainz medium: %w", err)
		}
		var tracks []json.RawMessage
		if len(mediumRaw["tracks"]) == 0 || string(mediumRaw["tracks"]) == "null" {
			var count *int
			if !complete || json.Unmarshal(mediumRaw["track-count"], &count) != nil || count == nil || *count != 0 {
				trackCollectionComplete = false
			}
		} else if err := json.Unmarshal(mediumRaw["tracks"], &tracks); err != nil {
			return fmt.Errorf("decode MusicBrainz tracks: %w", err)
		}
		hasPregap := len(mediumRaw["pregap"]) > 0 && string(mediumRaw["pregap"]) != "null"
		if hasPregap {
			tracks = append([]json.RawMessage{mediumRaw["pregap"]}, tracks...)
		}
		type orderedTrack struct {
			raw      map[string]json.RawMessage
			position *int
			index    int
		}
		ordered := make([]orderedTrack, len(tracks))
		allPositions := true
		for i, track := range tracks {
			entry := &ordered[i]
			entry.index = i
			if err := json.Unmarshal(track, &entry.raw); err != nil {
				return fmt.Errorf("decode MusicBrainz track: %w", err)
			}
			if value := entry.raw["position"]; len(value) != 0 {
				if err := json.Unmarshal(value, &entry.position); err != nil ||
					entry.position != nil && *entry.position < 0 {
					return fmt.Errorf("invalid MusicBrainz track position")
				}
			}
			allPositions = allPositions && entry.position != nil
		}
		// Direct lookups carry unique positions. A sparse search result may
		// omit them; do not interleave guessed positions with known ones.
		mainTracks := ordered
		if hasPregap {
			mainTracks = ordered[1:]
		}
		less := func(i, j int) bool {
			return *mainTracks[i].position < *mainTracks[j].position
		}
		if allPositions && !sort.SliceIsSorted(mainTracks, less) {
			sort.SliceStable(mainTracks, less)
			// Slot-based consumers of the accepted media must see the same
			// order as normalized_tracks. Keep the wire payload untouched.
			sorted := make([]json.RawMessage, len(mainTracks))
			for i, entry := range mainTracks {
				sorted[i] = tracks[entry.index]
			}
			var err error
			mediumRaw["tracks"], err = json.Marshal(sorted)
			if err != nil {
				return err
			}
			media[mediumIndex], err = json.Marshal(mediumRaw)
			if err != nil {
				return err
			}
			mediaReordered = true
		}
		for trackIndex, entry := range ordered {
			trackRaw := entry.raw
			recordingRaw := trackRaw["recording"]
			var recording map[string]json.RawMessage
			if len(recordingRaw) == 0 || string(recordingRaw) == "null" || json.Unmarshal(recordingRaw, &recording) != nil {
				return fmt.Errorf("MusicBrainz track is missing recording")
			}
			// The recording is embedded in a release response rather than observed
			// directly, so it contributes release-position evidence and an identity
			// row, not provider-wide recording details.
			if err := normalizeRecording(recordingRaw, graph, authority, false); err != nil {
				return err
			}
			recordingID := stringField(recording, "id")
			displayed := stringField(trackRaw, "number")
			if displayed == "" {
				number := trackIndex + 1
				if hasPregap {
					number = trackIndex
				}
				if entry.position != nil {
					number = *entry.position
				}
				displayed = strconv.Itoa(number)
			}
			trackMBID := stringField(trackRaw, "id")
			trackKey := fmt.Sprintf("musicbrainz:track:%s:%d:%d:%s", strings.ToLower(id), mediumIndex, trackIndex, strings.ToLower(recordingID))
			trackID := uuid.NewSHA1(uuid.NameSpaceURL, []byte(trackKey))
			if validProviderMBID(trackMBID) {
				trackID = musicbrainz.ReleaseTrackID(id, trackMBID)
			}
			normalizedTrack := persistence.ProviderReleaseTrack{
				ID: trackID, ReleaseID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+strings.ToLower(id))),
				RecordingID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+strings.ToLower(recordingID))),
				Medium:      mediumIndex, Position: trackIndex, DisplayedNumber: displayed,
				RecordingProviderKey: strings.ToLower(recordingID), LengthMS: musicBrainzTrackLength(trackRaw["length"]),
			}
			var trackArtistCredit *json.RawMessage
			if value, present := trackRaw["artist-credit"]; present {
				copy := cloneJSON(value)
				trackArtistCredit = &copy
				if err := appendArtistIdentities(value, graph); err != nil {
					return err
				}
			}
			normalizedTracks = append(normalizedTracks, persistence.ProviderNormalizedTrack{
				MusicBrainzPosition: entry.position,
				ID:                  trackID, RecordingID: normalizedTrack.RecordingID, Medium: mediumIndex, Position: trackIndex,
				DisplayedNumber: displayed, RecordingProviderKey: strings.ToLower(recordingID), LengthMS: normalizedTrack.LengthMS,
				Title: stringField(trackRaw, "title"), ArtistCredit: trackArtistCredit,
				TrackRecording: cloneJSON(recordingRaw),
			})
			foundTrack := false
			for index := range graph.Tracks {
				if graph.Tracks[index].ID == trackID {
					graph.Tracks[index] = normalizedTrack
					foundTrack = true
					break
				}
			}
			if !foundTrack {
				graph.Tracks = append(graph.Tracks, normalizedTrack)
			}
		}
	}
	if err := setReleaseRelations(graph, id, mergeRaw, authority); err != nil {
		return err
	}
	if trackCollectionComplete {
		if !mediaReordered {
			media = nil
		}
		if err := setNormalizedReleaseTracks(graph, id, normalizedTracks, authority, media); err != nil {
			return err
		}
	}
	return nil
}

func setNormalizedReleaseTracks(
	graph *persistence.ProviderGraph,
	releaseID string,
	tracks []persistence.ProviderNormalizedTrack,
	authority int,
	reorderedMedia []json.RawMessage,
) error {
	for index := range graph.Entities {
		entity := &graph.Entities[index]
		if entity.Kind != "release" || entity.ProviderKey != strings.ToLower(releaseID) {
			continue
		}
		if !fieldEvidenceWins(entity.FieldEvidence["normalized_tracks"], authority) {
			return nil
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entity.Fields, &fields); err != nil {
			return err
		}
		encoded, err := json.Marshal(tracks)
		if err != nil {
			return fmt.Errorf("encode MusicBrainz normalized tracks: %w", err)
		}
		encoded, err = canonicalMusicBrainzField(encoded)
		if err != nil {
			return fmt.Errorf("canonicalize MusicBrainz normalized tracks: %w", err)
		}
		fields["normalized_tracks"] = encoded
		if reorderedMedia != nil {
			fields["media"], err = json.Marshal(reorderedMedia)
			if err != nil {
				return err
			}
		}
		entity.Fields, err = json.Marshal(fields)
		if err != nil {
			return err
		}
		if entity.FieldEvidence == nil {
			entity.FieldEvidence = make(map[string]catalogdb.FieldEvidence)
		}
		entity.FieldEvidence["normalized_tracks"] = catalogdb.FieldEvidence{Authority: authority}
		return nil
	}
	return fmt.Errorf("normalized MusicBrainz release entity is missing")
}

func normalizeBrowsedRecording(item musicbrainz.BrowsedRecording) (persistence.ProviderGraph, error) {
	var graph persistence.ProviderGraph
	proof := &catalogdb.RecordingBrowseEvidence{
		ReleaseID: item.ReleaseID, Offset: item.Offset, Index: item.Index, Count: item.Count,
	}
	err := normalizeRecordingCard(item.Raw, &graph, 3, true, proof)
	return graph, err
}

// Embedded and search recordings contribute only identities. Browse cards
// enter through normalizeBrowsedRecording with their own evidence.
func normalizeRecording(data json.RawMessage, graph *persistence.ProviderGraph, authority int, direct bool) error {
	return normalizeRecordingCard(data, graph, authority, direct, nil)
}

func normalizeRecordingCard(data json.RawMessage, graph *persistence.ProviderGraph, authority int, card bool, proof *catalogdb.RecordingBrowseEvidence) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("decode MusicBrainz recording: %w", err)
	}
	id, title := stringField(raw, "id"), stringField(raw, "title")
	if !validProviderMBID(id) || (card && title == "") {
		return fmt.Errorf("MusicBrainz recording is missing a valid id or title")
	}
	recording := persistence.ProviderRecording{
		ID:          uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+strings.ToLower(id))),
		ProviderKey: strings.ToLower(id),
	}
	if card {
		recording.Title = title
		recording.RawSource = cloneJSON(data)
		if proof != nil {
			delete(raw, "releases")
		}
		if err := appendSourceEntity(graph, "recording", id, title, raw, authority, false); err != nil {
			return err
		}
		for i := range graph.Entities {
			entity := &graph.Entities[i]
			if entity.Kind == "recording" && entity.ProviderKey == recording.ProviderKey {
				marker := persistence.DirectRecordingLookupEvidence
				if proof != nil {
					marker = persistence.RecordingBrowseEvidence
					entity.RawSource = cloneJSON(data)
				}
				entity.FieldEvidence[marker] = catalogdb.FieldEvidence{Authority: authority, Browse: proof}
				break
			}
		}
	}
	graph.Recordings = appendUniqueRecording(graph.Recordings, recording)
	return appendArtistIdentities(raw["artist-credit"], graph)
}

func appendSourceEntity(graph *persistence.ProviderGraph, kind, id, name string, raw map[string]json.RawMessage, authority int, complete bool) error {
	fields := make(map[string]json.RawMessage, len(raw))
	for key, value := range raw {
		if key == "id" {
			continue
		}
		if key == "genres" {
			if _, err := musicbrainz.DecodeGenres(value); err != nil {
				if authority == 3 {
					return err
				}
				// Sparse search data remains in RawSource, without field evidence.
				continue
			}
		}
		canonical, err := canonicalMusicBrainzField(value)
		if err != nil {
			return fmt.Errorf("canonicalize MusicBrainz %s field %s: %w", kind, key, err)
		}
		// Genres and ISRCs are sets of independent identifiers/observations,
		// unlike credits, tracklists, and label/catalog pairs.
		if key == "genres" || key == "isrcs" {
			canonical, err = canonicalMusicBrainzUnorderedArray(canonical)
			if err != nil {
				return fmt.Errorf("canonicalize MusicBrainz %s field %s: %w", kind, key, err)
			}
		}
		fields[key] = canonical
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("encode MusicBrainz %s fields: %w", kind, err)
	}
	rawBytes, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("encode MusicBrainz %s source: %w", kind, err)
	}
	key := strings.ToLower(id)
	for index := range graph.Entities {
		entity := &graph.Entities[index]
		if entity.Kind != kind || entity.ProviderKey != key {
			continue
		}
		var previous map[string]json.RawMessage
		if err := json.Unmarshal(entity.Fields, &previous); err != nil {
			return err
		}
		if entity.FieldEvidence == nil {
			entity.FieldEvidence = make(map[string]catalogdb.FieldEvidence)
		}
		for field, value := range fields {
			if fieldEvidenceWins(entity.FieldEvidence[field], authority) {
				previous[field] = value
				entity.FieldEvidence[field] = catalogdb.FieldEvidence{Authority: authority}
			}
		}
		entity.Fields, err = json.Marshal(previous)
		if err != nil {
			return err
		}
		if fieldEvidenceWins(entity.FieldEvidence["name"], authority) {
			entity.Name = name
			entity.FieldEvidence["name"] = catalogdb.FieldEvidence{Authority: authority}
		}
		if authority > entity.Authority {
			entity.Authority = authority
			entity.RawSource = cloneJSON(rawBytes)
		}
		entity.Complete = entity.Complete || complete
		return nil
	}
	evidence := make(map[string]catalogdb.FieldEvidence, len(fields)+1)
	for field := range fields {
		evidence[field] = catalogdb.FieldEvidence{Authority: authority}
	}
	evidence["name"] = catalogdb.FieldEvidence{Authority: authority}
	graph.Entities = append(graph.Entities, persistence.ProviderSourceEntity{
		Kind: kind, ProviderKey: key, Name: name, Fields: encoded, RawSource: rawBytes, Authority: authority, FieldEvidence: evidence, Complete: complete,
	})
	return nil
}

func fieldEvidenceWins(previous catalogdb.FieldEvidence, authority int) bool {
	return authority >= previous.Authority
}

func normalizeCredits(releaseID string, rawCredits json.RawMessage, graph *persistence.ProviderGraph) error {
	if len(rawCredits) == 0 || string(rawCredits) == "null" {
		return nil
	}
	var credits []json.RawMessage
	if err := json.Unmarshal(rawCredits, &credits); err != nil {
		return fmt.Errorf("decode MusicBrainz artist credits: %w", err)
	}
	releaseUUID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+strings.ToLower(releaseID)))
	retained := graph.Credits[:0]
	for _, credit := range graph.Credits {
		if credit.ReleaseID != releaseUUID {
			retained = append(retained, credit)
		}
	}
	graph.Credits = retained
	for position, item := range credits {
		var credit map[string]json.RawMessage
		if err := json.Unmarshal(item, &credit); err != nil {
			return fmt.Errorf("decode MusicBrainz artist credit: %w", err)
		}
		var artist map[string]json.RawMessage
		if len(credit["artist"]) == 0 || json.Unmarshal(credit["artist"], &artist) != nil {
			continue // Preserve non-artist credit text in release RawSource.
		}
		id := stringField(artist, "id")
		name := stringField(artist, "name")
		if !validProviderMBID(id) {
			continue
		}
		artistKey := strings.ToLower(id)
		artistID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:"+artistKey))
		graph.Artists = appendUniqueArtist(graph.Artists, persistence.ProviderArtist{ID: artistID, ProviderKey: artistKey})
		creditName := stringField(credit, "name")
		if creditName == "" {
			creditName = name
		}
		normalizedCredit := persistence.ProviderReleaseArtistCredit{
			ReleaseID: releaseUUID,
			Position:  position, ArtistID: artistID, Name: creditName, NameJoinPhrase: stringField(credit, "joinphrase"),
		}
		graph.Credits = append(graph.Credits, normalizedCredit)
	}
	return nil
}

// appendArtistIdentities keeps credit-derived artist identities without
// projecting partial nested artist objects into the accepted artist card.
func appendArtistIdentities(rawCredits json.RawMessage, graph *persistence.ProviderGraph) error {
	if len(rawCredits) == 0 || string(rawCredits) == "null" {
		return nil
	}
	var credits []json.RawMessage
	if err := json.Unmarshal(rawCredits, &credits); err != nil {
		return fmt.Errorf("decode MusicBrainz artist credits: %w", err)
	}
	for _, item := range credits {
		var credit map[string]json.RawMessage
		if err := json.Unmarshal(item, &credit); err != nil {
			return fmt.Errorf("decode MusicBrainz artist credit: %w", err)
		}
		var artist map[string]json.RawMessage
		if len(credit["artist"]) == 0 || json.Unmarshal(credit["artist"], &artist) != nil {
			continue
		}
		id := stringField(artist, "id")
		if !validProviderMBID(id) {
			continue
		}
		artistKey := strings.ToLower(id)
		// Credit objects are partial artist observations. Keep only the identity
		// so relations can resolve it; the dedicated artist endpoints own the
		// accepted artist projection and raw source.
		graph.Artists = appendUniqueArtist(graph.Artists, persistence.ProviderArtist{
			ID:          uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:"+artistKey)),
			ProviderKey: artistKey,
		})
	}
	return nil
}

func setReleaseRelations(graph *persistence.ProviderGraph, releaseID string, raw map[string]json.RawMessage, authority int) error {
	providerKey := strings.ToLower(releaseID)
	var target *persistence.ProviderSourceEntity
	for index := range graph.Entities {
		if graph.Entities[index].Kind == "release" && graph.Entities[index].ProviderKey == providerKey {
			target = &graph.Entities[index]
			break
		}
	}
	if target == nil {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(target.Fields, &fields); err != nil {
		return err
	}
	releaseUUID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+providerKey))
	if _, present := raw["artist-credit"]; present && string(raw["artist-credit"]) != "null" {
		credits := make([]map[string]any, 0)
		for _, credit := range graph.Credits {
			if credit.ReleaseID == releaseUUID {
				credits = append(credits, map[string]any{"position": credit.Position, "artist_id": credit.ArtistID, "join_phrase": credit.NameJoinPhrase})
			}
		}
		encoded, err := json.Marshal(credits)
		if err != nil {
			return err
		}
		if fieldEvidenceWins(target.FieldEvidence["normalized_artist_credits"], authority) {
			fields["normalized_artist_credits"] = encoded
			target.FieldEvidence["normalized_artist_credits"] = catalogdb.FieldEvidence{Authority: authority}
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	target.Fields = encoded
	return nil
}

func stringField(raw map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(raw[key], &value)
	return value
}

func musicBrainzTrackLength(raw json.RawMessage) *int64 {
	var length *int64
	if len(raw) == 0 || json.Unmarshal(raw, &length) != nil || length == nil || *length < 0 {
		return nil
	}
	return length
}

func cloneJSON(value json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), value...)
}

// canonicalMusicBrainzField orders object keys recursively while leaving array
// order and JSON number tokens intact. The response payload is not rewritten.
func canonicalMusicBrainzField(value json.RawMessage) (json.RawMessage, error) {
	decoder := json.NewDecoder(strings.NewReader(string(value)))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	return json.Marshal(decoded)
}

func canonicalMusicBrainzUnorderedArray(value json.RawMessage) (json.RawMessage, error) {
	if len(value) == 0 || value[0] != '[' {
		return value, nil
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(value, &elements); err != nil {
		return nil, err
	}
	sort.Slice(elements, func(i, j int) bool { return string(elements[i]) < string(elements[j]) })
	return json.Marshal(elements)
}

func appendUniqueArtist(values []persistence.ProviderArtist, value persistence.ProviderArtist) []persistence.ProviderArtist {
	for _, existing := range values {
		if existing.ProviderKey == value.ProviderKey {
			return values
		}
	}
	return append(values, value)
}

func appendUniqueRelease(values []persistence.ProviderRelease, value persistence.ProviderRelease) []persistence.ProviderRelease {
	for _, existing := range values {
		if existing.ProviderKey == value.ProviderKey {
			return values
		}
	}
	return append(values, value)
}

func appendUniqueRecording(values []persistence.ProviderRecording, value persistence.ProviderRecording) []persistence.ProviderRecording {
	for _, existing := range values {
		if existing.ProviderKey == value.ProviderKey {
			return values
		}
	}
	return append(values, value)
}
