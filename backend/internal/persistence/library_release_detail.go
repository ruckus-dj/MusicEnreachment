package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

var ErrLibraryReleaseNotFound = errors.New("library release not found")
var ErrMusicBrainzReleaseBindingChanged = errors.New("MusicBrainz release binding changed")

type LibraryReleaseDetail struct {
	ID                      uuid.UUID
	Title                   string
	CanRefreshMusicBrainz   bool
	Metadata                json.RawMessage
	MetadataVersion         int
	MetadataRevision        int64
	PrimaryArtistID         *uuid.UUID
	PrimaryArtistCandidates []uuid.UUID
	PrimaryArtistMBIDs      map[uuid.UUID]*uuid.UUID
	Artists                 []LibraryArtistCredit
	Media                   []LibraryReleaseMediumDetail
	Tracks                  []LibraryReleaseTrackDetail
	ProviderLinks           []LibraryCatalogProviderLink
	// AudioCandidates carries the current source locations for the caller's
	// read-only filesystem availability observation. Root paths and mtime
	// precision stay inside the read model and are never exposed by the API.
	AudioCandidates []LibraryCatalogAudioCandidate
}

type LibraryReleaseMediumDetail struct {
	ID     uuid.UUID
	Medium int
	Title  string
	Format string
}

type LibraryArtistCredit struct {
	ArtistID   uuid.UUID
	ArtistName *string
	CreditName string
	JoinPhrase string
	Role       string
}

type LibraryReleaseTrackDetail struct {
	ID                        uuid.UUID
	LocalTrackID              uuid.UUID
	RecordingID               *uuid.UUID
	MediumID                  uuid.UUID
	Medium                    int
	Position                  int
	DurationMS                sql.NullInt64
	RecordingTitle            *string
	DisplayedNumber           string
	Title                     string
	Metadata                  json.RawMessage
	MetadataVersion           int
	MetadataRevision          int64
	TrackMetadataRevision     int64
	RecordingMetadataRevision *int64
	PrimaryArtistID           *uuid.UUID
	PrimaryArtistCandidates   []uuid.UUID
	PrimaryArtistMBIDs        map[uuid.UUID]*uuid.UUID
	Artists                   []LibraryArtistCredit
	Sources                   []LibraryTrackSourceDetail
	Publication               *LibraryPositionPublication
	RecordingProviderLinks    []LibraryCatalogProviderLink
}

type LibraryPositionPublication struct {
	RelativePath       string
	Generation         uuid.UUID
	ValidatedAt        string
	MatchingConfidence *float64
	ActualAudio        json.RawMessage
}

type LibraryTrackSourceDetail struct {
	MediaVariantID uuid.UUID
	Selected       bool
	Compatible     bool
	DecisionMethod string
	PolicyVersion  *string
	Metadata       json.RawMessage
	Locations      []LibrarySourceLocationDetail
}

type LibrarySourceLocationDetail struct {
	RootID       uuid.UUID
	LocationID   uuid.UUID
	RelativePath string
	SizeBytes    int64
	Mtime        sql.NullTime
	ProbeStatus  string
	RootStatus   string
	// RootConfiguredPath and RootInventoryPath are internal observation
	// candidates. They are never mapped to the API.
	RootConfiguredPath string
	RootInventoryPath  string
	// MTimeNS is the inventory mtime at nanosecond precision. The filesystem
	// observation compares it with a truncated current mtime.
	MTimeNS int64 `bun:"mtime_ns"`
	// Observation is the successful probe result of the fresh work item that
	// currently binds this exact inventory location. A canonical identity
	// variant is not a substitute: only success_probe_variant_id proves the
	// selected source's audio facts.
	Observation json.RawMessage `bun:"observation_json"`
}

type LibraryRepository struct {
	db bun.IDB
}

func NewLibraryRepository(db *bun.DB) *LibraryRepository {
	return &LibraryRepository{db: db}
}

