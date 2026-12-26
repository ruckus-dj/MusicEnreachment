package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var ErrLibraryReleaseNotFound = errors.New("library release not found")

func IsLibraryReleaseNotFound(err error) bool {
	return errors.Is(err, ErrLibraryReleaseNotFound)
}

type libraryReleaseDetailReader interface {
	ReadReleaseDetail(context.Context, uuid.UUID) (*persistence.LibraryReleaseDetail, error)
}

type LibraryReleaseDetail struct {
	ID                    uuid.UUID
	Title                 string
	Metadata              json.RawMessage
	MetadataVersion       int
	MetadataRevision      int64
	CanRefreshMusicBrainz bool
	MatchingReview        *persistence.AlbumReview
	MusicBrainzIssue      *persistence.MusicBrainzLookupIssue
	PrimaryArtist         LibraryArtistResolution
	Artists               []LibraryArtistCredit
	Media                 []LibraryReleaseMediumDetail
	Tracks                []LibraryReleaseTrackDetail
	ProviderLinks         []LibraryCatalogProviderLink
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
	MediumID                  *uuid.UUID
	Medium                    int
	Position                  int
	DurationMS                *int64
	RecordingTitle            *string
	DisplayedNumber           string
	Title                     string
	Metadata                  json.RawMessage
	MetadataVersion           int
	MetadataRevision          int64
	TrackMetadataRevision     int64
	RecordingMetadataRevision *int64
	PrimaryArtist             LibraryArtistResolution
	Artists                   []LibraryArtistCredit
	Sources                   []LibraryTrackSourceDetail
	Publication               *LibraryPositionPublication
	RecordingProviderLinks    []LibraryCatalogProviderLink
	RecordingMusicBrainzIssue *persistence.MusicBrainzLookupIssue
	// SourceAudio describes the stored audio facts of the selected source. It
	// is absent when the selected source has no unambiguous stored observation.
	SourceAudio *LibrarySourceAudio
	// AvailableSourceVariantCount is the number of source variants with a copy
	// that the caller's read-only observation confirmed right now. It is always
	// set for a release detail track, including zero.
	AvailableSourceVariantCount *int
}

// LibrarySourceAudio is the selected source's stored audio stream facts. Every
// field is optional: an unknown value stays nil instead of becoming a zero.
type LibrarySourceAudio struct {
	BitsPerSample *int64
	SampleRateHz  *int64
	BitRate       *int64
}

type LibraryPositionPublication struct {
	RelativePath       string
	Generation         uuid.UUID
	ValidatedAt        string
	MatchingConfidence *float64
	Codec              string
	Container          string
}

type LibraryTrackSourceDetail struct {
	MediaVariantID domain.MediaVariantID
	Selected       bool
	Compatible     bool
	DecisionMethod string
	DecisionOrigin *string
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
}

type LibraryArtistResolutionStatus string

const (
	LibraryArtistMissing   LibraryArtistResolutionStatus = "missing"
	LibraryArtistAutomatic LibraryArtistResolutionStatus = "automatic"
	LibraryArtistRequired  LibraryArtistResolutionStatus = "required"
	LibraryArtistExplicit  LibraryArtistResolutionStatus = "explicit"
	LibraryArtistInvalid   LibraryArtistResolutionStatus = "invalid"
)

type LibraryArtistResolution struct {
	Status              LibraryArtistResolutionStatus `json:"status"`
	SelectedArtistID    *uuid.UUID                    `json:"selected_artist_id"`
	EffectiveArtistID   *uuid.UUID                    `json:"effective_artist_id"`
	EffectiveArtistMBID *uuid.UUID                    `json:"effective_artist_mbid"`
	CandidateArtistIDs  []uuid.UUID                   `json:"candidate_artist_ids"`
}

type LibraryReleaseDetails struct {
	repository libraryReleaseDetailReader
}

func NewLibraryReleaseDetails(repository libraryReleaseDetailReader) *LibraryReleaseDetails {
	return &LibraryReleaseDetails{repository: repository}
}

