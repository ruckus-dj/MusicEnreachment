package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// Runtime policy and installation writes use the tools/package coordination
// locks, including first insertion of an optional setting. Acquire this prefix
// before epoch, position, grant or cover locks.
func lockFirstPublicationPlanningInputs(ctx context.Context, tx bun.Tx) error {
	if err := lockToolsMoveReaders(ctx, tx); err != nil {
		return err
	}
	if err := lockPackageSelections(ctx, tx, []string{"ffmpeg", "fpcalc"}); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config")
	return err
}

func firstPublicationPlanningSetting(name string) bool {
	switch name {
	case appsettings.ToolsDirectoryKey, appsettings.OutputDirectoryKey, appsettings.OutputCaseSensitiveKey,
		appsettings.OutputUnicodeNormalizationKey, appsettings.PublicationFormatKey, appsettings.PublicationPathTemplateKey,
		appsettings.PublicationAutoCompleteAlbumsKey, appsettings.LRCLIBEnabledKey, appsettings.ActiveFFmpegInstallationKey,
		appsettings.ActiveFPCalcInstallationKey, appsettings.MatchingPairThresholdKey:
		return true
	default:
		return false
	}
}

// Callers participate in source-mutation coordination, but independent
// analysis can also hold it shared. Lock the exact source candidate facts.
// Namespace reservations are validated at write by canonical-key uniqueness,
// exact position/generation checks and the caller's output-epoch guard.
func lockFirstPublicationAdmissionReadGuards(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, sourceSelection bool, positionIDs ...uuid.UUID) error {
	// Cover writers take the unique cover baseline before looking up the
	// edition binding. In particular its first insert must acquire the release
	// FK, so do not hold the release's update lock before materializing it.
	if err := lockReleaseCoverBaseline(ctx, tx, releaseID); err != nil {
		return err
	}
	if err := lockPublicationReleaseBinding(ctx, tx, releaseID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT artist_id FROM release_artist WHERE release_id=? ORDER BY position FOR SHARE`, releaseID); err != nil {
		return err
	}
	var releaseKey string
	if err := tx.NewRaw(releaseMusicBrainzEditionQuery+`?`, releaseID).Scan(ctx, &releaseKey); err != nil && err != sql.ErrNoRows {
		return err
	}
	var source catalogProviderSource
	if releaseKey != "" {
		var found bool
		var err error
		source, found, err = catalogMusicBrainzSource(ctx, tx)
		if err != nil {
			return err
		}
		if found {
			if err := lockPublicationProjectionRead(ctx, tx, source.ProviderID, publicationProjectionKey("release", releaseKey)); err != nil {
				return err
			}
		}
	}
	positionIDs = slices.Clone(positionIDs)
	slices.SortFunc(positionIDs, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	for _, id := range slices.Compact(positionIDs) {
		position, err := lockPublicationPosition(ctx, tx, releaseID, id)
		if err != nil {
			return err
		}
		if err := lockPublicationLocalBinding(ctx, tx, "track", position.TrackID); err != nil {
			return err
		}
		if err := lockPublicationTrackSources(ctx, tx, position.TrackID, sourceSelection); err != nil {
			return err
		}
		if err := lockPublicationSourceCandidateFacts(ctx, tx, position.TrackID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT artist_id FROM track_artist WHERE track_id=? ORDER BY position FOR SHARE`, position.TrackID); err != nil {
			return err
		}
		if position.RecordingID != nil {
			if err := lockPublicationLocalBinding(ctx, tx, "recording", *position.RecordingID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT artist_id FROM recording_artist WHERE recording_id=? ORDER BY position FOR SHARE`, *position.RecordingID); err != nil {
				return err
			}
		}
		if source.ID != uuid.Nil {
			edge, err := readFirstPublicationMusicBrainzEdge(ctx, tx, source, releaseID, id)
			if err != nil {
				return err
			}
			if edge != nil {
				if err := lockPublicationProjectionRead(ctx, tx, source.ProviderID, publicationProjectionKey("recording", edge.RecordingKey)); err != nil {
					return err
				}
			}
			if err := lockFirstPublicationCreditProjection(ctx, tx, source, releaseKey, edge); err != nil {
				return err
			}
		}
	}
	return nil
}

// The release and selected recording projection locks stabilize the credit
// membership while we guard artist cards, including artist-only provider
// credits and the selected embedded position. No sibling recording is needed.
func lockFirstPublicationCreditProjection(ctx context.Context, tx bun.Tx, source catalogProviderSource, releaseKey string, edge *firstPublicationMusicBrainzEdge) error {
	var artistKeys []string
	if err := tx.NewRaw(`SELECT DISTINCT artist.provider_key FROM provider_source_release_artist_credit credit
		JOIN provider_release release ON release.provider_id=credit.provider_id AND release.id=credit.release_id
		JOIN provider_artist artist ON artist.provider_id=credit.provider_id AND artist.id=credit.artist_id
		WHERE credit.provider_source_id=? AND credit.provider_id=? AND release.provider_key=?`,
		source.ID, source.ProviderID, releaseKey).Scan(ctx, &artistKeys); err != nil {
		return err
	}
	if edge != nil {
		var more []string
		if err := tx.NewRaw(`SELECT DISTINCT lower(credit->'artist'->>'id')
			FROM (SELECT entity.fields->'artist-credit' AS credits FROM provider_source_entity entity
				WHERE entity.provider_source_id=? AND entity.provider_id=? AND entity.entity_kind='recording' AND entity.provider_key=?
				UNION ALL
				SELECT `+providerTrackArtistCredits+` FROM provider_source_entity entity
				CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(entity.fields->'normalized_tracks')='array'
					THEN entity.fields->'normalized_tracks' ELSE '[]'::jsonb END) AS track
				WHERE entity.provider_source_id=? AND entity.provider_id=? AND entity.entity_kind='release' AND entity.provider_key=?
					AND track->>'medium'=?::text AND track->>'position'=?::text
					AND lower(track->>'recording_provider_key')=?
			) position_credits
			CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(credits)='array' THEN credits ELSE '[]'::jsonb END) AS credit
			WHERE credit->'artist'->>'id' IS NOT NULL`, source.ID, source.ProviderID, edge.RecordingKey,
			source.ID, source.ProviderID, releaseKey, edge.Medium, edge.Position, edge.RecordingKey).Scan(ctx, &more); err != nil {
			return err
		}
		artistKeys = append(artistKeys, more...)
	}
	for i, artist := range artistKeys {
		artistKeys[i] = publicationProjectionKey("artist", artist)
	}
	return lockPublicationProjectionRead(ctx, tx, source.ProviderID, artistKeys...)
}

// Desired credit overrides may refer to artists outside the factual credit
// edges. Discover exactly those hydrated identities from the snapshot, then
// validate that the context did not change while acquiring their locks.
func readGuardedFirstPublicationContext(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, result **LibraryFirstPublicationContext) error {
	var initial *LibraryFirstPublicationContext
	if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, positionID, &initial, true); err != nil {
		return err
	}
	var artists []uuid.UUID
	for _, credits := range [][]librarymetadata.ArtistCredit{
		initial.ReleasePrimaryCredits, initial.PositionPrimaryCredits, initial.Tags.Release.Artist, initial.Tags.Position.Artist,
	} {
		for _, credit := range credits {
			if id, err := uuid.Parse(credit.ArtistID); err == nil {
				artists = append(artists, id)
			}
		}
	}
	for _, artist := range initial.GenreArtists {
		artists = append(artists, artist.ArtistID)
	}
	if len(artists) == 0 {
		*result = initial
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM local_artist WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`, bun.List(artists)); err != nil {
		return err
	}
	if err := lockPublicationArtistBindings(ctx, tx, artists); err != nil {
		return err
	}
	if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, positionID, result, true); err != nil {
		return err
	}
	// Unrelated namespace activity is not a change to the catalog/source
	// witness. Admission will arbitrate the actual keys it uses at reservation.
	initial.NamespaceClaims = (*result).NamespaceClaims
	if !reflect.DeepEqual(initial, *result) {
		return fmt.Errorf("guard first publication context: snapshot changed: %w", ErrPublicationAdmissionConflict)
	}
	return nil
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

