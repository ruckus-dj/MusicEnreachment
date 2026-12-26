package persistence

import (
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"maps"
)

// ProviderOutput applies the separate acquisition receipt only after validating
// the metadata patch. A catalog patch itself can never write LYRICS.
func (input PublicationInputs) ProviderOutput(receipt *PublicationPreparedLyrics) (map[string][]string, PublicationAssetOutcomes, error) {
	tags := input.DesiredTags
	assets := input.ProviderTags.Current.Assets
	if !input.checkProviderLyrics() {
		return tags, assets, nil
	}
	if receipt == nil || receipt.Validate() != nil || (receipt.Source != "none" && receipt.Source != "lrclib") {
		return nil, assets, ErrPublicationAdmissionConflict
	}
	if receipt.KeepCurrent {
		return tags, assets, nil
	}
	tags = maps.Clone(tags)
	delete(tags, "LYRICS")
	assets.Lyrics = PublicationLyricsOutcome{State: PublicationAssetAbsent}
	if receipt.Lyrics != "" {
		tags["LYRICS"] = []string{receipt.Lyrics}
		assets.Lyrics = PublicationLyricsOutcome{State: PublicationAssetEmbedded, SHA256: receipt.SHA256, Format: lrclib.LyricsFormat(receipt.Lyrics)}
	}
	return tags, assets, nil
}
