package persistence

import (
	"slices"

	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

var publicationPlanningKeys = []string{
	appsettings.ToolsDirectoryKey, appsettings.OutputDirectoryKey, appsettings.OutputCaseSensitiveKey,
	appsettings.OutputUnicodeNormalizationKey, appsettings.PublicationFormatKey, appsettings.PublicationPathTemplateKey,
	appsettings.PublicationAutoCompleteAlbumsKey, appsettings.LRCLIBEnabledKey, appsettings.MediaPolicyKey, appsettings.ActiveFFmpegInstallationKey,
	appsettings.ActiveFPCalcInstallationKey, appsettings.MatchingPairThresholdKey,
}

func firstPublicationPlanningSetting(name string) bool {
	return slices.Contains(publicationPlanningKeys, name)
}