func (repository *LibraryRepository) ReadMusicBrainzReleaseBinding(ctx context.Context, releaseID uuid.UUID) (string, error) {
	var id uuid.UUID
	if err := repository.db.NewRaw(`SELECT id FROM local_release WHERE id=?`, releaseID).Scan(ctx, &id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("read MusicBrainz release binding: %w", ErrLibraryReleaseNotFound)
		}
		return "", fmt.Errorf("read MusicBrainz release binding: %w", err)
	}
	mbid, err := musicBrainzReleaseBinding(ctx, repository.db, releaseID)
	if err != nil {
		return "", fmt.Errorf("read MusicBrainz release binding: %w", err)
	}
	return mbid, nil
}

// ValidateMusicBrainzReleaseBindingTx serializes admission against binding
// changes and confirms that the exact MBID prepared by the service is current.
func (repository *SetupManagerRepository) ValidateMusicBrainzReleaseBindingTx(ctx context.Context, tx bun.Tx, expected MusicBrainzReleaseBinding) error {
	var localID uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM local_release WHERE id=? FOR UPDATE`, expected.LocalReleaseID).Scan(ctx, &localID); err != nil {
		return fmt.Errorf("validate MusicBrainz release binding: %w: %v", ErrMusicBrainzReleaseBindingChanged, err)
	}
	var key string
	if err := tx.NewRaw(`SELECT provider_release.provider_key
		FROM provider_local_release binding
		JOIN provider ON provider.id=binding.provider_id AND provider.code='musicbrainz'
		JOIN provider_release ON provider_release.provider_id=binding.provider_id AND provider_release.id=binding.provider_release_id
		WHERE binding.local_release_id=? FOR UPDATE OF binding,provider_release`, expected.LocalReleaseID).Scan(ctx, &key); err != nil {
		return fmt.Errorf("validate MusicBrainz release binding: %w: %v", ErrMusicBrainzReleaseBindingChanged, err)
	}
	mbid, err := uuid.Parse(key)
	if err != nil || !strings.EqualFold(key, mbid.String()) || !strings.EqualFold(mbid.String(), expected.MBID) {
		return fmt.Errorf("validate MusicBrainz release binding: %w", ErrMusicBrainzReleaseBindingChanged)
	}
	return nil
}

// ReadReleaseDetail reads all local release detail in one read-only snapshot.
// Related rows are batch-loaded so releases with many positions do not cause
// per-track queries.
func (repository *LibraryRepository) ReadReleaseDetail(ctx context.Context, id uuid.UUID) (*LibraryReleaseDetail, error) {
	detail := new(LibraryReleaseDetail)
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		result := new(LibraryReleaseDetail)
		err := tx.NewRaw(`SELECT id,title,metadata,metadata_version,metadata_revision,primary_artist_id FROM local_release WHERE id=?`, id).
			Scan(ctx, &result.ID, &result.Title, &result.Metadata, &result.MetadataVersion, &result.MetadataRevision, &result.PrimaryArtistID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read library release: %w", ErrLibraryReleaseNotFound)
		}
		if err != nil {
			return fmt.Errorf("read library release: %w", err)
		}
		mbid, bindingErr := musicBrainzReleaseBinding(ctx, tx, id)
		if bindingErr != nil {
			return fmt.Errorf("read library MusicBrainz release binding: %w", bindingErr)
		}
		result.CanRefreshMusicBrainz = mbid != ""
		result.ProviderLinks, err = readProviderReleaseLinks(ctx, tx, id)
		if err != nil {
			return err
		}
		result.Media = make([]LibraryReleaseMediumDetail, 0)
		if err := tx.NewRaw(`SELECT id,medium,title,format FROM release_medium WHERE release_id=? ORDER BY medium`, id).Scan(ctx, &result.Media); err != nil {
			return fmt.Errorf("read library release media: %w", err)
		}

		result.Artists = make([]LibraryArtistCredit, 0)
		if err := tx.NewRaw(`SELECT credit.artist_id,artist.name AS artist_name,credit.name AS credit_name,credit.name_join_phrase AS join_phrase,credit.role
				FROM release_artist credit LEFT JOIN local_artist artist ON artist.id=credit.artist_id
				WHERE credit.release_id=? ORDER BY credit.position`, id).
			Scan(ctx, &result.Artists); err != nil {
			return fmt.Errorf("read library release artists: %w", err)
		}
		if err := tx.NewRaw(`SELECT DISTINCT artist_id FROM release_artist WHERE release_id=? ORDER BY artist_id`, id).Scan(ctx, &result.PrimaryArtistCandidates); err != nil {
			return fmt.Errorf("read library release primary artist candidates: %w", err)
		}

		result.Tracks = make([]LibraryReleaseTrackDetail, 0)
		if err := tx.NewRaw(`SELECT rt.id,rt.track_id AS local_track_id,rt.recording_id,rtm.id AS medium_id,rt.medium,rt.position,rt.duration_ms,recording.title AS recording_title,rt.displayed_number,
				track.title,track.metadata,track.metadata_version,rt.metadata_revision,track.metadata_revision AS track_metadata_revision,
				recording.metadata_revision AS recording_metadata_revision,rt.primary_artist_id
				FROM release_track rt JOIN release_medium rtm ON rtm.release_id=rt.release_id AND rtm.medium=rt.medium
				JOIN local_track track ON track.id=rt.track_id LEFT JOIN local_recording recording ON recording.id=rt.recording_id
			WHERE rt.release_id=? ORDER BY rt.medium,rt.position`, id).Scan(ctx, &result.Tracks); err != nil {
			return fmt.Errorf("read library release tracks: %w", err)
		}
		if len(result.Tracks) == 0 {
			result.PrimaryArtistMBIDs, err = loadMusicBrainzArtistMBIDs(ctx, tx, result.PrimaryArtistCandidates)
			if err != nil {
				return fmt.Errorf("read library primary artist identities: %w", err)
			}
			*detail = *result
			return nil
		}
		trackIDs := make([]uuid.UUID, 0, len(result.Tracks))
		recordingIDs := make([]uuid.UUID, 0, len(result.Tracks))
		for i := range result.Tracks {
			trackIDs = append(trackIDs, result.Tracks[i].LocalTrackID)
			result.Tracks[i].Medium++
			result.Tracks[i].Position++
			result.Tracks[i].Artists = make([]LibraryArtistCredit, 0)
			result.Tracks[i].Sources = make([]LibraryTrackSourceDetail, 0)
			result.Tracks[i].RecordingProviderLinks = make([]LibraryCatalogProviderLink, 0)
			if result.Tracks[i].RecordingID != nil {
				recordingIDs = append(recordingIDs, *result.Tracks[i].RecordingID)
			}
		}
		recordingLinks, err := readProviderRecordingLinksBatch(ctx, tx, recordingIDs)
		if err != nil {
			return err
		}
		for i := range result.Tracks {
			if recordingID := result.Tracks[i].RecordingID; recordingID != nil {
				result.Tracks[i].RecordingProviderLinks = append(result.Tracks[i].RecordingProviderLinks, recordingLinks[*recordingID]...)
			}
		}
		positionIndex := make(map[uuid.UUID]int, len(result.Tracks))
		for i := range result.Tracks {
			positionIndex[result.Tracks[i].ID] = i
		}
		var publications []struct {
			PositionID         uuid.UUID       `bun:"position_id"`
			RelativePath       string          `bun:"relative_path"`
			Generation         uuid.UUID       `bun:"generation"`
			ValidatedAt        string          `bun:"validated_at"`
			MatchingConfidence *float64        `bun:"matching_confidence"`
			ActualAudio        json.RawMessage `bun:"actual_audio"`
		}
		if err := tx.NewRaw(`SELECT tp.position_id,tp.relative_path,tp.generation,tp.validated_at::text,tp.matching_confidence,tp.actual_audio
			FROM track_publication tp JOIN release_track rt ON rt.id=tp.position_id WHERE rt.release_id=?`, id).Scan(ctx, &publications); err != nil {
			return fmt.Errorf("read current release position publications: %w", err)
		}
		for _, publication := range publications {
			if index, exists := positionIndex[publication.PositionID]; exists {
				result.Tracks[index].Publication = &LibraryPositionPublication{
					RelativePath: publication.RelativePath, Generation: publication.Generation,
					ValidatedAt: publication.ValidatedAt, MatchingConfidence: publication.MatchingConfidence,
					ActualAudio: publication.ActualAudio,
				}
			}
		}
		var positionArtists []struct {
			ReleaseTrackID uuid.UUID `bun:"release_track_id"`
			ArtistID       uuid.UUID `bun:"artist_id"`
		}
		if err := tx.NewRaw(`SELECT DISTINCT rt.id AS release_track_id,credit.artist_id FROM release_track rt
				JOIN track_artist credit ON credit.track_id=rt.track_id WHERE rt.release_id=? ORDER BY rt.id,credit.artist_id`, id).Scan(ctx, &positionArtists); err != nil {
			return fmt.Errorf("read library position primary artist candidates: %w", err)
		}
		for _, candidate := range positionArtists {
			index := positionIndex[candidate.ReleaseTrackID]
			result.Tracks[index].PrimaryArtistCandidates = append(result.Tracks[index].PrimaryArtistCandidates, candidate.ArtistID)
		}
		artistIDs := make([]uuid.UUID, 0, len(result.PrimaryArtistCandidates)+len(positionArtists))
		seenArtistIDs := make(map[uuid.UUID]struct{}, cap(artistIDs))
		addArtistIDs := func(candidates []uuid.UUID) {
			for _, artistID := range candidates {
				if _, exists := seenArtistIDs[artistID]; exists {
					continue
				}
				seenArtistIDs[artistID] = struct{}{}
				artistIDs = append(artistIDs, artistID)
			}
		}
		addArtistIDs(result.PrimaryArtistCandidates)
		for i := range result.Tracks {
			addArtistIDs(result.Tracks[i].PrimaryArtistCandidates)
		}
		artistMBIDs, err := loadMusicBrainzArtistMBIDs(ctx, tx, artistIDs)
		if err != nil {
			return fmt.Errorf("read library primary artist identities: %w", err)
		}
		result.PrimaryArtistMBIDs = artistMBIDs
		for i := range result.Tracks {
			result.Tracks[i].PrimaryArtistMBIDs = artistMBIDs
		}

		var credits []struct {
			TrackID uuid.UUID `bun:"track_id"`
			LibraryArtistCredit
		}
		if err := tx.NewRaw(`SELECT credit.track_id,credit.artist_id,artist.name AS artist_name,credit.name AS credit_name,
			credit.name_join_phrase AS join_phrase,credit.role FROM track_artist credit LEFT JOIN local_artist artist ON artist.id=credit.artist_id
			WHERE credit.track_id IN (?) ORDER BY credit.track_id,credit.position`, bun.List(trackIDs)).Scan(ctx, &credits); err != nil {
			return fmt.Errorf("read library release track artists: %w", err)
		}
		trackIndex := make(map[uuid.UUID][]int, len(result.Tracks))
		for i := range result.Tracks {
			trackIndex[result.Tracks[i].LocalTrackID] = append(trackIndex[result.Tracks[i].LocalTrackID], i)
		}
		for _, credit := range credits {
			for _, index := range trackIndex[credit.TrackID] {
				result.Tracks[index].Artists = append(result.Tracks[index].Artists, credit.LibraryArtistCredit)
			}
		}

		var sources []struct {
			TrackID uuid.UUID `bun:"track_id"`
			LibraryTrackSourceDetail
		}
		if err := tx.NewRaw(`SELECT track_id,media_variant_id,selected,compatible,decision_method,policy_version,metadata
			FROM track_source WHERE track_id IN (?) ORDER BY track_id,media_variant_id`, bun.List(trackIDs)).Scan(ctx, &sources); err != nil {
			return fmt.Errorf("read library release track sources: %w", err)
		}
		variantIDs := make([]uuid.UUID, 0, len(sources))
		sourceByVariant := make(map[uuid.UUID][]*LibraryTrackSourceDetail, len(sources))
		for _, source := range sources {
			variantIDs = append(variantIDs, source.MediaVariantID)
			source.Locations = make([]LibrarySourceLocationDetail, 0)
			for _, index := range trackIndex[source.TrackID] {
				track := &result.Tracks[index]
				track.Sources = append(track.Sources, source.LibraryTrackSourceDetail)
			}
		}
		for i := range result.Tracks {
			for j := range result.Tracks[i].Sources {
				source := &result.Tracks[i].Sources[j]
				sourceByVariant[source.MediaVariantID] = append(sourceByVariant[source.MediaVariantID], source)
			}
		}

		if len(variantIDs) > 0 {
			var locations []struct {
				MediaVariantID uuid.UUID `bun:"media_variant_id"`
				LibrarySourceLocationDetail
			}
			// The observation join is deliberately tied to the successful probe
			// result of the current work item that binds this exact inventory
			// location. A canonical identity variant can exist without the
			// selected probe's ffprobe facts, and an offline root does not
			// invalidate the stored analysis, so root status is not required
			// here. Only locations whose probe observed audio are observations.
			if err := tx.NewRaw(`SELECT location.media_variant_id,root.id AS root_id,location.id AS location_id,
				location.relative_path,location.size_bytes,location.mtime,location.probe_status,root.status AS root_status,
				root.configured_path AS root_configured_path,root.inventory_path AS root_inventory_path,
				COALESCE((EXTRACT(EPOCH FROM location.mtime)::numeric*1000000000)::bigint,0) AS mtime_ns,
				observation.ffprobe_json AS observation_json
				FROM source_location location JOIN source_root root ON root.id=location.source_root_id
				LEFT JOIN source_analysis_work work ON work.current_location_id=location.id
					AND work.location_id=location.id AND work.invalidated_at IS NULL
					AND work.source_root_id=location.source_root_id
					AND work.relative_path=location.relative_path
					AND work.size_bytes=location.size_bytes AND work.mtime=location.mtime
					AND work.configured_path=root.configured_path AND work.inventory_path=root.inventory_path
					AND root.inventory_path=root.configured_path
					AND location.probe_status='audio'
					AND location.media_variant_id IN (SELECT selected.media_variant_id FROM track_source selected
						JOIN release_track selected_position ON selected_position.track_id=selected.track_id
						WHERE selected_position.release_id=? AND selected.selected)
				LEFT JOIN source_analysis_step probe ON probe.work_id=work.id AND probe.step='probe'
					AND probe.state='succeeded' AND probe.success_probe_variant_id IS NOT NULL
				LEFT JOIN media_variant observation ON observation.id=probe.success_probe_variant_id
					AND observation.size_bytes=work.size_bytes
					AND observation.analysis_policy_version IS NOT NULL
					AND observation.ffprobe_version IS NOT NULL
					AND observation.inspected_at IS NOT NULL
					AND observation.applied_operation_id IS NOT NULL
					AND observation.audio_stream_count IS NOT NULL
				WHERE location.media_variant_id IN (?)
				ORDER BY location.media_variant_id,root.id,location.relative_path,location.id`, id, bun.List(variantIDs)).Scan(ctx, &locations); err != nil {
				return fmt.Errorf("read library release source locations: %w", err)
			}
			for _, location := range locations {
				for _, source := range sourceByVariant[location.MediaVariantID] {
					source.Locations = append(source.Locations, location.LibrarySourceLocationDetail)
				}
			}
		}
		// Availability is observed from the current inventory only: an available
		// root whose inventory still matches its configured path, and a location
		// that the probe classified as audio. The filesystem check happens in
		// the service layer so this read stays read-only.
		for i := range result.Tracks {
			track := &result.Tracks[i]
			for _, source := range track.Sources {
				for _, location := range source.Locations {
					if location.ProbeStatus != SourceProbeStatusAudio || location.RootStatus != "available" ||
						location.RootConfiguredPath == "" || location.RootConfiguredPath != location.RootInventoryPath ||
						!location.Mtime.Valid {
						continue
					}
					result.AudioCandidates = append(result.AudioCandidates, LibraryCatalogAudioCandidate{
						PositionID: track.ID, VariantID: source.MediaVariantID,
						RootPath: location.RootConfiguredPath, RelativePath: location.RelativePath,
						SizeBytes: location.SizeBytes, MTimeNS: location.MTimeNS, Kind: "source",
					})
				}
			}
		}
		*detail = *result
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read library release detail: %w", err)
	}
	return detail, nil
}

func loadMusicBrainzArtistMBIDs(ctx context.Context, tx bun.IDB, artistIDs []uuid.UUID) (map[uuid.UUID]*uuid.UUID, error) {
	result := make(map[uuid.UUID]*uuid.UUID, len(artistIDs))
	if len(artistIDs) == 0 {
		return result, nil
	}
	var mappings []struct {
		ArtistID    uuid.UUID `bun:"local_artist_id"`
		ProviderKey string    `bun:"provider_key"`
	}
	if err := tx.NewRaw(`SELECT link.local_artist_id,provider_artist.provider_key
		FROM provider_local_artist link
		JOIN provider ON provider.id=link.provider_id AND provider.code='musicbrainz'
		JOIN provider_artist ON provider_artist.id=link.provider_artist_id AND provider_artist.provider_id=link.provider_id
		WHERE link.local_artist_id IN (?) ORDER BY link.local_artist_id,provider_artist.provider_key`, bun.List(artistIDs)).Scan(ctx, &mappings); err != nil {
		return nil, err
	}
	keysByArtist := make(map[uuid.UUID]map[string]struct{}, len(mappings))
	for _, mapping := range mappings {
		keys := keysByArtist[mapping.ArtistID]
		if keys == nil {
			keys = make(map[string]struct{})
			keysByArtist[mapping.ArtistID] = keys
		}
		keys[mapping.ProviderKey] = struct{}{}
	}
	for _, artistID := range artistIDs {
		keys := keysByArtist[artistID]
		if len(keys) != 1 {
			continue
		}
		for key := range keys {
			mbid, err := uuid.Parse(key)
			if err != nil || !strings.EqualFold(key, mbid.String()) {
				continue
			}
			value := mbid
			result[artistID] = &value
		}
	}
	return result, nil
}

// musicBrainzReleaseBinding returns a canonical MBID only when the local release
// has an unambiguous, valid binding to the MusicBrainz provider.
func musicBrainzReleaseBinding(ctx context.Context, tx bun.IDB, releaseID uuid.UUID) (string, error) {
	var mbids []string
	if err := tx.NewRaw(`SELECT provider_release.provider_key
		FROM provider_local_release binding
		JOIN provider ON provider.id=binding.provider_id AND provider.code='musicbrainz'
		JOIN provider_release ON provider_release.provider_id=binding.provider_id AND provider_release.id=binding.provider_release_id
		WHERE binding.local_release_id=? ORDER BY provider_release.provider_key LIMIT 2`, releaseID).Scan(ctx, &mbids); err != nil {
		return "", err
	}
	if len(mbids) != 1 {
		return "", nil
	}
	mbid, err := uuid.Parse(mbids[0])
	if err != nil || !strings.EqualFold(mbids[0], mbid.String()) {
		return "", nil
	}
	return mbid.String(), nil
}
