package persistence

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/uptrace/bun"
)

// readCurrentArtistMatchingProjection reads the selected release layouts and
// their required independent recording cards. Neither response-cache rows nor
// delivery outcomes establish presence. The caller must provide a coherent
// view: a repeatable-read snapshot, or the configuration and provider source
// locks shared with projection writers.
func readCurrentArtistMatchingProjection(ctx context.Context, tx bun.Tx, source ProviderSource, releaseIDs []string) (ProviderMatchingSnapshot, error) {
	snapshot := ProviderMatchingSnapshot{Source: source}
	if len(releaseIDs) == 0 || !slices.IsSorted(releaseIDs) {
		return snapshot, errors.New("current artist matching projection requires sorted release identities")
	}
	for i, id := range releaseIDs {
		if !validCanonicalID(id) || i > 0 && id == releaseIDs[i-1] {
			return snapshot, errors.New("current artist matching projection has invalid release identities")
		}
	}
	if err := readMatchingReleases(ctx, tx, source.ID, source.ProviderID, releaseIDs, &snapshot.Releases); err != nil {
		return snapshot, fmt.Errorf("read current artist matching releases: %w", err)
	}
	if len(snapshot.Releases) != len(releaseIDs) {
		return snapshot, ErrMatchingCanonicalGraphUnavailable
	}
	for i := range snapshot.Releases {
		release := &snapshot.Releases[i]
		if !canonicalMatchingReleaseComplete(*release) {
			return snapshot, fmt.Errorf("incomplete current artist matching release %q: %w", release.ProviderKey, ErrMatchingCanonicalGraphUnavailable)
		}
		canonicalMatchingReleaseCredits(release)
	}
	required, err := MatchingRequiredRecordingIDs(snapshot.Releases)
	if err != nil {
		return snapshot, err
	}
	entities, err := readCurrentArtistMatchingRecordings(ctx, tx, source, required)
	if err != nil {
		return snapshot, err
	}
	applyCanonicalMatchingTrackProjections(snapshot.Releases, entities)
	snapshot.ProjectionEntities = entities
	return snapshot, nil
}

type currentArtistRecordingUnavailable struct{ missing []string }

func (err currentArtistRecordingUnavailable) Error() string {
	return fmt.Sprintf("recording %q has no usable card: %s", err.missing[0], ErrMatchingRecordingCardsUnavailable)
}

func (currentArtistRecordingUnavailable) Unwrap() error { return ErrMatchingRecordingCardsUnavailable }

func readCurrentArtistMatchingRecordings(ctx context.Context, tx bun.IDB, source ProviderSource, required []string) ([]MatchingProjectionEntity, error) {
	recordings, missing, err := readCurrentMatchingRecordingCards(ctx, tx, source, required)
	if err != nil {
		return nil, err
	}
	if len(missing) != 0 {
		return nil, currentArtistRecordingUnavailable{missing}
	}
	return recordings, nil
}

func readCurrentMatchingRecordingCards(ctx context.Context, tx bun.IDB, source ProviderSource, required []string) ([]MatchingProjectionEntity, []string, error) {
	return readMatchingRecordingCards(ctx, tx, source, required, fullMatchingCards)
}

func readMatchingRecordingCards(ctx context.Context, tx bun.IDB, source ProviderSource, required []string, projection matchingCardProjection) ([]MatchingProjectionEntity, []string, error) {
	if len(required) == 0 {
		return nil, nil, nil
	}
	fieldsSQL := "fields"
	if projection == fallbackScoringCards {
		fieldsSQL = "fields - 'releases' AS fields"
	}
	var recordings []MatchingProjectionEntity
	if err := tx.NewRaw(`SELECT entity_kind AS kind, provider_key, name, `+fieldsSQL+`, field_evidence, authority, fetch_order, complete
		FROM provider_source_entity
		WHERE provider_source_id=? AND provider_id=? AND entity_kind='recording' AND provider_key IN (?)
		ORDER BY provider_key`, source.ID, source.ProviderID, bun.List(required)).Scan(ctx, &recordings); err != nil {
		return nil, nil, fmt.Errorf("read current matching recordings: %w", err)
	}
	artistKeys := make(map[string]bool)
	present := make(map[string]bool, len(recordings))
	for i := range recordings {
		recording := &recordings[i]
		fields, usable, err := canonicalMatchingDirectFields("recording", recording.Name, recording.Fields, recording.FieldEvidence, recording.Complete)
		if err != nil {
			return nil, nil, err
		}
		if !usable {
			continue
		}
		recording.Fields = fields
		present[recording.ProviderKey] = true
		for _, key := range canonicalMatchingRecordingArtistKeys(fields) {
			if !validCanonicalID(key) {
				delete(present, recording.ProviderKey)
				break
			}
			artistKeys[key] = true
		}
	}
	var missing []string
	for _, id := range required {
		if !present[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) != 0 {
		return nil, missing, nil
	}
	if len(artistKeys) == 0 {
		return recordings, nil, nil
	}
	var artists []MatchingProjectionEntity
	if err := tx.NewRaw(`SELECT entity_kind AS kind, provider_key, name
		FROM provider_source_entity
		WHERE provider_source_id=? AND provider_id=? AND entity_kind='artist' AND provider_key IN (?)
		ORDER BY provider_key`, source.ID, source.ProviderID, bun.List(mapKeys(artistKeys))).Scan(ctx, &artists); err != nil {
		return nil, nil, fmt.Errorf("read current matching recording credits: %w", err)
	}
	return append(recordings, artists...), nil, nil
}
