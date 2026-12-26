package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

func loadMatchingProviderRelease(ctx context.Context, db bun.IDB, id uuid.UUID, locking bool) (*MatchingLocalRelease, error) {
	if id == uuid.Nil {
		return nil, errors.New("local provider release id is invalid")
	}
	graph, err := loadMatchingProviderReleases(ctx, db, []uuid.UUID{id}, locking)
	if err != nil {
		return nil, err
	}
	return graph.releases[id], nil
}

type matchingLocalGraph struct {
	releases                               map[uuid.UUID]*MatchingLocalRelease
	releaseKeys, artistKeys, recordingKeys map[uuid.UUID]string
}

func loadMatchingProviderReleases(ctx context.Context, db bun.IDB, ids []uuid.UUID, locking bool) (*matchingLocalGraph, error) {
	var rows []struct {
		ID                                                            uuid.UUID
		ProviderKey, Title, MediumFormat, ReleaseDate, Disambiguation string
	}
	query := `SELECT id,provider_key,title,COALESCE(metadata#>>'{edition,format}','') AS medium_format,
    metadata#>>'{edition,release_date}' AS release_date,metadata#>>'{edition,disambiguation}' AS disambiguation
		FROM provider_release WHERE id IN (?) AND provider_id=? ORDER BY id`
	if locking {
		query += ` FOR UPDATE`
	}
	if err := db.NewRaw(query, bun.List(ids), localProviderID).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	graph := &matchingLocalGraph{
		releases:      make(map[uuid.UUID]*MatchingLocalRelease),
		releaseKeys:   make(map[uuid.UUID]string),
		artistKeys:    make(map[uuid.UUID]string),
		recordingKeys: make(map[uuid.UUID]string),
	}
	if len(rows) == 0 {
		return graph, nil
	}
	selected := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		selected = append(selected, row.ID)
		graph.releaseKeys[row.ID] = row.ProviderKey
		graph.releases[row.ID] = &MatchingLocalRelease{ID: row.ID, Title: row.Title, MediumFormat: row.MediumFormat, releaseDate: row.ReleaseDate, disambiguation: row.Disambiguation,
			Artists: []MatchingLocalArtist{}, Tracks: []MatchingLocalTrack{}}
	}
	var credits []struct {
		MatchingLocalArtist
		ReleaseID   uuid.UUID
		ProviderKey string
	}
	creditQuery := `SELECT credit.release_id,artist.provider_key,credit.position,artist.provider_id,artist.id AS provider_artist_id,credit.credit_name,artist.name AS artist_name,
		COALESCE(artist.metadata->>'sort_name','') AS sort_name,credit.name_join_phrase AS join_phrase FROM provider_release_artist_credit credit
		JOIN provider_artist artist ON artist.id=credit.artist_id
		WHERE credit.provider_id=? AND credit.release_id IN (?) AND credit.present ORDER BY credit.release_id,credit.position`
	if locking {
		creditQuery += ` FOR UPDATE OF credit,artist`
	}
	if err := db.NewRaw(creditQuery, localProviderID, bun.List(selected)).Scan(ctx, &credits); err != nil {
		return nil, err
	}
	source, found, err := CatalogMusicBrainzSource(ctx, db)
	if err != nil {
		return nil, err
	}
	var artistIDs []uuid.UUID
	for _, c := range credits {
		graph.artistKeys[c.ProviderArtistID] = c.ProviderKey
		if found && c.ProviderID == source.ProviderID {
			artistIDs = append(artistIDs, c.ProviderArtistID)
		}
	}
	names := make(map[uuid.UUID]string)
	if len(artistIDs) > 0 {
		var resolved []struct {
			ID   uuid.UUID
			Name string
		}
		err := db.NewRaw(`SELECT DISTINCT ON (id) id, candidate.name FROM (
				SELECT a.id, NULLIF(e.name,'') AS name, 0 AS rank,
					COALESCE((e.field_evidence->'name'->>'fetch_order')::bigint,0) AS field_fetch_order,
					e.entity_kind,e.provider_key,0::bigint AS position
				FROM provider_artist a JOIN provider_source_entity e
				ON e.provider_id=a.provider_id AND e.provider_key=a.provider_key AND e.entity_kind='artist'
				WHERE a.id IN (?) AND e.provider_source_id=? AND e.complete=true
				UNION ALL
				SELECT a.id, NULLIF(c.value#>>'{artist,name}',''), 1,
					COALESCE((e.field_evidence->'artist-credit'->>'fetch_order')::bigint,0),
					e.entity_kind,e.provider_key,c.position
				FROM provider_artist a JOIN provider_source_entity e ON e.provider_id=a.provider_id
				CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(e.fields->'artist-credit')='array'
					THEN e.fields->'artist-credit' ELSE '[]'::jsonb END) WITH ORDINALITY c(value,position)
				WHERE a.id IN (?) AND e.provider_source_id=? AND e.entity_kind IN ('release','recording')
				AND COALESCE((e.field_evidence->'artist-credit'->>'authority')::int,0)>=3
				AND ((e.entity_kind='release' AND e.complete=true) OR
					(e.entity_kind='recording' AND jsonb_exists(e.field_evidence,'__direct_recording_lookup')))
				AND lower(c.value#>>'{artist,id}')=lower(a.provider_key)
			) candidate WHERE candidate.name IS NOT NULL
			ORDER BY id,candidate.rank,candidate.field_fetch_order DESC,candidate.entity_kind,candidate.provider_key,candidate.position`,
			bun.List(artistIDs), source.ID, bun.List(artistIDs), source.ID).Scan(ctx, &resolved)
		if err != nil {
			return nil, fmt.Errorf("resolve local matching release artist name: %w", err)
		}
		for _, row := range resolved {
			names[row.ID] = row.Name
		}
	}
	for _, c := range credits {
		if name := names[c.ProviderArtistID]; strings.TrimSpace(name) != "" {
			c.ArtistName = name
		}
		release := graph.releases[c.ReleaseID]
		release.Artists = append(release.Artists, c.MatchingLocalArtist)
	}

	var tracks []struct {
		MatchingLocalTrack
		ReleaseID   uuid.UUID
		ProviderKey string
	}
	trackQuery := `SELECT track.release_id,recording.provider_key,recording.title AS recording_title,
        track.id AS provider_track_id,track.recording_id,recording.provider_id AS recording_provider_id,track.medium+1 AS medium,track.position+1 AS position,track.displayed_number,
		CASE WHEN jsonb_typeof(track.metadata->'title_override')='string' THEN track.metadata->>'title_override' ELSE recording.title END AS title,
		CASE WHEN jsonb_typeof(track.metadata->'title_override')='string' THEN track.metadata->>'title_override' END AS title_override,
		NULLIF(track.metadata->>'duration_override_ms','')::bigint AS duration_override_ms
		FROM provider_release_track track JOIN provider_recording recording ON recording.id=track.recording_id
		WHERE track.provider_id=? AND track.release_id IN (?) AND track.present ORDER BY track.release_id,track.medium,track.position`
	if locking {
		trackQuery += ` FOR UPDATE OF track,recording`
	}
	if err := db.NewRaw(trackQuery, localProviderID, bun.List(selected)).Scan(ctx, &tracks); err != nil {
		return nil, err
	}
	if len(tracks) == 0 {
		return graph, nil
	}
	var recordingIDs []uuid.UUID
	for _, t := range tracks {
		if _, ok := graph.recordingKeys[t.RecordingID]; !ok {
			recordingIDs = append(recordingIDs, t.RecordingID)
		}
		graph.recordingKeys[t.RecordingID] = t.ProviderKey
	}
	recordings, err := loadMatchingProviderRecordingData(ctx, db, recordingIDs, locking)
	if err != nil {
		return nil, err
	}
	for _, t := range tracks {
		record := recordings[t.RecordingID]
		if record == nil {
			return nil, fmt.Errorf("read local matching recording metadata: %w", sql.ErrNoRows)
		}
		t.musicBrainz = record.musicBrainz
		t.RecordingDurationMS = record.duration
		t.creditParts = record.credits
		t.RecordingCredits = slices.DeleteFunc(slices.Clone(record.credits), func(c MatchingLocalArtist) bool { return c.ProviderArtistID == uuid.Nil })
		t.Artists = t.RecordingCredits
		release := graph.releases[t.ReleaseID]
		release.Tracks = append(release.Tracks, t.MatchingLocalTrack)
	}
	return graph, nil
}

