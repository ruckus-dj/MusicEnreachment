package musicbrainz

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// ReleaseRepository reads the source-scoped snapshot already captured by the
// evaluation transaction. Replaying a decision must never query live artists.
type ReleaseRepository struct{}

func (ReleaseRepository) LoadReleases(
	providerID uuid.UUID, rows []catalogdb.MatchingRelease, profile domain.ReleaseProfile,
) ([]domain.Release, error) {
	reader := catalogdb.SnapshotReader{
		ProviderCode: "musicbrainz",
		NewArtist:    func(row catalogdb.ArtistRow) domain.Artist { return &Artist{row} },
	}
	releases, err := reader.LoadReleases(providerID, rows, profile)
	if err != nil {
		return nil, err
	}
	for i, base := range releases {
		r := &Release{Release: base, profile: profile}
		if err := r.loadLayout(rows[i]); err != nil {
			return nil, fmt.Errorf("decode MusicBrainz release %s: %w", rows[i].ProviderKey, err)
		}
		releases[i] = r
	}
	return releases, nil
}

// Release adds accepted group and numbering evidence to the scoring projection.
type Release struct {
	domain.Release
	profile domain.ReleaseProfile
	group   domain.ReleaseGroup
	tracks  []domain.Track
}

func (r *Release) Group() (domain.ReleaseGroup, error) {
	if r.profile.Group == domain.Raise {
		return nil, domain.ErrNotLoaded
	}
	return r.group, nil
}
func (r *Release) Tracks() ([]domain.Track, error) {
	if r.profile.Tracks == domain.Raise {
		return nil, domain.ErrNotLoaded
	}
	return r.tracks, nil
}

type Track struct {
	domain.Track
	position domain.TrackPosition
}

func (t Track) Position() domain.TrackPosition { return t.position }

type ReleaseGroup struct {
	key   domain.CatalogKey
	title string
}

func (g ReleaseGroup) Key() domain.CatalogKey { return g.key }
func (g ReleaseGroup) Title() string          { return g.title }

type slot struct {
	Medium, Position int
	RecordingKey     string `json:"recording_provider_key"`
}
type normalizedPosition struct {
	slot
	Number *int `json:"musicbrainz_position"`
}

func (r *Release) loadLayout(row catalogdb.MatchingRelease) error {
	if r.profile.Group == domain.Raise && r.profile.Tracks == domain.Raise {
		return nil
	}
	var fields struct {
		Group  json.RawMessage `json:"release-group"`
		Media  json.RawMessage `json:"media"`
		Tracks json.RawMessage `json:"normalized_tracks"`
	}
	if len(row.Fields) > 0 {
		if err := json.Unmarshal(row.Fields, &fields); err != nil {
			return err
		}
	}
	if _, accepted := row.FieldEvidence["release-group"]; accepted && r.profile.Group == domain.Joined && len(fields.Group) > 0 {
		var group *struct{ ID, Title string }
		if err := json.Unmarshal(fields.Group, &group); err != nil {
			return err
		}
		if group != nil {
			r.group = ReleaseGroup{domain.CatalogKey{ProviderID: r.Key().ProviderID, Key: strings.ToLower(group.ID)}, group.Title}
		}
	}
	if r.profile.Tracks == domain.Raise {
		return nil
	}
	var media []struct{ Position *int }
	if len(fields.Media) > 0 {
		if err := json.Unmarshal(fields.Media, &media); err != nil {
			return err
		}
	}
	var normalized []normalizedPosition
	if len(fields.Tracks) > 0 {
		if err := json.Unmarshal(fields.Tracks, &normalized); err != nil {
			return err
		}
	}
	positions := make(map[slot]normalizedPosition, len(normalized))
	for _, p := range normalized {
		p.RecordingKey = strings.ToLower(p.RecordingKey)
		if _, exists := positions[p.slot]; !exists {
			positions[p.slot] = p
		}
	}
	r.tracks = make([]domain.Track, 0, len(row.Tracks))
	base, err := r.Release.Tracks()
	if err != nil {
		return err
	}
	for i, t := range row.Tracks {
		pos := domain.TrackPosition{Medium: t.Medium, Ordinal: t.Position, DisplayedNumber: t.DisplayedNumber}
		if t.Medium >= 0 && t.Medium < len(media) {
			pos.DiscNumber = media[t.Medium].Position
		}
		if p, ok := positions[slot{t.Medium, t.Position, strings.ToLower(t.RecordingProviderKey)}]; ok && p.RecordingKey != "" {
			pos.Number = p.Number
		}
		r.tracks = append(r.tracks, Track{base[i], pos})
	}
	return nil
}
