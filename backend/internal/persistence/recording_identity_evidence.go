package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/uptrace/bun"
)

// The owner check belongs to the plan. This proof must be identical when
// re-read after MOVE, when the target is no longer vacant.
func (*LibraryRepository) recordingIdentityCards(ctx context.Context, tx bun.Tx, s recordingIdentityScope) (recordingIdentityCards, error) {
	if s.Provider == "local" {
		return localIdentityCards(ctx, tx, s)
	}
	source, available, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil || !available || source != s.Source || source.ProviderID != s.ProviderID {
		return recordingIdentityCards{Blocker: "source_unavailable"}, err
	}
	hours, err := musicBrainzCardTTLHours(ctx, tx)
	if errors.Is(err, errInvalidMusicBrainzTTL) {
		return recordingIdentityCards{Blocker: "source_unavailable"}, nil
	}
	if err != nil {
		return recordingIdentityCards{}, err
	}
	if s.OldKey != s.CurrentID.String() || s.TargetKey != s.TargetID.String() {
		return recordingIdentityCards{Blocker: "target_unverified"}, nil
	}
	key := s.lookupKey()
	if s.Locked && !s.AfterMove {
		if _, err := tx.ExecContext(ctx, `SELECT cache_key FROM provider_response_cache
			WHERE provider_source_id=? AND cache_key=? FOR SHARE NOWAIT`, source.ID, key); err != nil {
			return recordingIdentityCards{}, err
		}
		if _, err := tx.ExecContext(ctx, `SELECT provider_key FROM provider_source_entity
			WHERE provider_source_id=? AND entity_kind='recording' AND provider_key IN (?,?)
			ORDER BY provider_key FOR SHARE NOWAIT`, source.ID, s.OldKey, s.TargetKey); err != nil {
			return recordingIdentityCards{}, err
		}
	}
	// A can be a retained 404. Only B must have a successful, current card.
	// The accepted digest covers the original wire bytes, not jsonb::text.
	var cards recordingIdentityCards
	var revision int64
	var fields, evidence, raw []byte
	var lookup bool
	err = tx.NewRaw(`SELECT COALESCE(NULLIF(old.name,''),a.title),e.name,e.content_revision,
		e.fields,e.field_evidence,e.raw_source,c.accepted_generation IS NOT NULL
		FROM provider_recording a JOIN provider_recording b ON b.provider_id=a.provider_id
		JOIN provider_source_entity e ON e.provider_id=b.provider_id AND e.provider_source_id=?
			AND e.entity_kind='recording' AND e.provider_key=b.provider_key
		LEFT JOIN provider_source_entity old ON old.provider_id=a.provider_id AND old.provider_source_id=e.provider_source_id
			AND old.entity_kind='recording' AND old.provider_key=a.provider_key
		LEFT JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id AND c.provider_id=e.provider_id
			AND c.cache_key=? AND c.accepted_configuration_identity=? AND c.accepted_generation BETWEEN 1 AND c.generation
			AND octet_length(c.accepted_payload_sha256)=32 AND c.payload=e.raw_source
		WHERE a.provider_id=? AND a.id=? AND a.provider_key=? AND b.id=? AND b.provider_key=?
			AND e.authority=3 AND e.content_revision>0 AND e.name=e.raw_source->>'title'
			AND e.name=e.fields->>'title' AND e.last_successful_check_at>clock_timestamp()-?*interval '1 hour'
			AND NOT EXISTS (SELECT FROM musicbrainz_accepted_alias z WHERE z.provider_id=a.provider_id
				AND z.entity_kind='recording' AND z.old_provider_key IN (a.provider_key,b.provider_key))
			AND NOT EXISTS (SELECT FROM musicbrainz_lookup_issue i WHERE i.provider_source_id=e.provider_source_id
				AND i.configuration_identity=? AND i.entity_kind='recording' AND i.mbid=?)
		`, source.ID, key, source.ConfigurationIdentity, s.ProviderID, s.OldEntityID, s.CurrentID.String(),
		s.TargetEntityID, s.TargetID.String(), hours, source.ConfigurationIdentity, s.TargetID).
		Scan(ctx, &cards.CurrentLabel, &cards.TargetLabel, &revision, &fields, &evidence, &raw, &lookup)
	if errors.Is(err, sql.ErrNoRows) {
		return recordingIdentityCards{Blocker: "target_unverified"}, nil
	}
	if err != nil {
		return cards, err
	}
	direct, ok := identityRecordingFields(s.TargetKey, cards.TargetLabel, fields, evidence, raw, lookup)
	if !ok || strings.TrimSpace(cards.CurrentLabel) == "" {
		return recordingIdentityCards{Blocker: "target_unverified"}, nil
	}
	cards.Digest, err = metadataDigest(recordingIdentityDomain, source, hours, s.TargetKey, revision, direct)
	return cards, err
}

