package catalogdb

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

type Release struct {
	id      uuid.UUID
	key     domain.CatalogKey
	title   string
	profile domain.ReleaseProfile
	credits []domain.ArtistCredit
	tracks  []domain.Track
}

func (r *Release) ID() uuid.UUID          { return r.id }
func (r *Release) LocalID() uuid.UUID     { return uuid.Nil }
func (r *Release) Key() domain.CatalogKey { return r.key }
func (r *Release) Title() string          { return r.title }
func (r *Release) Group() (domain.ReleaseGroup, error) {
	return nil, domain.ErrNotLoaded
}
func (r *Release) ArtistCredits() ([]domain.ArtistCredit, error) {
	if r.profile.Credits == domain.Raise {
		return nil, domain.ErrNotLoaded
	}
	return r.credits, nil
}
func (r *Release) Tracks() ([]domain.Track, error) {
	if r.profile.Tracks == domain.Raise {
		return nil, domain.ErrNotLoaded
	}
	return r.tracks, nil
}

type Track struct {
	id        uuid.UUID
	position  domain.TrackPosition
	overrides domain.TrackOverrides
	recording domain.Recording
}

func (t *Track) ID() uuid.UUID                    { return t.id }
func (t *Track) Position() domain.TrackPosition   { return t.position }
func (t *Track) Overrides() domain.TrackOverrides { return t.overrides }
func (t *Track) Recording() (domain.Recording, error) {
	if t.recording == nil {
		return nil, domain.ErrNotLoaded
	}
	return t.recording, nil
}

// Frozen credits distinguish absent artist evidence (nil) from an explicit
// empty credit list. Both are loaded when the recording is joined.
type snapshotRecording struct {
	RecordingRow
	metadata domain.RecordingMetadata
	credits  []domain.ArtistCredit
}

func (r *snapshotRecording) Metadata() domain.RecordingMetadata { return r.metadata }

func (r *snapshotRecording) ArtistCredits() ([]domain.ArtistCredit, error) { return r.credits, nil }

func newSnapshotRecording(providerID uuid.UUID, t MatchingReleaseTrack) *snapshotRecording {
	r := &snapshotRecording{}
	r.Catalog = domain.CatalogKey{ProviderID: providerID, Key: t.RecordingProviderKey}
	r.TitleText = t.RecordingTitle
	r.metadata.DurationMS = t.RecordingLengthMS
	if t.Local != nil {
		r.RowID = t.Local.ID
		r.credits = t.Local.Credits
	} else if t.RecordingArtists != nil {
		r.credits = make([]domain.ArtistCredit, len(t.RecordingArtists))
		for i, name := range t.RecordingArtists {
			r.credits[i].Name = name
		}
	}
	return r
}

type ReleaseReader interface {
	LoadReleases(uuid.UUID, []MatchingRelease, domain.ReleaseProfile) ([]domain.Release, error)
}

// SnapshotReader also supports replay without a live provider repository.
type SnapshotReader struct {
	ProviderCode string
	NewArtist    func(ArtistRow) domain.Artist
}

func (reader SnapshotReader) artist(row ArtistRow) domain.Artist {
	if reader.NewArtist != nil {
		return reader.NewArtist(row)
	}
	return row
}

// LoadReleases builds only the requested relationships from an accepted batch.
// No access to live catalog rows is needed when replaying frozen snapshots.
func (reader SnapshotReader) LoadReleases(providerID uuid.UUID, rows []MatchingRelease, profile domain.ReleaseProfile) ([]domain.Release, error) {
	if err := profile.ValidateGraph(); err != nil {
		return nil, err
	}
	releases := make([]domain.Release, 0, len(rows))
	recordings := make(map[domain.CatalogKey]*snapshotRecording)
	for _, row := range rows {
		catalogID := row.CatalogID
		if catalogID == uuid.Nil {
			catalogID = providerID
		}
		r := &Release{id: row.ID, key: domain.CatalogKey{ProviderID: catalogID, Key: row.ProviderKey}, title: row.FullTitle(), profile: profile}
		if profile.Credits == domain.SelectIn {
			r.credits = make([]domain.ArtistCredit, len(row.Credits))
			for i, c := range row.Credits {
				credit := domain.ArtistCredit{Name: c.Name, JoinPhrase: c.NameJoinPhrase}
				if c.Artist != nil {
					credit.Artist = *c.Artist
				} else if c.ArtistProviderKey != "" {
					credit.Artist = reader.artist(ArtistRow{
						Code:    reader.ProviderCode,
						Catalog: domain.CatalogKey{ProviderID: catalogID, Key: c.ArtistProviderKey},
					})
				}
				r.credits[i] = credit
			}
		}
		if profile.Tracks == domain.SelectIn {
			var numbers musicBrainzNumbers
			if reader.ProviderCode == "musicbrainz" {
				if err := numbers.decode(row.Fields); err != nil {
					return nil, fmt.Errorf("decode MusicBrainz release %s: %w", row.ProviderKey, err)
				}
			}
			r.loadTracks(row, recordings, numbers)
		}
		releases = append(releases, r)
	}
	return releases, nil
}

func (r *Release) loadTracks(
	row MatchingRelease,
	recordings map[domain.CatalogKey]*snapshotRecording,
	numbers musicBrainzNumbers,
) {
	r.tracks = make([]domain.Track, 0, len(row.Tracks))
	for _, t := range row.Tracks {
		pos := domain.TrackPosition{Medium: t.Medium, Ordinal: t.Position, DisplayedNumber: t.DisplayedNumber}
		track := &Track{id: t.ID, position: pos, overrides: domain.TrackOverrides{
			DurationMS: t.TrackLengthMS, ReleaseLengthMS: t.ReleaseLengthMS, ArtistNames: t.TrackArtists,
		}}
		if t.TrackTitle != "" {
			track.overrides.Title = &t.TrackTitle
		}
		key := domain.CatalogKey{ProviderID: r.key.ProviderID, Key: t.RecordingProviderKey}
		if local := t.Local; local != nil {
			key.ProviderID = local.ProviderID
			t.RecordingTitle, t.RecordingLengthMS = local.Title, local.DurationMS
			track.overrides.Title, track.overrides.DurationMS = local.TitleOverride, local.DurationOverrideMS
			track.position.DiscNumber, track.position.Number = new(t.Medium+1), new(t.Position+1)
		} else {
			numbers.apply(t, &track.position)
		}
		if r.profile.Recording == domain.Joined {
			rec := recordings[key]
			if rec == nil || key.Key == "" {
				rec = newSnapshotRecording(key.ProviderID, t)
				recordings[key] = rec
			}
			track.recording = rec
		}
		r.tracks = append(r.tracks, track)
	}
}
