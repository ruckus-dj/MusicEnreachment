//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestConditionalRuntimeUpdateRejectsStaleBaselineAndPreservesOtherSettings(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	repository := NewSettingsRepository(db)
	if err := repository.SetMany(ctx, map[string]string{
		settings.PublicationRemoveSourcesKey: "false",
	}); err != nil {
		t.Fatal(err)
	}
	defaultFormat := ""
	if err := repository.UpdateRuntimeIfCurrent(ctx, "", "", settings.RuntimeSettingsExpected{
		PublicationFormat: &defaultFormat,
	}, map[string]string{settings.PublicationFormatKey: "mka"}); err != nil {
		t.Fatalf("save against absent-row default: %v", err)
	}

	baselineFormat := "mka"
	if err := repository.UpdateRuntimeIfCurrent(ctx, "", "", settings.RuntimeSettingsExpected{
		PublicationFormat: &baselineFormat,
	}, map[string]string{settings.PublicationFormatKey: "source"}); err != nil {
		t.Fatalf("save against valid baseline: %v", err)
	}

	if err := repository.SetMany(ctx, map[string]string{
		settings.PublicationFormatKey:        "m4a",
		settings.PublicationRemoveSourcesKey: "true",
	}); err != nil {
		t.Fatal(err)
	}
	staleFormat := "source"
	err := repository.UpdateRuntimeIfCurrent(ctx, "", "", settings.RuntimeSettingsExpected{
		PublicationFormat: &staleFormat,
	}, map[string]string{settings.PublicationFormatKey: "mka"})
	if !errors.Is(err, settings.ErrSettingsConflict) {
		t.Fatalf("stale update error = %v, want settings conflict", err)
	}
	if got, _, err := repository.Get(ctx, settings.PublicationFormatKey); err != nil || got != "m4a" {
		t.Fatalf("format after stale update = %q, err=%v, want m4a", got, err)
	}
	if got, _, err := repository.Get(ctx, settings.PublicationRemoveSourcesKey); err != nil || got != "true" {
		t.Fatalf("unrelated setting after stale update = %q, err=%v, want true", got, err)
	}

	replacementFormat := "m4a"
	if err := repository.UpdateRuntimeIfCurrent(ctx, "", "", settings.RuntimeSettingsExpected{
		PublicationFormat: &replacementFormat,
	}, map[string]string{settings.PublicationFormatKey: "source"}); err != nil {
		t.Fatalf("replace against current baseline: %v", err)
	}
	if got, _, err := repository.Get(ctx, settings.PublicationFormatKey); err != nil || got != "source" {
		t.Fatalf("format after replacement = %q, err=%v, want source", got, err)
	}
	if got, _, err := repository.Get(ctx, settings.PublicationRemoveSourcesKey); err != nil || got != "true" {
		t.Fatalf("unrelated setting after replacement = %q, err=%v, want true", got, err)
	}

	initialThrottle := false
	newThrottle := true
	publicMode, emptyURL := "public", ""
	selfHostedMode, musicBrainzURL := "self-hosted", "https://mb.example.org"
	if err := repository.UpdateMusicBrainzSettingsIfCurrent(ctx, settings.MusicBrainzSettingsExpected{
		Mode: &publicMode, BaseURL: &emptyURL, SelfHostedThrottle: &initialThrottle,
	}, &selfHostedMode, &musicBrainzURL, &newThrottle, nil); err != nil {
		t.Fatalf("save MusicBrainz target and throttle against valid baseline: %v", err)
	}
	if got, _, err := repository.Get(ctx, settings.MusicBrainzBaseURLKey); err != nil || got != "https://mb.example.org" {
		t.Fatalf("MusicBrainz target after update = %q, err=%v", got, err)
	}
	if got, _, err := repository.Get(ctx, settings.MusicBrainzSelfHostedThrottleKey); err != nil || got != "true" {
		t.Fatalf("MusicBrainz throttle after update = %q, err=%v", got, err)
	}
	if _, exists, err := repository.Get(ctx, settings.MusicBrainzSelfHostedDelayKey); err != nil || exists {
		t.Fatalf("omitted MusicBrainz delay presence=%v err=%v, want absent", exists, err)
	}

	staleThrottle := false
	otherURL := "https://other.example.org"
	err = repository.UpdateMusicBrainzSettingsIfCurrent(ctx, settings.MusicBrainzSettingsExpected{
		Mode: &selfHostedMode, BaseURL: &musicBrainzURL, SelfHostedThrottle: &staleThrottle,
	}, &selfHostedMode, &otherURL, &staleThrottle, nil)
	if !errors.Is(err, settings.ErrSettingsConflict) {
		t.Fatalf("stale MusicBrainz update error = %v, want settings conflict", err)
	}
	if got, _, err := repository.Get(ctx, settings.MusicBrainzBaseURLKey); err != nil || got != "https://mb.example.org" {
		t.Fatalf("MusicBrainz target changed on stale update = %q, err=%v", got, err)
	}
	if got, _, err := repository.Get(ctx, settings.MusicBrainzSelfHostedThrottleKey); err != nil || got != "true" {
		t.Fatalf("MusicBrainz throttle changed on stale update = %q, err=%v", got, err)
	}
}

