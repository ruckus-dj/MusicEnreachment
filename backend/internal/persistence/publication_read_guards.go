package persistence

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

var publicationPlanningKeys = []string{
	appsettings.ToolsDirectoryKey, appsettings.OutputDirectoryKey, appsettings.OutputCaseSensitiveKey,
	appsettings.OutputUnicodeNormalizationKey, appsettings.PublicationFormatKey, appsettings.PublicationPathTemplateKey,
	appsettings.PublicationAutoCompleteAlbumsKey, appsettings.LRCLIBEnabledKey, appsettings.ActiveFFmpegInstallationKey,
	appsettings.ActiveFPCalcInstallationKey, appsettings.MatchingPairThresholdKey,
}

func firstPublicationPlanningSetting(name string) bool {
	return slices.Contains(publicationPlanningKeys, name)
}

// Lock the FK parent to close the empty-set race, then the existing edge
// rows to exclude detachments and in-place updates. A parent lock on its own
// does not conflict with those writes. Keep the statements separate so a
// READ COMMITTED caller reads children committed by a writer it waited for.
func lockPublicationLocalBinding(ctx context.Context, tx bun.Tx, kind string, id uuid.UUID) error {
	var owner, binding string
	switch kind {
	case "release":
		owner, binding = "local_release", "provider_local_release"
	case "track":
		owner, binding = "local_track", "provider_local_track"
	case "recording":
		owner, binding = "local_recording", "provider_local_recording"
	case "artist":
		owner, binding = "local_artist", "provider_local_artist"
	default:
		return fmt.Errorf("unknown publication binding kind: %q", kind)
	}
	var locked uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM `+owner+` WHERE id=? FOR UPDATE NOWAIT`, id).Scan(ctx, &locked); err != nil {
		return fmt.Errorf("lock publication %s owner: %w", kind, deliverydiagnostic.WithDatabaseAction(err, deliverydiagnostic.LockPublicationBindingOwner))
	}
	if _, err := tx.ExecContext(ctx, `SELECT `+owner+`_id FROM `+binding+` WHERE `+owner+`_id=? ORDER BY provider_id FOR SHARE NOWAIT`, id); err != nil {
		return fmt.Errorf("lock publication %s bindings: %w", kind, deliverydiagnostic.WithDatabaseAction(err, deliverydiagnostic.LockPublicationBindingRows))
	}
	return nil
}

func lockPublicationReleaseBinding(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) error {
	if err := lockPublicationLocalBinding(ctx, tx, "release", releaseID); err != nil {
		return err
	}
	// The provider key itself is part of the authority, not just the binding
	// that contains the registry ID.
	_, err := tx.ExecContext(ctx, `SELECT entity.id FROM provider_release entity
		JOIN provider_local_release binding ON binding.provider_id=entity.provider_id AND binding.provider_release_id=entity.id
		WHERE binding.local_release_id=? ORDER BY entity.id FOR SHARE OF entity NOWAIT`, releaseID)
	return err
}

// The recording must already be locked FOR UPDATE before guarding its credit
// set. Local-artist parents then close the absence of an MBID binding.
func lockPublicationGenreArtistBindings(ctx context.Context, tx bun.Tx, recordingID uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT artist_id FROM recording_artist WHERE recording_id=? ORDER BY position FOR SHARE`, recordingID); err != nil {
		return err
	}
	var artists []uuid.UUID
	if err := tx.NewRaw(`SELECT artist.id FROM local_artist artist
		WHERE EXISTS(SELECT 1 FROM recording_artist credit WHERE credit.recording_id=? AND credit.artist_id=artist.id)
		ORDER BY artist.id FOR UPDATE OF artist`, recordingID).Scan(ctx, &artists); err != nil {
		return err
	}
	return lockPublicationArtistBindings(ctx, tx, artists)
}

func lockPublicationArtistBindings(ctx context.Context, tx bun.Tx, artists []uuid.UUID) error {
	if len(artists) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT binding.local_artist_id FROM provider_local_artist binding
		JOIN provider_artist entity ON entity.provider_id=binding.provider_id AND entity.id=binding.provider_artist_id
		WHERE binding.local_artist_id IN (?) ORDER BY binding.local_artist_id,binding.provider_id,entity.id
		FOR SHARE OF binding,entity NOWAIT`, bun.List(artists))
	return err
}
