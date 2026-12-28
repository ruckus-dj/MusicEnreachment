package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/uptrace/bun"
)

type matchingRecheckManualField struct {
	State librarymetadata.ValueState `json:"state"`
	Value any                        `json:"value,omitempty"`
}

type matchingRecheckManualOwner struct {
	Scope    librarymetadata.Scope                 `json:"scope"`
	ID       uuid.UUID                             `json:"id"`
	Desired  map[string]matchingRecheckManualField `json:"desired"`
	Override map[string]json.RawMessage            `json:"override,omitempty"`
}

// readMatchingRecheckProtection reads local manual authority and edition selection at a receipt
// destination. It takes no row or advisory locks; the caller owns any fences.
func readMatchingRecheckProtection(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID) (string, error) {
	if releaseID == uuid.Nil || positionID == uuid.Nil {
		return "", fmt.Errorf("read matching recheck protection: destination identity is missing")
	}
	var row struct {
		TrackID           uuid.UUID
		RecordingID       *uuid.UUID
		ReleaseMetadata   json.RawMessage
		PositionMetadata  json.RawMessage
		TrackMetadata     json.RawMessage
		RecordingMetadata json.RawMessage
		TrackCredits      json.RawMessage
		RecordingCredits  json.RawMessage
	}
	// Read the edge, owners and any manually protected credit rows in one
	// statement so they describe the same snapshot at READ COMMITTED.
	err := tx.NewRaw(`
		SELECT t.id AS track_id, c.id AS recording_id, r.metadata AS release_metadata,
			p.metadata AS position_metadata, t.metadata AS track_metadata, c.metadata AS recording_metadata,
			CASE WHEN p.metadata->'manual_matching_override'->'artist_overrides' IS NOT NULL
				OR t.metadata->'manual_matching_override'->'artist_overrides' IS NOT NULL THEN (
				SELECT jsonb_agg(jsonb_build_array(a.artist_id, a.name, a.name_join_phrase, a.role) ORDER BY a.position)
				FROM track_artist a WHERE a.track_id=t.id
			) END AS track_credits,
			CASE WHEN c.metadata->'manual_matching_override'->'artist_overrides' IS NOT NULL THEN (
				SELECT jsonb_agg(jsonb_build_array(a.artist_id, a.name, a.name_join_phrase, a.role) ORDER BY a.position)
				FROM recording_artist a WHERE a.recording_id=c.id
			) END AS recording_credits
		FROM release_track p
		JOIN local_release r ON r.id=p.release_id
		JOIN local_track t ON t.id=p.track_id
		LEFT JOIN local_recording c ON c.id=p.recording_id
		WHERE r.id=? AND p.id=? AND (p.recording_id IS NULL OR c.id IS NOT NULL)`,
		releaseID, positionID,
	).Scan(ctx, &row)
	if err != nil {
		return "", fmt.Errorf("read matching recheck protection owners: %w", err)
	}
	if row.TrackID == uuid.Nil || (row.RecordingID != nil && *row.RecordingID == uuid.Nil) {
		return "", fmt.Errorf("read matching recheck protection: invalid destination owner identity")
	}

	local := PublicationProviderTagContext{
		ReleaseOwner:  publicationTagOwner(releaseID, row.ReleaseMetadata, 0, "", nil),
		PositionOwner: PublicationProviderTagEdge{Owner: publicationTagOwner(positionID, row.PositionMetadata, 0, "", nil)},
		TrackOwner:    publicationTagOwner(row.TrackID, row.TrackMetadata, 0, "", nil),
	}
	if row.RecordingID != nil {
		local.RecordingOwner = publicationTagOwner(*row.RecordingID, row.RecordingMetadata, 0, "", nil)
	}
	tagProtection, err := BuildPublicationProviderTagProtection(&local)
	if err != nil {
		return "", fmt.Errorf("read matching recheck tag protection: %w", err)
	}

	choice, err := readMetadataEdition(ctx, tx, releaseID, positionID)
	if err != nil {
		return "", err
	}
	snapshot := struct {
		Source           PublicationMetadataSource
		Version          int
		Owners           []matchingRecheckManualOwner
		TagProtection    PublicationProviderTagProtection
		TrackCredits     json.RawMessage
		RecordingCredits json.RawMessage
	}{
		Source:           PublicationMetadataSource{ProviderID: choice.ProviderID, EditionID: choice.ProviderReleaseID, ProviderTrackID: choice.ProviderTrackID},
		Version:          2,
		Owners:           make([]matchingRecheckManualOwner, 0, 4),
		TagProtection:    tagProtection,
		TrackCredits:     row.TrackCredits,
		RecordingCredits: row.RecordingCredits,
	}
	// Keep each scope, including shadowed values and manual absence. For
	// genre the local precedence is position > track > recording, with a
	// separate release fallback that can be shadowed by provider recording
	// genres. Flattening to one winner would make this depend on provider data.
	for _, owner := range []struct {
		scope librarymetadata.Scope
		local PublicationProviderTagOwner
	}{
		{scope: librarymetadata.ScopePosition, local: local.PositionOwner.Owner},
		{scope: librarymetadata.ScopeTrack, local: local.TrackOwner},
		{scope: librarymetadata.ScopeRecording, local: local.RecordingOwner},
		{scope: librarymetadata.ScopeRelease, local: local.ReleaseOwner},
	} {
		if owner.local.ID == uuid.Nil {
			continue // A position is allowed to have no recording.
		}
		manual, err := matchingRecheckManualAuthority(owner.scope, owner.local)
		if err != nil {
			return "", fmt.Errorf("read matching recheck %s authority: %w", owner.scope, err)
		}
		snapshot.Owners = append(snapshot.Owners, manual)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return "", fmt.Errorf("encode matching recheck protection: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func matchingRecheckManualAuthority(scope librarymetadata.Scope, owner PublicationProviderTagOwner) (matchingRecheckManualOwner, error) {
	envelope, err := decodeFirstPublicationEnvelopeValue(owner.Metadata, scope)
	if err != nil {
		return matchingRecheckManualOwner{}, err
	}
	result := matchingRecheckManualOwner{Scope: scope, ID: owner.ID, Desired: map[string]matchingRecheckManualField{}}
	for name, field := range envelope.Desired {
		if field.Authority == librarymetadata.AuthorityManual {
			result.Desired[name] = matchingRecheckManualField{State: field.State, Value: field.Value}
		}
	}
	if scope != librarymetadata.ScopeRelease && owner.ManualOverridePresent {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(owner.ManualOverride, &fields); err != nil {
			return matchingRecheckManualOwner{}, fmt.Errorf("decode manual matching override: %w", err)
		}
		result.Override = map[string]json.RawMessage{}
		for _, key := range []string{"title_override", "artist_overrides"} {
			if value, ok := fields[key]; ok {
				result.Override[key] = value
			}
		}
		if len(result.Override) > 0 {
			// The title resolver also uses these markers to recognize a
			// materialized manual title; ignore unrelated override metadata.
			for _, key := range []string{"authority", "method"} {
				if value, ok := fields[key]; ok {
					result.Override[key] = value
				}
			}
		}
	}
	return result, nil
}