func (service *LibraryReleaseDetails) Read(ctx context.Context, id uuid.UUID) (LibraryReleaseDetail, error) {
	if service == nil || service.repository == nil {
		return LibraryReleaseDetail{}, errors.New("library release detail is unavailable")
	}
	detail, err := service.repository.ReadReleaseDetail(ctx, id)
	if err != nil {
		if errors.Is(err, persistence.ErrLibraryReleaseNotFound) {
			return LibraryReleaseDetail{}, fmt.Errorf("read library release detail: %w", ErrLibraryReleaseNotFound)
		}
		return LibraryReleaseDetail{}, fmt.Errorf("read library release detail: %w", err)
	}
	availableSourceVariants := map[uuid.UUID]map[domain.MediaVariantID]bool(nil)
	if len(detail.AudioCandidates) > 0 {
		if _, availableSourceVariants, err = observeCatalogAudioAvailability(ctx, sourcefs.NewOpener(), detail.AudioCandidates, true); err != nil {
			return LibraryReleaseDetail{}, fmt.Errorf("observe library release source availability: %w", err)
		}
	}
	result := LibraryReleaseDetail{
		ID: detail.ID, Title: detail.Title, Metadata: detail.Metadata, MetadataVersion: detail.MetadataVersion, MetadataRevision: detail.MetadataRevision,
		CanRefreshMusicBrainz: detail.CanRefreshMusicBrainz,
		MatchingReview:        detail.MatchingReview,
		MusicBrainzIssue:      detail.MusicBrainzIssue,
		PrimaryArtist:         resolveLibraryArtist(detail.PrimaryArtistID, detail.PrimaryArtistCandidates, detail.PrimaryArtistMBIDs),
		Artists:               make([]LibraryArtistCredit, 0, len(detail.Artists)), Media: make([]LibraryReleaseMediumDetail, 0, len(detail.Media)), Tracks: make([]LibraryReleaseTrackDetail, 0, len(detail.Tracks)),
		ProviderLinks: mapLibraryProviderLinks(detail.ProviderLinks),
	}
	for _, medium := range detail.Media {
		result.Media = append(result.Media, LibraryReleaseMediumDetail{ID: medium.ID, Medium: medium.Medium + 1, Title: medium.Title, Format: medium.Format})
	}
	for _, artist := range detail.Artists {
		result.Artists = append(result.Artists, libraryArtistCredit(artist))
	}
	for _, track := range detail.Tracks {
		mediumID := track.MediumID
		item := LibraryReleaseTrackDetail{
			ID: track.ID, LocalTrackID: track.LocalTrackID, RecordingID: track.RecordingID,
			MediumID: &mediumID, Medium: track.Medium, Position: track.Position, RecordingTitle: track.RecordingTitle,
			DisplayedNumber: track.DisplayedNumber,
			Title:           track.Title, Metadata: track.Metadata, MetadataVersion: track.MetadataVersion,
			MetadataRevision: track.MetadataRevision, TrackMetadataRevision: track.TrackMetadataRevision,
			RecordingMetadataRevision: track.RecordingMetadataRevision,
			PrimaryArtist:             resolveLibraryArtist(track.PrimaryArtistID, track.PrimaryArtistCandidates, track.PrimaryArtistMBIDs),
			Artists:                   make([]LibraryArtistCredit, 0, len(track.Artists)),
			Sources:                   make([]LibraryTrackSourceDetail, 0, len(track.Sources)),
			RecordingProviderLinks:    mapLibraryProviderLinks(track.RecordingProviderLinks),
			RecordingMusicBrainzIssue: track.RecordingMusicBrainzIssue,
		}
		for _, artist := range track.Artists {
			item.Artists = append(item.Artists, libraryArtistCredit(artist))
		}
		if track.DurationMS.Valid {
			duration := track.DurationMS.Int64
			item.DurationMS = &duration
		}
		if track.Publication != nil {
			var audio struct {
				Facts struct {
					Codec     string `json:"codec"`
					Container string `json:"container"`
				} `json:"facts"`
			}
			if err := json.Unmarshal(track.Publication.ActualAudio, &audio); err != nil {
				return LibraryReleaseDetail{}, fmt.Errorf("decode current release publication audio: %w", err)
			}
			item.Publication = &LibraryPositionPublication{
				RelativePath: track.Publication.RelativePath, Generation: track.Publication.Generation,
				ValidatedAt: track.Publication.ValidatedAt, MatchingConfidence: track.Publication.MatchingConfidence,
				Codec: audio.Facts.Codec, Container: audio.Facts.Container,
			}
		}
		for _, source := range track.Sources {
			locationList := make([]LibrarySourceLocationDetail, 0, len(source.Locations))
			for _, location := range source.Locations {
				locationList = append(locationList, LibrarySourceLocationDetail{
					RootID: location.RootID, LocationID: location.LocationID, RelativePath: location.RelativePath,
					SizeBytes: location.SizeBytes, Mtime: location.Mtime, ProbeStatus: location.ProbeStatus,
					RootStatus: location.RootStatus,
				})
			}
			item.Sources = append(item.Sources, LibraryTrackSourceDetail{
				MediaVariantID: source.MediaVariantID, Selected: source.Selected, Compatible: source.Compatible,
				DecisionMethod: source.DecisionMethod, DecisionOrigin: source.DecisionOrigin, Metadata: source.Metadata, Locations: locationList,
			})
			if source.Selected {
				item.SourceAudio = librarySelectedSourceAudio(source.Locations)
			}
		}
		count := len(availableSourceVariants[track.ID])
		item.AvailableSourceVariantCount = &count
		result.Tracks = append(result.Tracks, item)
	}
	return result, nil
}

