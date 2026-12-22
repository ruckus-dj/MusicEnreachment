package persistence

import (
	"maps"
	"strconv"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

// BuildMusicBrainzPublicationPathTokens overlays accepted provider path facts
// on the CURRENT local basis. Locally protected tag fields retain the baseline.
// An exact MusicBrainz edge without a numeric position cannot supply a track
// number; other missing provider facts leave the baseline intact.
func BuildMusicBrainzPublicationPathTokens(context *PublicationProviderTagContext, base map[string]string, protectedKeys []string) map[string]string {
	tokens := maps.Clone(base)
	if tokens == nil {
		tokens = map[string]string{}
	}
	if context == nil {
		return tokens
	}
	protected := make(map[string]bool, len(protectedKeys))
	for _, key := range protectedKeys {
		protected[key] = true
	}
	fields, err := decodeFrozenObject(context.Release.Fields)
	if err != nil {
		return tokens
	}
	if !protected["TRACKNUMBER"] && publicationProviderPositionIsExact(*context) {
		delete(tokens, "TRACK_NUMBER")
		if number := acceptedPublicationTrackNumber(fields, context.Release.FieldEvidence, context.Position); number != nil {
			tokens["TRACK_NUMBER"] = strconv.Itoa(*number)
		}
	}
	if !protected["ALBUM"] && hasProviderFieldEvidence(context.Release.FieldEvidence, "title") {
		if title, present, err := acceptedProviderString(fields, "title"); err == nil && present && strings.TrimSpace(title) != "" {
			tokens["ALBUM_NAME"] = title
		}
	}
	if !protected["RELEASEDATE"] && hasProviderFieldEvidence(context.Release.FieldEvidence, "date") {
		if date, present, err := acceptedProviderString(fields, "date"); err == nil && present && librarymetadata.ValidPartialDate(date) {
			tokens["ALBUM_YEAR"] = date[:4]
		} else if musicBrainzExplicitEmptyString(fields["date"]) {
			delete(tokens, "ALBUM_YEAR")
		}
	}
	if hasProviderFieldEvidence(context.Release.FieldEvidence, "release-group") {
		group, present, err := acceptedProviderObject(fields, "release-group")
		if err == nil && present {
			primary, secondary := tokens["ALBUM_PRIMARY_TYPE"], []string(nil)
			changed := false
			if current := tokens["ALBUM_SECONDARY_TYPES"]; current != "" {
				secondary = strings.Split(current, ", ")
			}
			if !protected["RELEASETYPE"] {
				if value, present, err := acceptedProviderString(group, "primary-type"); err == nil && present && strings.TrimSpace(value) != "" {
					primary = value
					tokens["ALBUM_PRIMARY_TYPE"] = value
					changed = true
				} else if musicBrainzExplicitEmptyString(group["primary-type"]) {
					primary = ""
					delete(tokens, "ALBUM_PRIMARY_TYPE")
					changed = true
				}
			}
			if !protected["RELEASETYPES"] {
				if value, present, err := acceptedProviderStringList(group, "secondary-types"); err == nil && present && len(value) != 0 {
					secondary = value
					tokens["ALBUM_SECONDARY_TYPES"] = strings.Join(value, ", ")
					changed = true
				} else if musicBrainzExplicitEmptyList(group["secondary-types"]) {
					secondary = nil
					delete(tokens, "ALBUM_SECONDARY_TYPES")
					changed = true
				}
			}
			if changed {
				tokens["ALBUM_TYPE"] = firstPublicationAlbumType(primary, secondary)
			}
		} else if musicBrainzExplicitNull(fields["release-group"]) {
			if !protected["RELEASETYPE"] {
				delete(tokens, "ALBUM_PRIMARY_TYPE")
			}
			if !protected["RELEASETYPES"] {
				delete(tokens, "ALBUM_SECONDARY_TYPES")
			}
			tokens["ALBUM_TYPE"] = firstPublicationAlbumType(tokens["ALBUM_PRIMARY_TYPE"], strings.Split(tokens["ALBUM_SECONDARY_TYPES"], ", "))
		}
	}
	if !protected["ALBUMARTIST"] {
		if hasProviderFieldEvidence(context.Release.FieldEvidence, "artist-credit") {
			credits, present, usable, err := decodePublicationCredits(fields["artist-credit"])
			if err == nil && present && usable {
				applyMusicBrainzPathArtistNames(tokens, "ALBUM", credits)
			}
		} else if hasProviderFieldEvidence(context.Release.FieldEvidence, "__credits") {
			credits := make([]FrozenArtistCredit, 0, len(context.Release.Credits))
			for _, credit := range context.Release.Credits {
				credits = append(credits, FrozenArtistCredit{
					ArtistProviderKey: credit.ArtistProviderKey, Name: credit.Name, JoinPhrase: credit.NameJoinPhrase,
				})
			}
			applyMusicBrainzPathArtistNames(tokens, "ALBUM", credits)
		}
	}
	if !protected["TITLE"] || !protected["ARTIST"] {
		position, err := resolvePublicationPositionRecording(*context, fields)
		if err == nil {
			title := position.title
			if strings.TrimSpace(title) == "" && position.direct && context.Recording != nil &&
				hasProviderFieldEvidence(decodeEvidence(context.Recording.FieldEvidence), "title") {
				if recording, err := decodeFrozenObject(context.Recording.Fields); err == nil {
					title = jsonString(recording["title"])
				}
			}
			if strings.TrimSpace(title) == "" && position.modern {
				title = position.embeddedTitle
			}
			if !protected["TITLE"] && strings.TrimSpace(title) != "" {
				tokens["TRACK_NAME"] = title
			}
			if !protected["ARTIST"] {
				if position.creditsPresent && position.creditsUsable {
					applyMusicBrainzPathArtistNames(tokens, "TRACK", position.credits)
				} else if !position.creditsPresent && position.direct && context.Recording != nil &&
					hasProviderFieldEvidence(decodeEvidence(context.Recording.FieldEvidence), "artist-credit") {
					if recording, err := decodeFrozenObject(context.Recording.Fields); err == nil {
						credits, present, usable, err := decodePublicationCredits(recording["artist-credit"])
						if err == nil && present && usable {
							applyMusicBrainzPathArtistNames(tokens, "TRACK", credits)
						}
					}
				} else if !position.creditsPresent && position.modern && position.embeddedCreditsPresent && position.embeddedCreditsUsable {
					applyMusicBrainzPathArtistNames(tokens, "TRACK", position.embeddedCredits)
				}
			}
		}
	}
	return tokens
}

func applyMusicBrainzPathArtistNames(tokens map[string]string, scope string, credits []FrozenArtistCredit) {
	applyMusicBrainzPrimaryArtistName(tokens, scope, credits)
	prefix := scope + "_ARTIST"
	// Provider reconciliation can refresh credit spelling/join text, but cannot
	// infer or replace the local identities that own the directory.
	mbids := strings.Fields(tokens[prefix+"_CREDIT_MBIDS"])
	if len(mbids) == 0 || len(mbids) != len(credits) {
		return
	}
	var name strings.Builder
	for i, credit := range credits {
		if !strings.EqualFold(credit.ArtistProviderKey, mbids[i]) {
			return
		}
		creditedName := strings.TrimSpace(credit.Name)
		if creditedName == "" {
			creditedName = strings.TrimSpace(credit.ArtistName)
		}
		if creditedName == "" {
			return
		}
		name.WriteString(creditedName)
		name.WriteString(credit.JoinPhrase)
	}
	tokens[prefix] = name.String()
}

// Only an exact, unique MBID match can update a selected primary artist.
func applyMusicBrainzPrimaryArtistName(tokens map[string]string, prefix string, credits []FrozenArtistCredit) {
	mbid := tokens[prefix+"_PRIMARY_ARTIST_MBID"]
	if mbid == "" {
		return
	}
	var name string
	matches := 0
	for _, credit := range credits {
		if !strings.EqualFold(credit.ArtistProviderKey, mbid) {
			continue
		}
		matches++
		name = strings.TrimSpace(credit.Name)
		if name == "" {
			name = strings.TrimSpace(credit.ArtistName)
		}
	}
	if matches == 1 && name != "" {
		tokens[prefix+"_PRIMARY_ARTIST"] = name
	}
}
