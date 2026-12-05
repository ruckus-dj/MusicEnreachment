package settings

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type settingDefinition[T any] struct {
	name       string
	kind       string
	parse      func(string) (T, error)
	serialize  func(T) string
	validate   func(T) error
	defaultVal *T
	mutable    bool
	sensitive  bool
}

type settingMetadata struct {
	name       string
	kind       string
	hasDefault bool
	mutable    bool
	sensitive  bool
}

type registeredSetting interface {
	metadata() settingMetadata
}

func (definition settingDefinition[T]) metadata() settingMetadata {
	return settingMetadata{
		name: definition.name, kind: definition.kind, hasDefault: definition.defaultVal != nil,
		mutable: definition.mutable, sensitive: definition.sensitive,
	}
}

func readSetting[T any](ctx context.Context, store Store, definition settingDefinition[T]) (T, bool, error) {
	raw, exists, err := store.Get(ctx, definition.name)
	if err != nil {
		var zero T
		return zero, false, err
	}
	value, err := parseSettingValue(definition, raw, exists)
	return value, exists, err
}

func parseSettingValue[T any](definition settingDefinition[T], raw string, exists bool) (T, error) {
	if !exists {
		if definition.defaultVal != nil {
			return *definition.defaultVal, nil
		}
		var zero T
		return zero, nil
	}
	value, err := definition.parse(raw)
	if err == nil && definition.validate != nil {
		err = definition.validate(value)
	}
	if err != nil {
		var zero T
		return zero, fmt.Errorf("invalid stored %s: %w", definition.name, err)
	}
	return value, nil
}

func serializeSetting[T any](definition settingDefinition[T], value T) (string, error) {
	if definition.validate != nil {
		if err := definition.validate(value); err != nil {
			return "", err
		}
	}
	raw := definition.serialize(value)
	if _, err := definition.parse(raw); err != nil {
		return "", err
	}
	return raw, nil
}

func parseIdentity(value string) (string, error) {
	if _, err := uuid.Parse(value); err != nil {
		return "", fmt.Errorf("invalid configuration identity: %w", err)
	}
	return value, nil
}

func parseDirectory(value string) (string, error) { return NormalizePath(value) }

func parsePublicationFormat(value string) (string, error) {
	if value != "source" && value != "mka" && value != "m4a" {
		return "", fmt.Errorf("publication format must be 'source', 'mka', or 'm4a'")
	}
	return value, nil
}

func parsePublicationPathTemplate(value string) (string, error) {
	if _, err := publication.ParseTemplate(value); err != nil {
		return "", err
	}
	return value, nil
}

func parseMusicBrainzMode(value string) (string, error) {
	if value != "public" && value != "self-hosted" {
		return "", fmt.Errorf("musicbrainz mode must be 'public' or 'self-hosted'")
	}
	return value, nil
}

func parseMusicBrainzURL(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("self-hosted mode requires valid HTTP(S) base URL")
	}
	return value, nil
}

func parseUnicodeNormalization(value string) (string, error) {
	switch value {
	case "none", "nfc", "nfd", "unknown":
		return value, nil
	default:
		return "", fmt.Errorf("invalid filesystem Unicode normalization")
	}
}

func parseLevel(value string) (string, error) {
	if _, ok := parseLogLevel(value); !ok {
		return "", fmt.Errorf("invalid log level %q", value)
	}
	return value, nil
}

func parsePlatformOS(value string) (string, error) {
	if value != "linux" && value != "darwin" && value != "windows" {
		return "", fmt.Errorf("unsupported instance OS")
	}
	return value, nil
}

func parsePlatformArch(value string) (string, error) {
	if value != "amd64" && value != "arm64" {
		return "", fmt.Errorf("unsupported instance architecture")
	}
	return value, nil
}

func textDefinition(name, kind string, parse func(string) (string, error), mutable bool) settingDefinition[string] {
	return settingDefinition[string]{
		name: name, kind: kind, parse: parse, serialize: func(value string) string { return value },
		mutable: mutable,
	}
}

func boolDefinition(name string) settingDefinition[bool] {
	return settingDefinition[bool]{
		name: name, kind: "bool", parse: strconv.ParseBool, serialize: strconv.FormatBool,
		mutable: true,
	}
}

func floatDefinition(name string, defaultValue float64, validate func(float64) error) settingDefinition[float64] {
	return settingDefinition[float64]{
		name: name, kind: "float", parse: func(value string) (float64, error) { return strconv.ParseFloat(value, 64) },
		serialize: func(value float64) string { return strconv.FormatFloat(value, 'f', -1, 64) },
		validate:  validate, defaultVal: &defaultValue, mutable: true,
	}
}