// Recording uses a top-level evidence marker. The complete flag describes
// release tracklists. A browse can retain releases from an earlier lookup.
func identityRecordingFields(id, name string, fields, evidence, raw []byte, lookup bool) (json.RawMessage, bool) {
	markers, _ := matchingRawObject(evidence)
	if markers[DirectRecordingLookupEvidence] != nil && markers[RecordingBrowseEvidence] != nil {
		return nil, false
	}
	source := storedRecordingSource(evidence)
	switch source {
	case DirectRecordingLookupEvidence:
		if !lookup || musicbrainz.ValidateLookupPayload("recording", id, raw) != nil {
			return nil, false
		}
	case RecordingBrowseEvidence:
		if !musicbrainz.ValidateBrowsedRecording(id, raw) {
			return nil, false
		}
	default:
		return nil, false
	}
	direct, ok, err := canonicalMatchingDirectFields("recording", name, fields, evidence, false)
	if err != nil || !ok {
		return nil, false
	}
	body, _ := matchingRawObject(raw)
	projected, _ := matchingRawObject(direct)
	stored, _ := matchingRawObject(fields)
	for key, value := range body {
		if key == "id" || key == "score" || key == "releases" && source == RecordingBrowseEvidence {
			continue
		}
		if projected[key] == nil || !identityRecordingValue(key, value, stored[key]) {
			return nil, false
		}
	}
	return direct, true
}

// Both inputs are jsonb from the same statement. Only these two arrays
// are sorted by the provider normalizer.
func identityRecordingValue(key string, raw, stored json.RawMessage) bool {
	if bytes.Equal(raw, stored) {
		return true
	}
	if key != "genres" && key != "isrcs" {
		return false
	}
	var a, b []json.RawMessage
	if json.Unmarshal(raw, &a) != nil || json.Unmarshal(stored, &b) != nil || a == nil || b == nil {
		return false
	}
	compare := func(x, y json.RawMessage) int { return bytes.Compare(x, y) }
	slices.SortFunc(a, compare)
	slices.SortFunc(b, compare)
	return slices.EqualFunc(a, b, func(x, y json.RawMessage) bool { return bytes.Equal(x, y) })
}

func localIdentityCards(ctx context.Context, tx bun.Tx, s recordingIdentityScope) (recordingIdentityCards, error) {
	blocked := recordingIdentityCards{Blocker: "target_unverified"}
	if s.ProviderID != localProviderID || s.CurrentID != s.OldEntityID || s.TargetID != s.TargetEntityID {
		return blocked, nil
	}
	// Confirm already holds FOR UPDATE on both registry rows and SHARE on
	// provider_artist. Credits may reference artists in another catalog.
	var cards recordingIdentityCards
	var old, target []byte
	err := tx.NewRaw(`SELECT a.title,b.title,a.metadata,b.metadata FROM provider_recording a
		JOIN provider_recording b ON b.provider_id=a.provider_id
		WHERE a.provider_id=? AND a.id=? AND a.provider_key=? AND b.id=? AND b.provider_key=?`,
		s.ProviderID, s.CurrentID, s.OldKey, s.TargetID, s.TargetKey).
		Scan(ctx, &cards.CurrentLabel, &cards.TargetLabel, &old, &target)
	if errors.Is(err, sql.ErrNoRows) {
		return blocked, nil
	}
	if err != nil {
		return cards, err
	}
	ids := make(map[uuid.UUID]bool)
	for _, raw := range [][]byte{old, target} {
		var item LocalProviderItem
		if json.Unmarshal(raw, &item) != nil || item.DurationMS != nil && *item.DurationMS < 0 ||
			len(item.Genres) > 0 && !providerJSONArray(item.Genres) {
			return blocked, nil
		}
		for _, credit := range item.Credits {
			if credit.ArtistID == uuid.Nil {
				return blocked, nil
			}
			ids[credit.ArtistID] = true
		}
	}
	var artists []string
	if len(ids) > 0 {
		keys := make([]uuid.UUID, 0, len(ids))
		for id := range ids {
			keys = append(keys, id)
		}
		err := tx.NewRaw(`SELECT jsonb_build_array(id,provider_id,provider_key,name,metadata)::text
			FROM provider_artist WHERE id IN (?) AND btrim(name)<>'' ORDER BY id`, bun.List(keys)).Scan(ctx, &artists)
		if err != nil || len(artists) != len(ids) {
			return blocked, err
		}
	}
	if strings.TrimSpace(cards.CurrentLabel) == "" || strings.TrimSpace(cards.TargetLabel) == "" {
		return blocked, nil
	}
	cards.Digest, err = metadataDigest(recordingIdentityDomain, s.OldKey, old, s.TargetKey, target, artists)
	return cards, err
}
