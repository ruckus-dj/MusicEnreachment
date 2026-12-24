package persistence

import (
	"maps"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

// PublicationPathTokens projects path-only metadata without modifying the tag
// input, optional selections, or CURRENT publication.
func (snapshot *LibraryFirstPublicationContext) PublicationPathTokens() map[string]string {
	tokens := maps.Clone(snapshot.TemplateTokens)
	if tokens == nil {
		tokens = make(map[string]string)
	}
	releaseCredits, positionCredits := snapshot.Tags.Release.Artist, snapshot.Tags.Position.Artist
	if !snapshot.Tags.Release.ArtistCreditsResolved && releaseCredits == nil {
		releaseCredits = snapshot.ReleasePrimaryCredits
	}
	if !snapshot.Tags.Position.ArtistCreditsResolved && positionCredits == nil {
		positionCredits = snapshot.PositionPrimaryCredits
	}
	setPublicationPathArtistTokens(tokens, "ALBUM", releaseCredits, snapshot.SelectedReleasePrimaryArtistID)
	setPublicationPathArtistTokens(tokens, "TRACK", positionCredits, snapshot.SelectedPositionPrimaryArtistID)
	tokens["ARTIST_ID"] = tokens["ALBUM_ARTIST_ID"]
	return tokens
}

func setPublicationPathArtistTokens(
	tokens map[string]string,
	scope string,
	credits []librarymetadata.ArtistCredit,
	selected *uuid.UUID,
) {
	prefix := scope + "_ARTIST"
	primaryPrefix := scope + "_PRIMARY_ARTIST"
	for _, key := range []string{prefix, primaryPrefix} {
		delete(tokens, key)
		delete(tokens, key+"_ID")
		delete(tokens, key+"_MBID")
		delete(tokens, key+"_MBID_PART")
	}
	delete(tokens, prefix+"_CREDIT_MBIDS")
	var name strings.Builder
	// UUIDs have fixed width, so their ordered bytes form an unambiguous key.
	key := []byte("melotrove:publication-artist-credit:v1:")
	artists := make([]librarymetadata.CreditedArtist, 0, len(credits))
	var soleArtistID uuid.UUID
	var collaboration bool
	mbids := make([]string, 0, len(credits))
	for _, credit := range credits {
		creditedName := strings.TrimSpace(credit.CreditName)
		if creditedName == "" {
			creditedName = strings.TrimSpace(credit.ArtistName)
		}
		name.WriteString(creditedName)
		name.WriteString(credit.JoinPhrase)

		id := publicationPathUUID(credit.ArtistID)
		// An accepted credit can precede its local binding. Use the same
		// provider namespace as catalog ingestion for path identity only.
		if credit.ArtistID == "" && credit.MBID != nil {
			if mbid := publicationPathUUID(*credit.MBID); mbid != uuid.Nil {
				id = uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:"+mbid.String()))
			}
		}
		key = append(key, id[:]...)
		if len(artists) == 0 {
			soleArtistID = id
		} else if id != soleArtistID {
			collaboration = true
		}
		artist := librarymetadata.CreditedArtist{ArtistID: id, ArtistName: credit.ArtistName}
		if credit.MBID != nil {
			if mbid := publicationPathUUID(*credit.MBID); mbid != uuid.Nil {
				artist.MBID = &mbid
				mbids = append(mbids, mbid.String())
			}
		}
		artists = append(artists, artist)
	}
	if strings.TrimSpace(name.String()) == "" {
		tokens[prefix] = "Unknown Artist"
	} else {
		tokens[prefix] = name.String()
	}
	// Preserve the legacy local ID for a sole artist. Group identities use
	// ordered identities, independent of names and punctuation.
	if collaboration || soleArtistID == uuid.Nil {
		soleArtistID = uuid.NewSHA1(uuid.NameSpaceURL, key)
	}
	tokens[prefix+"_ID"] = soleArtistID.String()
	if !collaboration {
		if sole, err := librarymetadata.ResolvePrimaryArtist(artists, nil); err == nil && sole.Artist != nil {
			setPublicationPathMBID(tokens, prefix, sole.Artist.MBID)
		}
	}
	if len(credits) > 0 && len(mbids) == len(credits) {
		tokens[prefix+"_CREDIT_MBIDS"] = strings.Join(mbids, " ")
	}
	// Custom PRIMARY tokens remain optional. A missing/stale choice, or an
	// unselected collaboration, leaves the values absent for template fallback.
	if primary, err := librarymetadata.ResolvePrimaryArtist(artists, selected); err == nil && primary.Artist != nil {
		tokens[primaryPrefix] = primary.Artist.Name
		tokens[primaryPrefix+"_ID"] = primary.Artist.ArtistID.String()
		setPublicationPathMBID(tokens, primaryPrefix, primary.Artist.MBID)
	}
}

func publicationPathUUID(value string) uuid.UUID {
	id, _ := uuid.Parse(value)
	return id
}

func setPublicationPathMBID(tokens map[string]string, prefix string, mbid *uuid.UUID) {
	if mbid != nil {
		full := mbid.String()
		tokens[prefix+"_MBID"] = full
		tokens[prefix+"_MBID_PART"] = full[:8]
	}
}