func timeDefinition(name string, mutable bool) settingDefinition[time.Time] {
	return settingDefinition[time.Time]{
		name: name, kind: "timestamp", parse: func(value string) (time.Time, error) {
			return time.Parse(time.RFC3339Nano, value)
		},
		serialize: func(value time.Time) string { return value.UTC().Format(time.RFC3339Nano) },
		mutable:   mutable,
	}
}

var (
	defaultPublic                        = "public"
	defaultInfo                          = "info"
	defaultTrue                          = true
	defaultFileConcurrency               = 4
	defaultMusicBrainzMetadataTTLHours   = DefaultMusicBrainzMetadataTTLHours
	defaultSelfHostedDelay               = 0.5
	defaultSelfHostedConcurrency         = 4
	defaultMatchingPairThreshold         = 0.70
	defaultPublicationPathTemplate       = `{ALBUM_PRIMARY_ARTIST} [{ALBUM_PRIMARY_ARTIST_MBID_PART | ALBUM_PRIMARY_ARTIST_ID}]/{ALBUM_TYPE | "Unclassified"}/{ALBUM_YEAR | "Unknown year"} - {ALBUM_NAME} [{ALBUM_MBID_PART | ALBUM_ID}]/{DISC_NUMBER:02}-{TRACK_NUMBER:02} - {TRACK_NAME}.{EXT}`
	defaultPublicationRemoveSources      = false
	defaultPublicationAutoCompleteAlbums = false

	platformOSSetting              = textDefinition(PlatformGOOSKey, "enum", parsePlatformOS, false)
	platformArchSetting            = textDefinition(PlatformGOARCHKey, "enum", parsePlatformArch, false)
	toolsRootSetting               = textDefinition(ToolsDirectoryKey, "path", parseDirectory, true)
	workRootSetting                = textDefinition(WorkDirectoryKey, "path", parseDirectory, true)
	outputRootSetting              = textDefinition(OutputDirectoryKey, "path", parseDirectory, true)
	outputCaseSetting              = boolDefinition(OutputCaseSensitiveKey)
	outputUnicodeSetting           = textDefinition(OutputUnicodeNormalizationKey, "enum", parseUnicodeNormalization, true)
	publicationSetting             = textDefinition(PublicationFormatKey, "enum", parsePublicationFormat, true)
	publicationPathTemplateSetting = settingDefinition[string]{
		name: PublicationPathTemplateKey, kind: "template", parse: parsePublicationPathTemplate,
		serialize: func(value string) string { return value }, defaultVal: &defaultPublicationPathTemplate, mutable: true,
	}
	publicationRemoveSourcesSetting = settingDefinition[bool]{
		name: PublicationRemoveSourcesKey, kind: "bool", parse: strconv.ParseBool,
		serialize: strconv.FormatBool, defaultVal: &defaultPublicationRemoveSources, mutable: true,
	}
	publicationAutoCompleteAlbumsSetting = settingDefinition[bool]{
		name: PublicationAutoCompleteAlbumsKey, kind: "bool", parse: strconv.ParseBool,
		serialize: strconv.FormatBool, defaultVal: &defaultPublicationAutoCompleteAlbums, mutable: true,
	}
	musicBrainzModeSetting = settingDefinition[string]{
		name: MusicBrainzModeKey, kind: "enum", parse: parseMusicBrainzMode,
		serialize: func(value string) string { return value }, defaultVal: &defaultPublic, mutable: true,
	}
	musicBrainzURLSetting      = textDefinition(MusicBrainzBaseURLKey, "url", parseMusicBrainzURL, true)
	musicBrainzIdentitySetting = textDefinition(MusicBrainzConfigIdentityKey, "uuid", parseIdentity, true)
	musicBrainzVerifiedSetting = timeDefinition(MusicBrainzVerifiedAtKey, true)
	lrclibSetting              = settingDefinition[bool]{
		name: LRCLIBEnabledKey, kind: "bool", parse: strconv.ParseBool,
		serialize: strconv.FormatBool, defaultVal: &defaultTrue, mutable: true,
	}
	sha256Setting = settingDefinition[bool]{
		name: SHA256EnabledKey, kind: "bool", parse: strconv.ParseBool,
		serialize: strconv.FormatBool, defaultVal: &defaultTrue, mutable: true,
	}
	musicBrainzSelfHostedThrottleSetting = settingDefinition[bool]{
		name: MusicBrainzSelfHostedThrottleKey, kind: "bool", parse: strconv.ParseBool,
		serialize: strconv.FormatBool, mutable: true,
	}
	musicBrainzSelfHostedDelaySetting = floatDefinition(MusicBrainzSelfHostedDelayKey, defaultSelfHostedDelay, func(value float64) error {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 60 {
			return fmt.Errorf("self-hosted MusicBrainz delay must be between 0 and 60 seconds")
		}
		return nil
	})
	musicBrainzSelfHostedConcurrencySetting = settingDefinition[int]{
		name: MusicBrainzSelfHostedConcurrencyKey, kind: "int",
		parse: strconv.Atoi, serialize: strconv.Itoa,
		validate: func(value int) error {
			if value < 1 || value > 32 {
				return fmt.Errorf("self-hosted MusicBrainz concurrency must be between 1 and 32")
			}
			return nil
		},
		defaultVal: &defaultSelfHostedConcurrency, mutable: true,
	}
	musicBrainzMetadataTTLHoursSetting = settingDefinition[int]{
		name: MusicBrainzMetadataTTLHoursKey, kind: "int",
		parse: strconv.Atoi, serialize: strconv.Itoa,
		validate: func(value int) error {
			if value < MinMusicBrainzMetadataTTLHours || value > MaxMusicBrainzMetadataTTLHours {
				return fmt.Errorf("MusicBrainz metadata TTL must be between %d and %d hours", MinMusicBrainzMetadataTTLHours, MaxMusicBrainzMetadataTTLHours)
			}
			return nil
		},
		defaultVal: &defaultMusicBrainzMetadataTTLHours, mutable: true,
	}
	sourceFileConcurrencySetting = settingDefinition[int]{
		name: SourceFileConcurrencyKey, kind: "int",
		parse: strconv.Atoi, serialize: strconv.Itoa,
		validate: func(value int) error {
			if value < 1 || value > MaxBackgroundWorkers {
				return fmt.Errorf("source file concurrency must be between 1 and %d", MaxBackgroundWorkers)
			}
			return nil
		},
		defaultVal: &defaultFileConcurrency, mutable: true,
	}
	matchingPairThresholdSetting = floatDefinition(MatchingPairThresholdKey, defaultMatchingPairThreshold, func(value float64) error {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
			return fmt.Errorf("matching pair threshold must be between 0 and 1")
		}
		return nil
	})
	logSetting = settingDefinition[string]{
		name: LogLevelKey, kind: "enum", parse: parseLevel,
		serialize: func(value string) string { return value }, defaultVal: &defaultInfo, mutable: true,
	}
	activeFFmpegSetting = settingDefinition[uuid.UUID]{
		name: ActiveFFmpegInstallationKey, kind: "uuid", parse: uuid.Parse,
		serialize: uuid.UUID.String, mutable: true,
		validate: func(id uuid.UUID) error {
			if id == uuid.Nil {
				return fmt.Errorf("active installation ID must not be nil")
			}
			return nil
		},
	}
	activeFPCalcSetting = settingDefinition[uuid.UUID]{
		name: ActiveFPCalcInstallationKey, kind: "uuid", parse: uuid.Parse,
		serialize: uuid.UUID.String, mutable: true,
		validate: func(id uuid.UUID) error {
			if id == uuid.Nil {
				return fmt.Errorf("active installation ID must not be nil")
			}
			return nil
		},
	}
	setupCompletedSetting = timeDefinition(SetupCompletedAtKey, false)
)

var registeredSettings = []registeredSetting{
	platformOSSetting, platformArchSetting, toolsRootSetting, workRootSetting, outputRootSetting,
	outputCaseSetting, outputUnicodeSetting, publicationSetting, publicationPathTemplateSetting, publicationRemoveSourcesSetting,
	publicationAutoCompleteAlbumsSetting,
	musicBrainzModeSetting, musicBrainzURLSetting, musicBrainzIdentitySetting,
	musicBrainzVerifiedSetting, lrclibSetting, sha256Setting, logSetting,
	activeFFmpegSetting, activeFPCalcSetting, sourceFileConcurrencySetting, musicBrainzMetadataTTLHoursSetting,
	matchingPairThresholdSetting,
	musicBrainzSelfHostedThrottleSetting, musicBrainzSelfHostedDelaySetting,
	musicBrainzSelfHostedConcurrencySetting, backgroundLoadSetting, setupCompletedSetting,
}
