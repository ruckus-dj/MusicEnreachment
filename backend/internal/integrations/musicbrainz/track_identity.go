package musicbrainz

import (
	"strings"

	"github.com/google/uuid"
)

// ReleaseTrackID derives the internal position identity from exact release and
// native track MBIDs. Callers must validate both MBIDs before using it.
func ReleaseTrackID(releaseMBID, trackMBID string) uuid.UUID {
	key := "musicbrainz:track:" + strings.ToLower(releaseMBID) + ":" + strings.ToLower(trackMBID)
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(key))
}
