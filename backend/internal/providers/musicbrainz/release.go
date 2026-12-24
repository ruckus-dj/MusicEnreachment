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
		if err := r.loadGroup(rows[i]); err != nil {
			return nil, fmt.Errorf("decode MusicBrainz release %s: %w", rows[i].ProviderKey, err)
		}
		releases[i] = r
	}
	return releases, nil
}

// Release adds accepted group evidence to the scoring projection.
type Release struct {
	domain.Release
	profile domain.ReleaseProfile
	group   domain.ReleaseGroup
}

func (r *Release) Group() (domain.ReleaseGroup, error) {
	if r.profile.Group == domain.Raise {
		return nil, domain.ErrNotLoaded
	}
	return r.group, nil
}

type ReleaseGroup struct {
	key   domain.CatalogKey
	title string
}

func (g ReleaseGroup) Key() domain.CatalogKey { return g.key }
func (g ReleaseGroup) Title() string          { return g.title }

func (r *Release) loadGroup(row catalogdb.MatchingRelease) error {
	if r.profile.Group == domain.Raise {
		return nil
	}
	var fields struct {
		Group json.RawMessage `json:"release-group"`
	}
	if len(row.Fields) > 0 {
		if err := json.Unmarshal(row.Fields, &fields); err != nil {
			return err
		}
	}
	if _, accepted := row.FieldEvidence["release-group"]; accepted && len(fields.Group) > 0 {
		var group *struct{ ID, Title string }
		if err := json.Unmarshal(fields.Group, &group); err != nil {
			return err
		}
		if group != nil {
			r.group = ReleaseGroup{domain.CatalogKey{ProviderID: r.Key().ProviderID, Key: strings.ToLower(group.ID)}, group.Title}
		}
	}
	return nil
}