func TestMusicBrainzMetadataTTLConditionalUpdate(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	repository := NewSettingsRepository(db)
	registry := settings.New(repository, nil)
	if _, err := registry.SetSetupMusicBrainzConfig(ctx, "public", ""); err != nil {
		t.Fatal(err)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetMusicBrainzVerified(ctx, config); err != nil {
		t.Fatal(err)
	}
	original, err := registry.ReadRuntimeSettings(ctx)
	if err != nil || original.MusicBrainzMetadataTTLHours != 336 ||
		original.MusicBrainzConfigIdentity == "" || original.MusicBrainzVerifiedAt == nil {
		t.Fatalf("default snapshot = %+v, %v", original, err)
	}
	old, next := 336, 24
	expected := settings.MusicBrainzSettingsExpected{MetadataTTLHours: &old, MetadataTTLHoursUpdate: &next}
	identity, err := registry.UpdateMusicBrainzSettingsWithIdentity(ctx, expected, nil, nil, nil, nil)
	if err != nil || identity != original.MusicBrainzConfigIdentity {
		t.Fatalf("update identity = %q, %v", identity, err)
	}
	got, err := registry.ReadRuntimeSettings(ctx)
	if err != nil || got.MusicBrainzMetadataTTLHours != 24 || got.MusicBrainzConfigIdentity != original.MusicBrainzConfigIdentity ||
		got.MusicBrainzVerifiedAt == nil || !got.MusicBrainzVerifiedAt.Equal(*original.MusicBrainzVerifiedAt) {
		t.Fatalf("updated snapshot = %+v, %v", got, err)
	}
	value, err := registry.GetMusicBrainzMetadataTTLHours(ctx)
	if err != nil || value != 24 {
		t.Fatalf("getter = %d, %v", value, err)
	}
	throttle := true
	oldThrottle := false
	expected.SelfHostedThrottle = &oldThrottle
	if _, err := registry.UpdateMusicBrainzSettingsWithIdentity(ctx, expected, nil, nil, &throttle, nil); !errors.Is(err, settings.ErrSettingsConflict) {
		t.Fatalf("stale update = %v", err)
	}
	got, err = registry.ReadRuntimeSettings(ctx)
	if err != nil || got.MusicBrainzMetadataTTLHours != 24 || got.MusicBrainzSelfHostedThrottle ||
		got.MusicBrainzConfigIdentity != original.MusicBrainzConfigIdentity ||
		got.MusicBrainzVerifiedAt == nil || !got.MusicBrainzVerifiedAt.Equal(*original.MusicBrainzVerifiedAt) {
		t.Fatalf("stale update changed settings: %+v, %v", got, err)
	}
}