// librarySelectedSourceAudio reads the stored observation of the selected
// source's first usable current audio location. The observation is the fresh
// work item's successful probe result, not the canonical identity variant, so
// it is the same technical fact that publication admission validates.
//
// A file with more than one audio stream has no recorded selected stream on the
// chosen source. Reporting the first stream would make the list disagree with
// publication's explicit-stream requirement, so the ambiguity stays unresolved
// and source audio is absent. A malformed stored observation is skipped, like
// any other unreadable historical row: it must not hide the release detail.
// Only the observation's stream bit rate is a fact; the container rate is not
// substituted for it, matching publicationAudioFactsFromProbe.
func librarySelectedSourceAudio(locations []persistence.LibrarySourceLocationDetail) *LibrarySourceAudio {
	for _, location := range locations {
		if len(location.Observation) == 0 {
			continue
		}
		analysis, err := ParseSourceTechnicalAnalysis(location.Observation)
		if err != nil {
			continue
		}
		if len(analysis.Streams) != 1 {
			return nil
		}
		stream := analysis.Streams[0]
		if stream.BitsPerSample == nil && stream.SampleRateHz == nil && stream.BitRate == nil {
			return nil
		}
		return &LibrarySourceAudio{
			BitsPerSample: stream.BitsPerSample,
			SampleRateHz:  stream.SampleRateHz,
			BitRate:       stream.BitRate,
		}
	}
	return nil
}

func resolveLibraryArtist(selected *uuid.UUID, candidates []uuid.UUID, mbidMaps ...map[uuid.UUID]*uuid.UUID) LibraryArtistResolution {
	var mbids map[uuid.UUID]*uuid.UUID
	if len(mbidMaps) > 0 {
		mbids = mbidMaps[0]
	}
	result := LibraryArtistResolution{SelectedArtistID: selected, CandidateArtistIDs: append([]uuid.UUID(nil), candidates...)}
	if selected != nil {
		result.Status = LibraryArtistInvalid
		for _, candidate := range candidates {
			if *selected == candidate {
				result.Status, result.EffectiveArtistID = LibraryArtistExplicit, selected
				result.EffectiveArtistMBID = unambiguousArtistMBID(candidate, candidates, mbids)
				return result
			}
		}
		return result
	}
	switch len(candidates) {
	case 0:
		result.Status = LibraryArtistMissing
	case 1:
		result.Status, result.EffectiveArtistID = LibraryArtistAutomatic, &result.CandidateArtistIDs[0]
		result.EffectiveArtistMBID = unambiguousArtistMBID(result.CandidateArtistIDs[0], candidates, mbids)
	default:
		result.Status = LibraryArtistRequired
	}
	return result
}

func unambiguousArtistMBID(artistID uuid.UUID, candidates []uuid.UUID, mbids map[uuid.UUID]*uuid.UUID) *uuid.UUID {
	mbid := mbids[artistID]
	if mbid == nil {
		return nil
	}
	for _, candidate := range candidates {
		if candidate != artistID && mbids[candidate] != nil && *mbids[candidate] == *mbid {
			return nil
		}
	}
	return mbid
}

func libraryArtistCredit(artist persistence.LibraryArtistCredit) LibraryArtistCredit {
	return LibraryArtistCredit{
		ArtistID: artist.ArtistID, ArtistName: artist.ArtistName, CreditName: artist.CreditName, JoinPhrase: artist.JoinPhrase, Role: artist.Role,
	}
}

func mapLibraryProviderLinks(links []persistence.LibraryCatalogProviderLink) []LibraryCatalogProviderLink {
	result := make([]LibraryCatalogProviderLink, 0, len(links))
	for _, link := range links {
		result = append(result, LibraryCatalogProviderLink{ProviderCode: link.ProviderCode, ProviderKey: link.ProviderKey, Method: link.Method})
	}
	return result
}
