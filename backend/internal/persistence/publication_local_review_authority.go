package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"

	"github.com/google/uuid"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// Snapshot readers only inspect authority. Admission, the final install permit
// and scope settlement serialize with review, edition selection and demand.
func checkLocalReviewAuthority(ctx context.Context, tx bun.Tx, release, position, epoch uuid.UUID, input PublicationInputs, lock bool) error {
	provider := input.ProviderTags
	refresh := provider.Refresh
	if refresh.ObservedGeneration <= 0 {
		return ErrPublicationAdmissionConflict
	}
	if lock {
		if err := lockLocalReviewInputs(ctx, tx, release, position); err != nil {
			return err
		}
	}
	query := `SELECT r.requested_generation FROM publication_reconciliation_request r
		JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id)
		WHERE r.output_epoch=? AND r.position_id=? AND d.scope=?`
	if lock {
		query += " FOR SHARE"
	}
	var generation int64
	err := tx.NewRaw(query, epoch, position, localReviewScope).Scan(ctx, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return fmt.Errorf("read Local review generation: %w", err)
	}
	if generation != refresh.ObservedGeneration {
		return ErrPublicationAdmissionConflict
	}
	pending, err := hasLocalReviewScope(ctx, tx, position, epoch)
	if err != nil {
		return err
	}
	if !pending {
		return ErrPublicationAdmissionConflict
	}
	choice, err := readMetadataEdition(ctx, tx, release, position)
	if err != nil {
		return err
	}
	if choice.Code != "local" || choice.ProviderTrackID == uuid.Nil || choice.ProviderReleaseID != refresh.LocalEditionID ||
		!provider.MetadataSource.matches(choice) {
		return ErrPublicationAdmissionConflict
	}
	query = `SELECT setting_value FROM app_setting WHERE setting_name=?`
	if lock {
		query += " FOR SHARE"
	}
	var template string
	err = tx.NewRaw(query, appsettings.PublicationPathTemplateKey).Scan(ctx, &template)
	if errors.Is(err, sql.ErrNoRows) {
		template = *appsettings.DefaultRuntimeSettingsExpected().PublicationPathTemplate
	} else if err != nil {
		return fmt.Errorf("read Local review template: %w", err)
	}
	if template != refresh.PathTemplate {
		return ErrPublicationAdmissionConflict
	}
	var library *LibraryPublicationContext
	if err := readLibraryPublicationContextTx(ctx, tx, release, position, &library); err != nil {
		if errors.Is(err, ErrPublicationPositionNotFound) || errors.Is(err, sql.ErrNoRows) {
			return ErrPublicationAdmissionConflict
		}
		return err
	}
	if library.ActiveEpoch != epoch || library.Current == nil || !providerTagCurrent(library.Current.Record, input, epoch) {
		return ErrPublicationAdmissionConflict
	}
	// CURRENT needs only the effective tags and path, without source discovery.
	first := &LibraryFirstPublicationContext{Library: library, TemplateTokens: make(map[string]string)}
	if err := readFirstPublicationTagsForEdition(ctx, tx, first, &firstPublicationPosition{}, choice); err != nil {
		if errors.Is(err, ErrIncomingMatchConflict) || errors.Is(err, sql.ErrNoRows) {
			return ErrPublicationAdmissionConflict
		}
		return err
	}
	live, desired, err := LocalReviewTagInput(first, template)
	if errors.Is(err, ErrLocalOutputUnconfirmed) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return err
	}
	// The service resolves collisions. Compare the rendering inputs here and
	// prove the exact destination against the reserved manifest separately.
	if !live.localReview() || live.Refresh.LocalEditionID != refresh.LocalEditionID ||
		live.AuthorityRevision != provider.AuthorityRevision || !maps.Equal(live.Refresh.AfterPathTokens, refresh.AfterPathTokens) ||
		!reflect.DeepEqual(live.Patch, provider.Patch) || !reflect.DeepEqual(live.ProtectedKeys, provider.ProtectedKeys) ||
		!sameProviderNotices(live.Notices, provider.Notices) || !reflect.DeepEqual(desired, input.DesiredTags) {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

func lockLocalReviewInputs(ctx context.Context, tx bun.Tx, release, position uuid.UUID) error {
	published, err := lockMatchingAlbumCurrent(ctx, tx, release)
	if err != nil {
		return err
	}
	if !published {
		return ErrPublicationAdmissionConflict
	}
	// The parent locks exclude new pins. Protect existing decisions too.
	if _, err := tx.ExecContext(ctx, `SELECT position_id FROM metadata_edition
		WHERE release_id=? AND (position_id IS NULL OR position_id=?) ORDER BY position_id FOR SHARE`, release, position); err != nil {
		return fmt.Errorf("lock Local review edition: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT decision_id FROM metadata_edition_track
		WHERE release_id=? AND position_id=? ORDER BY decision_id FOR SHARE`, release, position); err != nil {
		return fmt.Errorf("lock Local review pair: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT t.id FROM release_track p JOIN local_track t ON t.id=p.track_id
		WHERE p.id=? AND p.release_id=? FOR SHARE OF t`, position, release); err != nil {
		return fmt.Errorf("lock Local review track: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT r.id FROM release_track p JOIN local_recording r ON r.id=p.recording_id
		WHERE p.id=? AND p.release_id=? FOR SHARE OF r`, position, release); err != nil {
		return fmt.Errorf("lock Local review recording: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT revision FROM position_source_authority WHERE position_id=? FOR SHARE`, position); err != nil {
		return fmt.Errorf("lock Local review source authority: %w", err)
	}
	return nil
}
