package persistence

import (
	"context"
	"fmt"
	"maps"
	"slices"

	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

func matchesMusicBrainzRefreshDestination(manifest []PublicationNamespaceNode, expected string) bool {
	matched := false
	for _, node := range manifest {
		if node.NodeKind != "file" {
			continue
		}
		if matched || node.RelativePath != expected {
			return false
		}
		matched = true
	}
	return matched
}

func validateMusicBrainzRefreshPathTemplateTx(ctx context.Context, tx bun.Tx, input PublicationInputs) error {
	refresh := input.ProviderTags.Refresh
	if refresh == nil || refresh.TargetRelativePath == input.Rewrite.RelativePath {
		return nil
	}
	// The output admission gate fixes the root and epoch. Check the template
	// too, so a settings save between rendering and admission cannot move
	// a file under a stale template.
	var rows []struct {
		Name  string `bun:"setting_name"`
		Value string `bun:"setting_value"`
	}
	if err := tx.NewRaw(`SELECT setting_name,setting_value FROM app_setting
		WHERE setting_name IN ('output_directory','output_case_sensitive','output_unicode_normalization',
			'tools_directory','publication_format','publication_path_template',
			'active_ffmpeg_installation_id','active_fpcalc_installation_id')
		ORDER BY setting_name`).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("read MusicBrainz refresh planning settings: %w", err)
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Name] = row.Value
	}
	settings, err := appsettings.ParsePublicationPlanningValues(values)
	if err != nil {
		return fmt.Errorf("validate MusicBrainz refresh planning settings: %w", err)
	}
	if settings.PublicationPathTemplate != refresh.PathTemplate {
		return fmt.Errorf("MusicBrainz refresh path template changed: %w", ErrPublicationAdmissionConflict)
	}
	return nil
}

func validateMusicBrainzDeltaAdmissionTx(
	ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate, input PublicationInputs,
) error {
	provider := input.ProviderTags
	refresh := provider.Refresh
	delta, err := readPublicationMusicBrainzDeltaTx(ctx, tx, guard)
	if err != nil {
		return err
	}
	if delta == nil || delta.CatalogSwitch != refresh.CatalogSwitch || delta.Digest() != refresh.DeltaDigest ||
		delta.ProviderSourceID != provider.ProviderSourceID || delta.Endpoint != provider.Endpoint ||
		delta.ConfigurationIdentity != provider.ConfigurationIdentity || delta.ReleaseKey != refresh.ReleaseKey || delta.TrackKey != refresh.TrackKey {
		return fmt.Errorf("MusicBrainz refresh delta changed: %w", ErrPublicationAdmissionConflict)
	}
	for key, values := range provider.Patch {
		expected, included := delta.AfterTags[key]
		if !included || !slices.Equal(expected, values) {
			return fmt.Errorf("MusicBrainz refresh field was not part of the accepted diff: %w", ErrPublicationAdmissionConflict)
		}
	}
	if refresh.TargetRelativePath != input.Rewrite.RelativePath {
		if refresh.PathTemplate != delta.PathTemplate || maps.Equal(delta.BeforePathTokens, delta.AfterPathTokens) ||
			!maps.Equal(delta.AfterPathTokens, refresh.AfterPathTokens) {
			return fmt.Errorf("MusicBrainz refresh move has no accepted change for the frozen template: %w", ErrPublicationAdmissionConflict)
		}
	}
	return nil
}
