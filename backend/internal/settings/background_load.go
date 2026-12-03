package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
)

const (
	backgroundLoadKey    = "background_load"
	MaxBackgroundWorkers = 32
)

// BackgroundLoadSettings are the independently editable queue and process
// limits. The existing source-file setting governs the source analysis queue.
type BackgroundLoadSettings struct {
	QueueWorkers                     map[string]int `json:"queue_workers"`
	SubprocessLimit                  int            `json:"subprocess_limit" minimum:"1" maximum:"32"`
	MusicBrainzSelfHostedConcurrency int            `json:"musicbrainz_self_hosted_concurrency" minimum:"1" maximum:"32"`
}

const publicationPreparationQueue = "publication-preparation"

type backgroundLoad struct {
	QueueWorkers    map[string]int `json:"queue_workers"`
	SubprocessLimit int            `json:"subprocess_limit"`
}

var defaultBackgroundLoad = backgroundLoad{
	QueueWorkers: map[string]int{
		"source-scan":             1,
		"matching-local":          1,
		"publication-preparation": 2,
		"publication-assets":      1,
		"library-artist-photo":    2,
		"library-release-covers":  1,
		"provider-acoustid":       1,
	},
	SubprocessLimit: 4,
}

func DefaultBackgroundLoadSettings() BackgroundLoadSettings {
	return backgroundLoadSettings(defaultBackgroundLoad, defaultSelfHostedConcurrency)
}

var backgroundLoadSetting = settingDefinition[backgroundLoad]{
	name: backgroundLoadKey, kind: "json", mutable: true, defaultVal: &defaultBackgroundLoad,
	parse: func(value string) (backgroundLoad, error) {
		var decoded backgroundLoad
		err := json.Unmarshal([]byte(value), &decoded)
		if err == nil {
			normalizeBackgroundQueueWorkers(decoded.QueueWorkers)
		}
		return decoded, err
	},
	serialize: func(value backgroundLoad) string {
		encoded, err := json.Marshal(value)
		if err != nil {
			// Only integer fields and a string-to-integer map can be encoded.
			panic(err)
		}
		return string(encoded)
	},
	validate: validateBackgroundLoad,
}

// normalizeBackgroundQueueWorkers fills the new preparation limit when reading
// a persisted value written before that queue existed. Incoming API updates
// must already contain the exact configurable key set and are validated before
// serialization, so this fallback cannot hide a missing field in a new draft.
func normalizeBackgroundQueueWorkers(workers map[string]int) {
	if workers == nil {
		return
	}
	if _, exists := workers[publicationPreparationQueue]; !exists {
		workers[publicationPreparationQueue] = defaultBackgroundLoad.QueueWorkers[publicationPreparationQueue]
	}
}

func validateBackgroundLoad(load backgroundLoad) error {
	if len(load.QueueWorkers) != len(defaultBackgroundLoad.QueueWorkers) {
		return fmt.Errorf("provide one worker limit for each configurable queue")
	}
	for queue := range defaultBackgroundLoad.QueueWorkers {
		count := load.QueueWorkers[queue]
		if count < 1 || count > MaxBackgroundWorkers {
			return fmt.Errorf("%s worker limit must be between 1 and %d", queue, MaxBackgroundWorkers)
		}
	}
	if load.SubprocessLimit < 1 || load.SubprocessLimit > MaxBackgroundWorkers {
		return fmt.Errorf("subprocess limit must be between 1 and %d", MaxBackgroundWorkers)
	}
	return nil
}

func backgroundLoadSettings(load backgroundLoad, selfHosted int) BackgroundLoadSettings {
	return BackgroundLoadSettings{
		QueueWorkers: maps.Clone(load.QueueWorkers), SubprocessLimit: load.SubprocessLimit,
		MusicBrainzSelfHostedConcurrency: selfHosted,
	}
}

func (r *Registry) ReadBackgroundLoadSettings(ctx context.Context) (BackgroundLoadSettings, error) {
	r.backgroundLoadMu.Lock()
	defer r.backgroundLoadMu.Unlock()
	return r.readBackgroundLoadSettings(ctx)
}

func (r *Registry) readBackgroundLoadSettings(ctx context.Context) (BackgroundLoadSettings, error) {
	load, _, err := readSetting(ctx, r.store, backgroundLoadSetting)
	if err != nil {
		return BackgroundLoadSettings{}, err
	}
	selfHosted, err := r.GetMusicBrainzSelfHostedConcurrency(ctx)
	if err != nil {
		return BackgroundLoadSettings{}, err
	}
	return backgroundLoadSettings(load, selfHosted), nil
}

var ErrInvalidBackgroundLoad = errors.New("invalid background load settings")

// UpdateBackgroundLoadSettings atomically saves the limits and applies them in
// commit order. A stale browser draft cannot overwrite newer limits.
func (r *Registry) UpdateBackgroundLoadSettings(
	ctx context.Context,
	values, expected BackgroundLoadSettings,
) error {
	load, err := serializeSetting(backgroundLoadSetting, backgroundLoad{
		QueueWorkers: values.QueueWorkers, SubprocessLimit: values.SubprocessLimit,
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBackgroundLoad, err)
	}
	selfHosted, err := serializeSetting(musicBrainzSelfHostedConcurrencySetting, values.MusicBrainzSelfHostedConcurrency)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBackgroundLoad, err)
	}

	r.backgroundLoadMu.Lock()
	defer r.backgroundLoadMu.Unlock()
	current, err := r.readBackgroundLoadSettings(ctx)
	if err != nil {
		return err
	}
	if current.SubprocessLimit != expected.SubprocessLimit ||
		current.MusicBrainzSelfHostedConcurrency != expected.MusicBrainzSelfHostedConcurrency ||
		!maps.Equal(current.QueueWorkers, expected.QueueWorkers) {
		return ErrSettingsConflict
	}
	if err := r.store.SetMany(ctx, map[string]string{
		backgroundLoadKey: load, MusicBrainzSelfHostedConcurrencyKey: selfHosted,
	}); err != nil {
		return err
	}
	if r.backgroundLoadObserver != nil {
		r.backgroundLoadObserver(values)
	}
	return nil
}

// SetBackgroundLoadObserver installs the process-local, post-commit applier.
func (r *Registry) SetBackgroundLoadObserver(apply func(BackgroundLoadSettings)) {
	r.backgroundLoadMu.Lock()
	defer r.backgroundLoadMu.Unlock()
	r.backgroundLoadObserver = apply
}
