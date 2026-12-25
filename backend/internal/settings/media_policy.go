package settings

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

const MediaPolicyKey = "media_provider_policy"

var ErrMediaPolicy = errors.New("invalid media provider policy")

func defaultMediaPolicy() domain.MediaPolicy {
	return domain.MediaPolicy{
		LyricsMode:   domain.DefaultLyricsMode,
		Lyrics:       []string{"lrclib"},
		Covers:       []string{"apple_music", "caa"},
		ArtistImages: []string{"apple_music", "wikimedia"},
		RefreshHours: map[string]int{"lrclib": 168, "apple_music": 168, "caa": 168, "wikimedia": 168},
	}
}

func validOrder(order, supported []string) bool {
	if order == nil || len(order) > len(supported) {
		return false
	}
	for i, code := range order {
		if !slices.Contains(supported, code) || slices.Contains(order[:i], code) {
			return false
		}
	}
	return true
}

func validLyricsMode(mode string) bool {
	return mode == "synced" || mode == "plain" || mode == "any"
}

func validateMediaPolicy(policy domain.MediaPolicy) error {
	defaults := defaultMediaPolicy()
	if !validOrder(policy.Lyrics, defaults.Lyrics) || !validOrder(policy.Covers, defaults.Covers) ||
		!validOrder(policy.ArtistImages, defaults.ArtistImages) ||
		!validLyricsMode(policy.LyricsMode) ||
		len(policy.RefreshHours) != len(defaults.RefreshHours) {
		return ErrMediaPolicy
	}
	for provider := range defaults.RefreshHours {
		if hours := policy.RefreshHours[provider]; hours < 1 || hours > 2562047 {
			return ErrMediaPolicy
		}
	}
	return nil
}

// GetMediaPolicy reads the existing LRCLIB switch and category settings together.
func (r *Registry) GetMediaPolicy(ctx context.Context) (domain.MediaPolicy, error) {
	var values map[string]string
	if store, ok := r.store.(interface {
		GetMediaSettings(context.Context) (map[string]string, error)
	}); ok {
		var err error
		values, err = store.GetMediaSettings(ctx)
		if err != nil {
			return domain.MediaPolicy{}, err
		}
	} else {
		values = make(map[string]string)
		for _, key := range []string{MediaPolicyKey, LRCLIBEnabledKey} {
			value, found, err := r.store.Get(ctx, key)
			if err != nil {
				return domain.MediaPolicy{}, err
			}
			if found {
				values[key] = value
			}
		}
	}
	return ParseMediaPolicy(values)
}

func ParseMediaPolicy(values map[string]string) (domain.MediaPolicy, error) {
	policy := defaultMediaPolicy()
	if raw, ok := values[MediaPolicyKey]; ok {
		policy = domain.MediaPolicy{}
		if err := json.Unmarshal([]byte(raw), &policy); err != nil {
			return domain.MediaPolicy{}, err
		}
	}
	enabled, err := parseSnapshotSetting(values, lrclibSetting)
	if err != nil {
		return domain.MediaPolicy{}, err
	}
	policy.Lyrics = []string{}
	if enabled {
		policy.Lyrics = append(policy.Lyrics, "lrclib")
	}
	return policy, validateMediaPolicy(policy)
}

func (r *Registry) SetMediaPolicy(ctx context.Context, policy domain.MediaPolicy) error {
	if err := validateMediaPolicy(policy); err != nil {
		return err
	}
	enabled := len(policy.Lyrics) > 0
	// Keep a single authority for the switch used by admission and publication.
	policy.Lyrics = nil
	raw, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return r.store.SetMany(ctx, map[string]string{MediaPolicyKey: string(raw), LRCLIBEnabledKey: strconv.FormatBool(enabled)})
}

// ParseLyricsPolicy projects only settings that can affect publication.
func ParseLyricsPolicy(values map[string]string) (bool, string, error) {
	enabled, err := parseSnapshotSetting(values, lrclibSetting)
	if err != nil {
		return false, "", err
	}
	mode := domain.DefaultLyricsMode
	if raw, ok := values[MediaPolicyKey]; ok {
		var policy struct {
			Mode string `json:"lyrics_mode"`
		}
		if json.Unmarshal([]byte(raw), &policy) != nil || !validLyricsMode(policy.Mode) {
			return false, "", ErrMediaPolicy
		}
		mode = policy.Mode
	}
	return enabled, mode, nil
}