type matchingLocalRecording struct {
	musicBrainz bool
	duration    *int64
	credits     []MatchingLocalArtist
}

type matchingLocalProjection struct {
	Code                       string
	ID, ProviderID, SourceID   uuid.UUID
	Metadata, Fields, Evidence string
}

type matchingLocalArtistRef struct {
	ProviderID uuid.UUID `json:"provider_id"`
	SourceID   uuid.UUID `json:"source_id"`
	Key        string    `json:"key"`
}

func loadMatchingProviderRecordingData(ctx context.Context, db bun.IDB, ids []uuid.UUID, locking bool) (map[uuid.UUID]*matchingLocalRecording, error) {
	// Lock only the winning projection for each distinct recording.
	projection := `SELECT provider_source_id,fields,field_evidence FROM provider_source_entity
		WHERE provider_id=r.provider_id AND provider_key=r.provider_key AND entity_kind='recording'
		AND (catalog.code<>'musicbrainz' OR jsonb_exists(field_evidence,'__direct_recording_lookup'))
		AND (jsonb_exists(field_evidence,'artist-credit') OR jsonb_exists(field_evidence,'length'))
		ORDER BY authority DESC NULLS LAST,fetch_order DESC NULLS LAST,provider_source_id LIMIT 1`
	if locking {
		projection += ` FOR SHARE`
	}
	var rows []matchingLocalProjection
	if err := db.NewRaw(`SELECT r.id,r.provider_id,catalog.code,r.metadata::text AS metadata,p.provider_source_id AS source_id,
		p.fields::text AS fields,p.field_evidence::text AS evidence FROM provider_recording r JOIN provider catalog ON catalog.id=r.provider_id
		LEFT JOIN LATERAL (`+projection+`) p ON true WHERE r.id IN (?) ORDER BY r.id`, bun.List(ids)).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read accepted local matching recording projection: %w", err)
	}
	records := make(map[uuid.UUID]*matchingLocalRecording, len(rows))
	projected := make(map[matchingLocalArtistRef][]*MatchingLocalArtist)
	localArtists := make(map[uuid.UUID][]*MatchingLocalArtist)
	for _, row := range rows {
		record, err := row.decode(projected, localArtists)
		if err != nil {
			return nil, err
		}
		record.musicBrainz = row.Code == "musicbrainz"
		records[row.ID] = record
	}
	if len(projected) > 0 {
		payload, err := json.Marshal(slices.Collect(maps.Keys(projected)))
		if err != nil {
			return nil, err
		}
		query := `SELECT a.id,a.provider_id,ref.source_id,a.provider_key,COALESCE(e.name,'') AS name
			FROM jsonb_to_recordset(?::jsonb) AS ref(provider_id uuid,source_id uuid,key text)
			JOIN provider_artist a ON a.provider_id=ref.provider_id AND a.provider_key=ref.key
			LEFT JOIN provider_source_entity e ON e.provider_source_id=ref.source_id AND e.provider_id=a.provider_id
				AND e.entity_kind='artist' AND e.provider_key=a.provider_key AND e.complete
			ORDER BY a.id`
		if locking {
			query += ` FOR SHARE OF a`
		}
		var artists []struct {
			ID, ProviderID, SourceID uuid.UUID
			ProviderKey, Name        string
		}
		if err := db.NewRaw(query, string(payload)).Scan(ctx, &artists); err != nil {
			return nil, fmt.Errorf("resolve accepted local matching recording artist: %w", err)
		}
		for _, a := range artists {
			ref := matchingLocalArtistRef{a.ProviderID, a.SourceID, a.ProviderKey}
			for _, credit := range projected[ref] {
				credit.ProviderArtistID, credit.ArtistKey = a.ID, a.ProviderKey
				if strings.TrimSpace(a.Name) != "" {
					credit.ArtistName = a.Name
				}
			}
			delete(projected, ref)
		}
		if len(projected) != 0 {
			return nil, fmt.Errorf("resolve accepted local matching recording artist: %w", sql.ErrNoRows)
		}
	}
	if len(localArtists) > 0 {
		query := `SELECT id,provider_id,provider_key,name,COALESCE(metadata->>'sort_name','') AS sort_name FROM provider_artist WHERE id IN (?) ORDER BY id`
		if locking {
			query += ` FOR UPDATE`
		}
		var artists []struct {
			ID, ProviderID              uuid.UUID
			Name, SortName, ProviderKey string
		}
		if err := db.NewRaw(query, bun.List(slices.Collect(maps.Keys(localArtists)))).Scan(ctx, &artists); err != nil {
			return nil, fmt.Errorf("resolve local matching recording artist: %w", err)
		}
		for _, a := range artists {
			for _, credit := range localArtists[a.ID] {
				credit.ArtistKey = a.ProviderKey
				credit.ProviderID, credit.ArtistName, credit.SortName = a.ProviderID, a.Name, a.SortName
			}
			delete(localArtists, a.ID)
		}
		if len(localArtists) != 0 {
			return nil, fmt.Errorf("resolve local matching recording artist: %w", sql.ErrNoRows)
		}
	}
	return records, nil
}

