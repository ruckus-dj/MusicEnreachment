package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

type providerContentDecision struct {
	Changed            bool
	PreviousRevision   int64
	CoverOnlyRelease   uuid.UUID
	catalogMatchLookup bool
}

// providerEffectiveName reserves name for the normalized entity name when one
// is supplied; otherwise a sparse incoming name remains an ordinary field.
func providerEffectiveName(entity ProviderSourceEntity, incoming map[string]json.RawMessage) {
	if entity.Name != "" {
		name, _ := json.Marshal(entity.Name)
		incoming["name"] = name
	}
}

// The caller observes source evidence before inspecting the card and validates
// it after writing the projection. PostgreSQL performs the final comparison
// so JSON numbers and objects follow jsonb equality rather than byte equality.
func inspectProviderContent(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, entity ProviderSourceEntity) (providerContentDecision, error) {
	var fields string
	var revision sql.NullInt64
	var directTracks bool
	err := tx.NewRaw(`SELECT fields, content_revision, COALESCE(entity_kind='release' AND `+directReleaseTracksSQL+`,false)
		FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`,
		ticket.ProviderSourceID, entity.Kind, entity.ProviderKey).Scan(ctx, &fields, &revision, &directTracks)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !revision.Valid) {
		return providerContentDecision{Changed: true}, nil
	}
	if err != nil {
		return providerContentDecision{}, fmt.Errorf("inspect provider content: %w", err)
	}

	current, effective, err := providerContentFields(entity, []byte(fields))
	if err != nil {
		return providerContentDecision{}, fmt.Errorf("inspect provider content: %w", err)
	}
	var changed, coverOnly bool
	if err := tx.NewRaw(`SELECT a<>b, CASE WHEN ? AND a<>b THEN
		(a-'cover-art-archive')=(b-'cover-art-archive') ELSE false END
		FROM (VALUES (?::jsonb,?::jsonb)) AS fields(a,b)`,
		directTracks && entity.Complete, string(current), string(effective)).Scan(ctx, &changed, &coverOnly); err != nil {
		return providerContentDecision{}, fmt.Errorf("compare provider content: %w", err)
	}
	decision := providerContentDecision{Changed: changed, PreviousRevision: revision.Int64}
	if coverOnly {
		// A full lookup can also repair missing position or credit edges.
		var releases []catalogdb.MatchingRelease
		if err := readMatchingReleases(ctx, tx, ticket.ProviderSourceID, ticket.ProviderID, []string{entity.ProviderKey}, &releases); err != nil {
			return providerContentDecision{}, err
		}
		if len(releases) == 1 && canonicalMatchingReleaseComplete(releases[0]) {
			decision.CoverOnlyRelease = releases[0].ID
		}
	}
	return decision, nil
}

// providerContentFields constructs the sparse effective projection without
// treating transport metadata or persistence markers as provider content.
func providerContentFields(entity ProviderSourceEntity, currentJSON []byte) ([]byte, []byte, error) {
	current := make(map[string]json.RawMessage)
	incoming := make(map[string]json.RawMessage)
	if err := json.Unmarshal(currentJSON, &current); err != nil {
		return nil, nil, err
	}
	fields, err := providerJSON(entity.Fields, true)
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal([]byte(fields), &incoming); err != nil {
		return nil, nil, err
	}
	providerEffectiveName(entity, incoming)
	owned := func(key string) bool { return key != "score" && !strings.HasPrefix(key, "__") }
	for key := range current {
		if !owned(key) {
			delete(current, key)
		}
	}
	effective := make(map[string]json.RawMessage, len(current)+len(incoming))
	for key, value := range current {
		effective[key] = value
	}
	collections := map[string]string{"media": "normalized_tracks", "artist-credit": "normalized_artist_credits"}
	for key, value := range incoming {
		if !owned(key) {
			continue
		}
		if entity.Kind == "release" {
			if paired, ok := collections[key]; ok {
				if !providerJSONArray(value) || !providerJSONArray(incoming[paired]) {
					continue
				}
			} else if key == "normalized_tracks" || key == "normalized_artist_credits" {
				pair := "media"
				if key == "normalized_artist_credits" {
					pair = "artist-credit"
				}
				if !providerJSONArray(value) || !providerJSONArray(incoming[pair]) {
					continue
				}
			}
		}
		effective[key] = value
	}
	before, err := json.Marshal(current)
	if err != nil {
		return nil, nil, err
	}
	after, err := json.Marshal(effective)
	return before, after, err
}

func recordProviderContent(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, entity ProviderSourceEntity, decision providerContentDecision, checkedAt time.Time) error {
	revision := decision.PreviousRevision
	if decision.Changed {
		revision++
	}
	result, err := tx.ExecContext(ctx, `UPDATE provider_source_entity
		SET content_revision=?, last_successful_check_at=GREATEST(last_successful_check_at,?)
		WHERE provider_source_id=? AND provider_id=? AND entity_kind=? AND provider_key=?
		AND content_revision IS NOT DISTINCT FROM NULLIF(?::bigint,0)`,
		revision, checkedAt, ticket.ProviderSourceID, ticket.ProviderID, entity.Kind, entity.ProviderKey, decision.PreviousRevision)
	if err != nil {
		return fmt.Errorf("record provider content revision: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count provider content revisions: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("provider content changed before acceptance: %w", errMusicBrainzMergeStale)
	}
	if !decision.Changed {
		return nil
	}
	if _, err := tx.NewRaw(`INSERT INTO provider_source_entity_change
		(provider_source_id, entity_kind, provider_key, content_revision, changed_at)
		VALUES (?, ?, ?, ?, ?)`, ticket.ProviderSourceID, entity.Kind, entity.ProviderKey, revision, checkedAt).Exec(ctx); err != nil {
		return fmt.Errorf("record provider content change: %w", err)
	}
	if decision.CoverOnlyRelease != uuid.Nil {
		// Carry forward only work valid at the previous revision. Keep its
		// event, delivery and reservation intact even while waiting for Recording.
		result, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule s SET edition_revision=?
			FROM provider_local_release b WHERE s.code='musicbrainz' AND s.edition_event IS NOT NULL
			AND s.edition_source_id=? AND s.edition_configuration=? AND s.edition_revision=?
			AND s.edition_id=? AND b.provider_id=? AND b.provider_release_id=s.edition_id
			AND b.local_release_id=s.release_id AND b.method='automatic'`,
			revision, ticket.ProviderSourceID, ticket.ConfigurationIdentity, decision.PreviousRevision,
			decision.CoverOnlyRelease, ticket.ProviderID)
		if err == nil && decision.catalogMatchLookup {
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 0 {
				return ErrCatalogMatchRefreshRequired
			}
		}
		return err
	}
	if entity.Kind == "release" {
		return schedulePublishedEditionPairs(ctx, tx, uuid.Nil, ticket, entity.ProviderKey, revision, decision.catalogMatchLookup)
	}
	return nil
}