func lockPublicationPosition(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID) (reconciliationPosition, error) {
	var position reconciliationPosition
	err := tx.NewRaw(`SELECT release_id,track_id,recording_id FROM release_track WHERE id=? AND release_id=? FOR UPDATE NOWAIT`,
		positionID, releaseID).Scan(ctx, &position)
	if err == sql.ErrNoRows {
		return position, ErrPublicationAdmissionConflict
	}
	return position, err
}

func lockPublicationTrackSources(ctx context.Context, tx bun.Tx, trackID uuid.UUID, update bool) error {
	mode := ` FOR SHARE`
	if update {
		mode = ` FOR UPDATE`
	}
	_, err := tx.ExecContext(ctx, `SELECT id FROM track_source WHERE track_id=? ORDER BY id`+mode, trackID)
	return err
}

// track_source is already fenced from the local-track side. Lock variant
// parents before reading identities so a new work cannot enter the set. Work
// parents likewise fence a missing probe step. These facts can also be held
// by analysis which acquires them in root / location / work order: where a
// writer already owns a row, retry the whole read instead of waiting while
// holding some of that writer's later rows.
func lockPublicationSourceCandidateFacts(ctx context.Context, tx bun.Tx, trackID uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT variant.id FROM media_variant variant
		WHERE EXISTS(SELECT 1 FROM track_source association WHERE association.track_id=? AND association.media_variant_id=variant.id)
		ORDER BY variant.id FOR UPDATE NOWAIT`, trackID); err != nil {
		return err
	}
	var workIDs []uuid.UUID
	if err := tx.NewRaw(`SELECT identity.work_id FROM source_work_variant_identity identity
		WHERE EXISTS(SELECT 1 FROM track_source association WHERE association.track_id=? AND association.media_variant_id=identity.media_variant_id)
		ORDER BY identity.work_id FOR SHARE NOWAIT`, trackID).Scan(ctx, &workIDs); err != nil {
		return err
	}
	if len(workIDs) != 0 {
		// Read work before following mutable pointers to locations/results.
		if _, err := tx.ExecContext(ctx, `SELECT id FROM source_analysis_work WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`, bun.List(workIDs)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT root.id FROM source_root root
			WHERE EXISTS(SELECT 1 FROM source_analysis_work work WHERE work.id IN (?) AND work.source_root_id=root.id)
			ORDER BY root.id FOR SHARE NOWAIT`, bun.List(workIDs)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT location.id FROM source_location location
			WHERE EXISTS(SELECT 1 FROM source_analysis_work work WHERE work.id IN (?) AND work.current_location_id=location.id)
			ORDER BY location.id FOR SHARE NOWAIT`, bun.List(workIDs)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT work_id FROM source_analysis_step WHERE work_id IN (?) AND step='probe'
			ORDER BY work_id FOR SHARE NOWAIT`, bun.List(workIDs)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT variant.id FROM media_variant variant
			WHERE EXISTS(SELECT 1 FROM source_analysis_step step WHERE step.work_id IN (?) AND step.step='probe' AND step.success_probe_variant_id=variant.id)
			ORDER BY variant.id FOR SHARE NOWAIT`, bun.List(workIDs)); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `SELECT result.id FROM media_metadata_result result
		WHERE EXISTS(SELECT 1 FROM track_source association WHERE association.track_id=? AND association.source_metadata_result_id=result.id)
		ORDER BY result.id FOR SHARE NOWAIT`, trackID)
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