func (row matchingLocalProjection) decode(projected map[matchingLocalArtistRef][]*MatchingLocalArtist, localArtists map[uuid.UUID][]*MatchingLocalArtist) (*matchingLocalRecording, error) {
	if row.ProviderID != localProviderID {
		result := &matchingLocalRecording{credits: []MatchingLocalArtist{}}
		if row.SourceID == uuid.Nil {
			return result, nil
		}
		var fieldEvidence map[string]catalogdb.FieldEvidence
		var projection map[string]json.RawMessage
		if json.Unmarshal([]byte(row.Evidence), &fieldEvidence) != nil || json.Unmarshal([]byte(row.Fields), &projection) != nil || projection == nil {
			return nil, errors.New("decode accepted local matching recording projection")
		}
		if _, accepted := fieldEvidence["length"]; accepted {
			result.duration = matchingRecordingLength(json.RawMessage(row.Fields))
		}
		if _, accepted := fieldEvidence["artist-credit"]; accepted {
			var values []struct {
				Name       string          `json:"name"`
				JoinPhrase string          `json:"joinphrase"`
				Artist     json.RawMessage `json:"artist"`
			}
			if raw := projection["artist-credit"]; len(raw) > 0 {
				if err := json.Unmarshal(raw, &values); err != nil {
					return nil, fmt.Errorf("decode accepted recording artist credits: %w", err)
				}
			}
			result.credits = make([]MatchingLocalArtist, 0, len(values))
			for position, value := range values {
				var artist struct{ ID, Name string }
				if len(value.Artist) > 0 && json.Unmarshal(value.Artist, &artist) != nil {
					continue
				}
				if strings.TrimSpace(artist.Name) == "" {
					artist.Name = value.Name
				}
				result.credits = append(result.credits, MatchingLocalArtist{Position: position, ProviderID: row.ProviderID, Name: value.Name, ArtistName: artist.Name, JoinPhrase: value.JoinPhrase})
				if artist.ID == "" {
					continue
				}
				ref := matchingLocalArtistRef{row.ProviderID, row.SourceID, strings.ToLower(artist.ID)}
				projected[ref] = append(projected[ref], &result.credits[len(result.credits)-1])
			}
		}
		return result, nil
	}
	var record struct {
		DurationMS *int64 `json:"duration_ms"`
		Credits    []struct {
			ArtistID   uuid.UUID `json:"artist_id"`
			Name       string    `json:"credit_name"`
			JoinPhrase string    `json:"join_phrase"`
		} `json:"credits"`
	}
	if err := json.Unmarshal([]byte(row.Metadata), &record); err != nil {
		return nil, fmt.Errorf("decode local matching recording metadata: %w", err)
	}
	result := &matchingLocalRecording{duration: record.DurationMS}
	result.credits = make([]MatchingLocalArtist, len(record.Credits))
	for position, value := range record.Credits {
		if value.ArtistID == uuid.Nil {
			return nil, errors.New("local matching recording credit has no artist identity")
		}
		result.credits[position] = MatchingLocalArtist{Position: position, ProviderArtistID: value.ArtistID, Name: value.Name, JoinPhrase: value.JoinPhrase}
		localArtists[value.ArtistID] = append(localArtists[value.ArtistID], &result.credits[position])
	}
	return result, nil
}

func validateMatchingProviderTarget(intent MatchingLocalIntent, release MatchingLocalRelease) error {
	byID := make(map[uuid.UUID]MatchingLocalTrack, len(release.Tracks))
	for _, track := range release.Tracks {
		if track.ProviderTrackID == uuid.Nil || track.Medium < 1 || track.Position < 1 {
			return errors.New("local provider release layout is invalid")
		}
		byID[track.ProviderTrackID] = track
	}
	for _, assignment := range intent.Assignments {
		if _, ok := byID[assignment.ProviderTrackID]; !ok {
			return errors.New("local provider assignment is outside selected release layout")
		}
	}
	return nil
}
