package service

import (
	"context"
	"errors"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// checkMusicBrainzTTLBeforeWire runs after transport admission, without holding
// a database transaction while the network request is in flight.
func (service *ProviderFetchService) checkMusicBrainzTTLBeforeWire(ctx context.Context, config settings.MusicBrainzConfig, source persistence.ProviderSource, kind, mbid string) error {
	current, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return err
	}
	if current.Identity != config.Identity {
		return errors.New("MusicBrainz configuration changed")
	}
	hours, err := service.registry.GetMusicBrainzMetadataTTLHours(ctx)
	if err != nil {
		return err
	}
	var checked *time.Time
	if kind == "artist_discography" {
		snapshot, err := service.cache.ReadArtistDiscography(ctx, persistence.ArtistDiscographyKey{
			ProviderSourceID: source.ID, ConfigurationIdentity: config.Identity, ArtistMBID: mbid,
		})
		if err != nil {
			return err
		}
		if snapshot == nil {
			needed, err := service.cache.NeedsInitialDiscography(ctx, source.ID, config.Identity, mbid, service.now())
			if err != nil || needed {
				return err
			}
			return ErrMusicBrainzMetadataFresh
		}
		checked = &snapshot.LastVerifiedAt
	} else {
		checked, err = service.cache.MusicBrainzCardCheckedAt(ctx, source.ID, config.Identity, kind, mbid)
		if err != nil {
			return err
		}
	}
	if checked == nil || checked.After(service.now().Add(-time.Duration(hours)*time.Hour)) {
		return ErrMusicBrainzMetadataFresh
	}
	return nil
}
