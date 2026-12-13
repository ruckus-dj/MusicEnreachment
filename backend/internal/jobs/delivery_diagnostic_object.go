package jobs

import (
	"encoding/json"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

func diagnosticWorkObject(job *rivertype.JobRow) *deliverydiagnostic.WorkObject {
	var field, kind string
	switch job.Kind {
	case "automatic_album_position_v1", "automatic_album_first_cover_v1", "automatic_album_first_lyrics_v1":
		field, kind = "position_id", "position"
	case "library_edition_artwork_v1":
		field, kind = "release_mbid", "release_mbid"
	case "library_artist_photo_v1":
		field, kind = "artist_id", "artist"
	case "musicbrainz_artist_card_v1":
		field, kind = "artist_mbid", "artist_mbid"
	case "musicbrainz_catalog_entity_v1":
		field, kind = "mbid", "catalog_mbid"
	case "source_analysis_root_wake_v1":
		field, kind = "root_id", "root"
	case "matching_local_recheck_due_v1", "matching_local_recheck_fetch_v1",
		"matching_local_recheck_settlement_v1", "matching_recheck_moved_finalize_v1":
		field, kind = "recheck_id", "recheck"
	case "incoming_matching_reconcile_v1":
		field, kind = "event_id", "event"
	case "publication_source_cleanup_request_v1":
		field, kind = "origin_id", "origin"
	case "retry_publication_sources_v1":
		field, kind = "operation_id", "cleanup_retry"
	case "publication_auto_album_v1":
		field, kind = "delivery", "album_delivery"
	default:
		return nil
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(job.EncodedArgs, &args) != nil {
		return nil
	}
	var id uuid.UUID
	if json.Unmarshal(args[field], &id) != nil || id == uuid.Nil {
		return nil
	}
	return &deliverydiagnostic.WorkObject{Kind: kind, ID: id}
}
