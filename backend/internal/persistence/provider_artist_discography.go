package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ArtistDiscographyCompletion describes a fully validated traversal. Callers
// must build it from their own accepted pages, never from a shared page cache.
type ArtistDiscographyCompletion struct {
	ProviderSourceID      uuid.UUID
	ProviderID            uuid.UUID
	ConfigurationIdentity string
	ArtistMBID            string
	ReleaseCount          int
	ReleaseKeys           []string
	Owner                 *ArtistDiscographyOwner
	Claim                 *ArtistDiscographyClaim
	ArtistCardInserter    RiverInserter
}

// ArtistDiscographyOwner fences one durable compound traversal.
// Exactly one of Operation or Inline is populated.
type ArtistDiscographyOwner struct {
	Operation *ProviderDeliveryFence
	Inline    uuid.UUID
}

var ErrArtistDiscographyOwnerStale = errors.New("artist discography: owner delivery is stale")

type ArtistDiscographyProgress struct {
	Total        int
	ReleaseKeys  []string
	ReleaseHints []ArtistDiscographyReleaseHint
}

var ErrArtistDiscographyProgressUnusable = errors.New("artist discography: checkpoint hints are missing")

var errArtistDiscographyCheckpointChanged = errors.New("artist discography: checkpoint changed")

func artistDiscographyOwnerKey(owner ArtistDiscographyOwner) (string, uuid.UUID) {
	if owner.Operation != nil {
		return "operation", owner.Operation.OperationID
	}
	if owner.Inline != uuid.Nil {
		return "inline", owner.Inline
	}
	return "", uuid.Nil
}

func readArtistDiscographyProgress(ctx context.Context, tx bun.Tx, owner ArtistDiscographyOwner, source uuid.UUID, identity, artist string) (*ArtistDiscographyProgress, error) {
	checkpoint, err := observeArtistDiscographyProgress(ctx, tx, owner, ArtistDiscographyKey{
		ProviderSourceID: source, ConfigurationIdentity: identity, ArtistMBID: artist,
	})
	if err != nil || checkpoint == nil {
		return nil, err
	}
	return &checkpoint.Progress, nil
}

type artistDiscographyCheckpoint struct {
	Key      ArtistDiscographyKey
	Progress ArtistDiscographyProgress
	Offset   int
	// Match the stored JSONB, including fields that decoding may discard.
	ReleaseKeysJSON  string
	ReleaseHintsJSON string
}

func observeArtistDiscographyProgress(ctx context.Context, tx bun.Tx, owner ArtistDiscographyOwner, key ArtistDiscographyKey) (*artistDiscographyCheckpoint, error) {
	kind, id := artistDiscographyOwnerKey(owner)
	var checkpoint artistDiscographyCheckpoint
	var savedArtist uuid.UUID
	var raw, rawHints []byte
	err := tx.NewRaw(`SELECT provider_source_id,configuration_identity,artist_mbid,release_total,next_offset,release_keys,release_hints
		FROM artist_discography_checkpoint WHERE owner_kind=? AND owner_id=?`, kind, id).
		Scan(ctx, &checkpoint.Key.ProviderSourceID, &checkpoint.Key.ConfigurationIdentity, &savedArtist,
			&checkpoint.Progress.Total, &checkpoint.Offset, &raw, &rawHints)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read artist discography checkpoint: %w", err)
	}
	checkpoint.Key.ArtistMBID = savedArtist.String()
	progress := &checkpoint.Progress
	if err := json.Unmarshal(raw, &progress.ReleaseKeys); err != nil || checkpoint.Key != key ||
		progress.Total < 0 || checkpoint.Offset != len(progress.ReleaseKeys) || checkpoint.Offset > progress.Total {
		return nil, errors.New("artist discography checkpoint is invalid")
	}
	if len(rawHints) == 0 || json.Unmarshal(rawHints, &progress.ReleaseHints) != nil ||
		progress.ReleaseHints == nil || len(progress.ReleaseHints) != len(progress.ReleaseKeys) {
		return nil, ErrArtistDiscographyProgressUnusable
	}
	for i, key := range progress.ReleaseKeys {
		if progress.ReleaseHints[i].ReleaseID != key {
			return nil, ErrArtistDiscographyProgressUnusable
		}
	}
	checkpoint.ReleaseKeysJSON = string(raw)
	checkpoint.ReleaseHintsJSON = string(rawHints)
	return &checkpoint, nil
}

func (repository *ProviderCacheRepository) LoadArtistDiscographyProgress(ctx context.Context, owner ArtistDiscographyOwner, source uuid.UUID, identity, artist string) (*ArtistDiscographyProgress, error) {
	var progress *ArtistDiscographyProgress
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var current string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &current); err != nil {
			return err
		}
		if current != identity {
			return errors.New("artist discography: configuration changed")
		}
		if err := observeArtistDiscographyOwner(ctx, tx, owner, source, identity, artist); err != nil {
			return err
		}
		var err error
		progress, err = readArtistDiscographyProgress(ctx, tx, owner, source, identity, artist)
		return err
	})
	return progress, err
}

type artistDiscographyPageProgress struct {
	previous *artistDiscographyCheckpoint
	accepted ArtistDiscographyProgress
}

func validateArtistDiscographyProgress(ctx context.Context, tx bun.Tx, owner ArtistDiscographyOwner, response ProviderSuccessfulResponse, key ArtistDiscographyKey, requested ArtistDiscographyProgress, previousOffset int) (*artistDiscographyPageProgress, error) {
	artist := key.ArtistMBID
	parts := strings.Split(response.Ticket.CacheKey, ":")
	artistID, err := canonicalArtistMBID(artist)
	if err != nil || artistID.String() != artist || len(parts) != 4 ||
		parts[0] != "artist-release-browse" || parts[1] != artist {
		return nil, errors.New("artist discography: invalid page key")
	}
	offset, err := strconv.Atoi(parts[2])
	if err != nil || offset < 0 || strconv.Itoa(offset) != parts[2] || parts[3] != "100" || offset%100 != 0 {
		return nil, errors.New("artist discography: invalid page cursor")
	}
	if previousOffset != offset {
		return nil, errors.New("artist discography: requested progress does not match browse page")
	}
	var page struct {
		Total    *int              `json:"release-count"`
		Offset   *int              `json:"release-offset"`
		Releases []json.RawMessage `json:"releases"`
	}
	if err := json.Unmarshal(response.Payload, &page); err != nil || page.Total == nil || page.Offset == nil || page.Releases == nil ||
		*page.Total < 0 || *page.Offset != offset || offset > *page.Total || len(page.Releases) > 100 ||
		len(page.Releases) > *page.Total-offset || (offset+len(page.Releases) < *page.Total && len(page.Releases) != 100) {
		return nil, errors.New("artist discography: invalid browse page")
	}
	previous, err := observeArtistDiscographyProgress(ctx, tx, owner, key)
	if err != nil {
		return nil, err
	}
	accepted := ArtistDiscographyProgress{Total: *page.Total, ReleaseKeys: make([]string, 0, len(page.Releases)), ReleaseHints: make([]ArtistDiscographyReleaseHint, 0, len(page.Releases))}
	if previous == nil {
		if offset != 0 {
			return nil, errors.New("artist discography: missing checkpoint")
		}
	} else {
		if previous.Progress.Total != *page.Total || previous.Offset != offset || offset == previous.Progress.Total {
			return nil, errArtistDiscographyCheckpointChanged
		}
		accepted.ReleaseKeys = append(accepted.ReleaseKeys, previous.Progress.ReleaseKeys...)
		accepted.ReleaseHints = append(accepted.ReleaseHints, previous.Progress.ReleaseHints...)
	}
	seen := make(map[string]struct{}, len(accepted.ReleaseKeys)+len(page.Releases))
	for _, key := range accepted.ReleaseKeys {
		seen[key] = struct{}{}
	}
	pageKeys := make([]string, 0, len(page.Releases))
	for _, raw := range page.Releases {
		var release struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &release); err != nil {
			return nil, errors.New("artist discography: invalid release")
		}
		id, err := uuid.Parse(release.ID)
		if err != nil || !strings.EqualFold(release.ID, id.String()) {
			return nil, errors.New("artist discography: invalid release id")
		}
		key := id.String()
		if _, exists := seen[key]; exists {
			return nil, errors.New("artist discography: duplicate release")
		}
		seen[key] = struct{}{}
		pageKeys = append(pageKeys, key)
		accepted.ReleaseKeys = append(accepted.ReleaseKeys, key)
		hint, err := decodeArtistDiscographyReleaseHint(raw)
		if err != nil {
			return nil, fmt.Errorf("artist discography: invalid release hint: %w", err)
		}
		accepted.ReleaseHints = append(accepted.ReleaseHints, hint)
	}
	if requested.Total != accepted.Total || !slices.Equal(requested.ReleaseKeys, accepted.ReleaseKeys) {
		return nil, errors.New("artist discography: requested progress does not match browse page")
	}
	if err := validateArtistDiscographyGraph(response.Graph, pageKeys, page.Releases); err != nil {
		return nil, err
	}
	return &artistDiscographyPageProgress{previous: previous, accepted: accepted}, nil
}

func validateArtistDiscographyGraph(graph ProviderGraph, keys []string, raw []json.RawMessage) error {
	if len(graph.Releases) != len(keys) {
		return errors.New("artist discography: release graph does not match browse page")
	}
	entities := make(map[string]json.RawMessage, len(keys))
	for _, entity := range graph.Entities {
		if entity.Kind != "release" {
			continue
		}
		if _, duplicate := entities[entity.ProviderKey]; duplicate {
			return errors.New("artist discography: duplicate release graph root")
		}
		entities[entity.ProviderKey] = entity.RawSource
	}
	if len(entities) != len(keys) {
		return errors.New("artist discography: release entities do not match browse page")
	}
	for i, key := range keys {
		root := graph.Releases[i]
		if root.ProviderKey != key || root.ID != uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:release:"+key)) ||
			!sameArtistDiscographyJSON(root.RawSource, raw[i]) || !sameArtistDiscographyJSON(entities[key], raw[i]) {
			return errors.New("artist discography: release graph root does not match browse page")
		}
	}
	return nil
}

func sameArtistDiscographyJSON(left, right json.RawMessage) bool {
	var a, b any
	leftDecoder := json.NewDecoder(strings.NewReader(string(left)))
	leftDecoder.UseNumber()
	rightDecoder := json.NewDecoder(strings.NewReader(string(right)))
	rightDecoder.UseNumber()
	return leftDecoder.Decode(&a) == nil && rightDecoder.Decode(&b) == nil && reflect.DeepEqual(a, b)
}

func saveArtistDiscographyProgress(ctx context.Context, tx bun.Tx, owner ArtistDiscographyOwner, key ArtistDiscographyKey, page *artistDiscographyPageProgress) error {
	kind, id := artistDiscographyOwnerKey(owner)
	progress := page.accepted
	keys, err := json.Marshal(progress.ReleaseKeys)
	if err != nil {
		return err
	}
	hints, err := json.Marshal(progress.ReleaseHints)
	if err != nil {
		return err
	}
	var result sql.Result
	if previous := page.previous; previous == nil {
		result, err = tx.NewRaw(`INSERT INTO artist_discography_checkpoint
			(owner_kind,owner_id,provider_source_id,configuration_identity,artist_mbid,release_total,next_offset,release_keys,release_hints)
			VALUES (?,?,?,?,?,?,?,?::jsonb,?::jsonb)
			ON CONFLICT (owner_kind,owner_id) DO NOTHING`,
			kind, id, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID,
			progress.Total, len(progress.ReleaseKeys), string(keys), string(hints)).Exec(ctx)
	} else {
		result, err = tx.NewRaw(`UPDATE artist_discography_checkpoint
			SET release_total=?,next_offset=?,release_keys=?::jsonb,release_hints=?::jsonb
			WHERE owner_kind=? AND owner_id=? AND provider_source_id=? AND configuration_identity=? AND artist_mbid=?
			AND release_total=? AND next_offset=? AND release_keys=?::jsonb AND release_hints=?::jsonb`,
			progress.Total, len(progress.ReleaseKeys), string(keys), string(hints),
			kind, id, previous.Key.ProviderSourceID, previous.Key.ConfigurationIdentity, previous.Key.ArtistMBID,
			previous.Progress.Total, previous.Offset, previous.ReleaseKeysJSON, previous.ReleaseHintsJSON).Exec(ctx)
	}
	if err != nil {
		return fmt.Errorf("save artist discography checkpoint: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count saved artist discography checkpoints: %w", err)
	}
	if rows != 1 {
		return errArtistDiscographyCheckpointChanged
	}
	return nil
}

const discographyOperationOwner = `id=? AND kind='provider_artist_release_browse' AND state='running'
	AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
	AND provider_source_id=? AND provider_configuration_identity=? AND provider_cache_key=?`

func discographyOperationArgs(owner ArtistDiscographyOwner, sourceID uuid.UUID, identity, artist string) ([]any, error) {
	fence := owner.Operation
	if (fence == nil) == (owner.Inline == uuid.Nil) {
		return nil, errors.New("artist discography: invalid owner")
	}
	if fence == nil {
		return nil, nil
	}
	if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
		return nil, ErrArtistDiscographyOwnerStale
	}
	return []any{fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch,
		sourceID, identity, "artist-discography:" + artist}, nil
}

func observeArtistDiscographyOwner(ctx context.Context, tx bun.Tx, owner ArtistDiscographyOwner, sourceID uuid.UUID, identity, artist string) error {
	args, err := discographyOperationArgs(owner, sourceID, identity, artist)
	if err != nil || args == nil {
		return err
	}
	var current bool
	if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM operation WHERE `+discographyOperationOwner+`)`, args...).Scan(ctx, &current); err != nil {
		return fmt.Errorf("artist discography: read operation owner: %w", err)
	}
	if !current {
		return ErrArtistDiscographyOwnerStale
	}
	return nil
}

// Record progress only for the delivery making the lease or checkpoint write.
// The operation's retry clock is independent of the artist lease.
func confirmArtistDiscographyOwner(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, identity, artist string, owner ArtistDiscographyOwner) error {
	args, err := discographyOperationArgs(owner, sourceID, identity, artist)
	if err != nil || args == nil {
		return err
	}
	result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET updated_at=clock_timestamp() WHERE `+discographyOperationOwner), args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("artist discography: record operation progress: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("artist discography: confirm operation progress: %w", err)
	}
	if n != 1 {
		return ErrArtistDiscographyOwnerStale
	}
	return nil
}

// IsArtistDiscographyComplete reads the completion marker fenced by the current
// saved MusicBrainz configuration. It performs no refresh.
func (repository *ProviderCacheRepository) IsArtistDiscographyComplete(ctx context.Context, sourceID uuid.UUID, configurationIdentity, artistMBID string) (bool, error) {
	artist, err := canonicalArtistMBID(artistMBID)
	if err != nil {
		return false, fmt.Errorf("read artist discography completion: %w", err)
	}
	if sourceID == uuid.Nil || configurationIdentity == "" {
		return false, fmt.Errorf("read artist discography completion: source and configuration identity are required")
	}
	var complete bool
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("read artist discography completion: read current configuration: %w", err)
		}
		if identity != configurationIdentity {
			return nil
		}
		return tx.NewRaw(`SELECT EXISTS(
			SELECT 1 FROM provider_artist_discography completion
			JOIN provider_source source ON source.id=completion.provider_source_id AND source.provider_id=completion.provider_id
			WHERE completion.provider_source_id=? AND completion.configuration_identity=?
				AND completion.artist_mbid=? AND source.configuration_identity=completion.configuration_identity
				AND completion.release_mbids IS NOT NULL AND completion.content_revision IS NOT NULL)`,
			sourceID, configurationIdentity, artist).Scan(ctx, &complete)
	})
	if err != nil {
		return false, fmt.Errorf("read artist discography completion: %w", err)
	}
	return complete, nil
}

// IsArtistDiscographyCompleteForOwner checks an existing marker only for the
// currently active delivery; a stale worker must not advance the handoff.
func (repository *ProviderCacheRepository) IsArtistDiscographyCompleteForOwner(ctx context.Context, owner ArtistDiscographyOwner, sourceID uuid.UUID, identity, artist string) (bool, error) {
	var complete bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var current string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &current); err != nil {
			return err
		}
		if current != identity {
			return errors.New("artist discography: configuration changed")
		}
		if err := observeArtistDiscographyOwner(ctx, tx, owner, sourceID, identity, artist); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT EXISTS(
			SELECT 1 FROM provider_artist_discography completion
			JOIN provider_source source ON source.id=completion.provider_source_id AND source.provider_id=completion.provider_id
			WHERE completion.provider_source_id=? AND completion.configuration_identity=? AND completion.artist_mbid=?
			AND source.configuration_identity=completion.configuration_identity
			AND completion.release_mbids IS NOT NULL AND completion.content_revision IS NOT NULL)`, sourceID, identity, artist).Scan(ctx, &complete)
	})
	return complete, err
}

func (repository *ProviderCacheRepository) EnqueueArtistCardForDiscographyOwner(ctx context.Context, client RiverInserter, args MusicBrainzArtistCardArgs, owner ArtistDiscographyOwner) error {
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return err
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return err
		}
		if identity != args.ConfigurationIdentity {
			return errors.New("artist discography: configuration changed")
		}
		artist, err := canonicalArtistMBID(args.ArtistMBID)
		if err != nil {
			return err
		}
		const predecessor = `FROM provider_artist_discography d
			JOIN provider_source s ON s.id=d.provider_source_id AND s.provider_id=d.provider_id
				AND s.configuration_identity=d.configuration_identity
			WHERE d.provider_source_id=? AND d.configuration_identity=? AND d.artist_mbid=?
				AND d.last_verified_at IS NOT NULL AND d.release_hints IS NOT NULL AND d.release_mbids IS NOT NULL`
		var revision int64
		if err := tx.NewRaw(`SELECT d.content_revision `+predecessor,
			args.SourceID, args.ConfigurationIdentity, artist).Scan(ctx, &revision); err != nil {
			return fmt.Errorf("read discography enrichment predecessor: %w", err)
		}
		if err := confirmArtistDiscographyOwner(ctx, tx, args.SourceID, args.ConfigurationIdentity, args.ArtistMBID, owner); err != nil {
			return err
		}
		accepted, err := upsertMusicBrainzEnrichmentIntentTx(ctx, tx, args.SourceID, args.ConfigurationIdentity, musicBrainzEnrichmentDiscography, artist, revision, true)
		if err != nil {
			return err
		}
		if !accepted {
			return errors.New("artist discography: enrichment intent has a newer revision")
		}
		// Completion and dispatch write this same intent. Recheck with a fresh
		// snapshot after winning the write, without locking the discography row
		// that a competing completion or dispatch may already hold.
		var current bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 `+predecessor+` AND d.content_revision=?)`,
			args.SourceID, args.ConfigurationIdentity, artist, revision).Scan(ctx, &current); err != nil {
			return fmt.Errorf("recheck discography enrichment predecessor: %w", err)
		}
		if !current {
			return errors.New("artist discography: enrichment predecessor changed")
		}
		return enqueueArtistCardTx(ctx, tx, client, args, false)
	})
}

// CompleteArtistDiscography records completion only while the saved
// configuration, bound source, and every
// normalized release entity are present. It runs no network I/O and holds no
// transaction open for the caller's browse requests.
func (repository *ProviderCacheRepository) CompleteArtistDiscography(ctx context.Context, completion ArtistDiscographyCompletion) error {
	artist, err := canonicalArtistMBID(completion.ArtistMBID)
	if err != nil {
		return fmt.Errorf("complete artist discography: %w", err)
	}
	if completion.ProviderSourceID == uuid.Nil || completion.ProviderID == uuid.Nil || completion.ConfigurationIdentity == "" {
		return fmt.Errorf("complete artist discography: source, provider, and configuration identity are required")
	}
	if completion.ReleaseCount < 0 || completion.ReleaseCount != len(completion.ReleaseKeys) {
		return fmt.Errorf("complete artist discography: release count and accepted releases are inconsistent")
	}
	releaseKeys := make([]string, 0, len(completion.ReleaseKeys))
	seenReleases := make(map[string]struct{}, len(completion.ReleaseKeys))
	for _, key := range completion.ReleaseKeys {
		parsed, err := uuid.Parse(key)
		if err != nil || parsed.String() != key {
			return fmt.Errorf("complete artist discography: accepted release key is invalid")
		}
		if _, duplicate := seenReleases[key]; duplicate {
			return fmt.Errorf("complete artist discography: accepted release keys contain a duplicate")
		}
		seenReleases[key] = struct{}{}
		releaseKeys = append(releaseKeys, key)
	}
	if len(releaseKeys) != completion.ReleaseCount {
		return fmt.Errorf("complete artist discography: accepted releases do not match the reported total")
	}
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("complete artist discography: lock configuration: %w", err)
		}
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return fmt.Errorf("complete artist discography: read current configuration: %w", err)
		}
		if identity != completion.ConfigurationIdentity {
			return fmt.Errorf("complete artist discography: configuration changed")
		}
		if completion.Owner == nil {
			return errors.New("complete artist discography: owner is required")
		}
		if err := observeArtistDiscographyOwner(ctx, tx, *completion.Owner, completion.ProviderSourceID, completion.ConfigurationIdentity, artist.String()); err != nil {
			return err
		}
		var source ProviderSource
		var providerCode string
		if err := tx.NewRaw(`SELECT source.id, source.provider_id, source.configuration_identity, provider.code
			FROM provider_source source JOIN provider ON provider.id=source.provider_id
			WHERE source.id=? FOR SHARE OF source`, completion.ProviderSourceID).
			Scan(ctx, &source.ID, &source.ProviderID, &source.ConfigurationIdentity, &providerCode); err != nil {
			return fmt.Errorf("complete artist discography: read source: %w", err)
		}
		if source.ProviderID != completion.ProviderID || source.ConfigurationIdentity != completion.ConfigurationIdentity {
			return fmt.Errorf("complete artist discography: source configuration changed")
		}
		key := ArtistDiscographyKey{ProviderSourceID: completion.ProviderSourceID, ConfigurationIdentity: completion.ConfigurationIdentity, ArtistMBID: artist.String()}
		if err := observeArtistDiscographyClaim(ctx, tx, completion.Claim, *completion.Owner, key); err != nil {
			return err
		}
		checkpoint, err := observeArtistDiscographyProgress(ctx, tx, *completion.Owner, key)
		if err != nil {
			return err
		}
		if checkpoint == nil || checkpoint.Progress.Total != completion.ReleaseCount || !slices.Equal(checkpoint.Progress.ReleaseKeys, completion.ReleaseKeys) {
			return errors.New("complete artist discography: owner checkpoint is incomplete")
		}
		var releases int
		if len(releaseKeys) > 0 {
			if err := tx.NewRaw(`SELECT count(*) FROM provider_source_entity
				WHERE provider_id=? AND provider_source_id=? AND entity_kind='release' AND provider_key IN (?)`,
				completion.ProviderID, completion.ProviderSourceID, bun.List(releaseKeys)).Scan(ctx, &releases); err != nil {
				return fmt.Errorf("complete artist discography: read accepted releases: %w", err)
			}
		}
		if releases != len(releaseKeys) {
			return fmt.Errorf("complete artist discography: accepted release projection is incomplete")
		}
		order := make([]int, len(releaseKeys))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(i, j int) bool { return releaseKeys[order[i]] < releaseKeys[order[j]] })
		sortedKeys := make([]string, 0, len(order))
		sortedHints := make([]ArtistDiscographyReleaseHint, 0, len(order))
		for _, i := range order {
			sortedKeys = append(sortedKeys, releaseKeys[i])
			sortedHints = append(sortedHints, checkpoint.Progress.ReleaseHints[i])
		}
		if err := consumeDiscographyWalk(ctx, tx, *completion.Owner, completion.Claim.Token, checkpoint); err != nil {
			return err
		}
		revision, err := saveDiscographyMembership(ctx, tx, completion, artist, sortedKeys, sortedHints)
		if err != nil {
			return err
		}
		if providerCode == "musicbrainz" {
			if err := recordMusicBrainzEnrichmentIntentTx(ctx, tx, completion.ProviderSourceID, completion.ConfigurationIdentity, musicBrainzEnrichmentDiscography, artist, revision, true); err != nil {
				return fmt.Errorf("complete artist discography: %w", err)
			}
		}
		if err := enqueueArtistCardTx(ctx, tx, completion.ArtistCardInserter, MusicBrainzArtistCardArgs{
			SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, ArtistMBID: artist.String(),
		}, false); err != nil {
			return err
		}
		return nil
	})
	return err
}

func saveDiscographyMembership(ctx context.Context, tx bun.Tx, completion ArtistDiscographyCompletion, artist uuid.UUID, sortedKeys []string, sortedHints []ArtistDiscographyReleaseHint) (int64, error) {
	if len(sortedKeys) != completion.ReleaseCount || len(sortedHints) != len(sortedKeys) {
		return 0, errors.New("discography membership count mismatch")
	}
	for i, key := range sortedKeys {
		parsed, err := uuid.Parse(key)
		if err != nil || parsed.String() != key || (i > 0 && sortedKeys[i-1] >= key) || sortedHints[i].ReleaseID != key {
			return 0, errors.New("invalid ordered discography membership")
		}
	}
	rawKeys, err := json.Marshal(sortedKeys)
	if err != nil {
		return 0, err
	}
	rawHints, err := json.Marshal(sortedHints)
	if err != nil {
		return 0, err
	}
	var revision int64
	var changed bool
	err = tx.NewRaw(`INSERT INTO provider_artist_discography
			(provider_source_id, provider_id, configuration_identity, artist_mbid, release_count, completed_at, release_mbids, release_hints, content_revision, last_verified_at)
			VALUES (?, ?, ?, ?, ?, now(), ?::jsonb, ?::jsonb, 1, now())
			ON CONFLICT (provider_source_id, configuration_identity, artist_mbid) DO UPDATE
			SET provider_id=EXCLUDED.provider_id, release_count=EXCLUDED.release_count,
			completed_at=CASE WHEN provider_artist_discography.release_mbids IS DISTINCT FROM EXCLUDED.release_mbids THEN EXCLUDED.completed_at ELSE provider_artist_discography.completed_at END,
			content_revision=CASE WHEN provider_artist_discography.release_mbids IS NULL THEN 1 WHEN provider_artist_discography.release_mbids IS DISTINCT FROM EXCLUDED.release_mbids THEN provider_artist_discography.content_revision+1 ELSE provider_artist_discography.content_revision END,
			release_mbids=EXCLUDED.release_mbids, release_hints=EXCLUDED.release_hints, last_verified_at=EXCLUDED.last_verified_at
			RETURNING new.content_revision, old.content_revision IS DISTINCT FROM new.content_revision OR old.provider_id IS DISTINCT FROM new.provider_id`,
		completion.ProviderSourceID, completion.ProviderID, completion.ConfigurationIdentity, artist, completion.ReleaseCount, string(rawKeys), string(rawHints)).Scan(ctx, &revision, &changed)
	if err != nil {
		return 0, fmt.Errorf("complete artist discography: save completion: %w", err)
	}
	if changed {
		_, err = tx.ExecContext(ctx, `SELECT pg_notify(?,payload::text) FROM (
 SELECT jsonb_build_object('scope','library-list') AS payload
 UNION
 SELECT jsonb_build_object('scope','library-artist','id',b.local_artist_id)
 FROM provider_artist a JOIN provider_local_artist b ON (b.provider_id,b.provider_artist_id)=(a.provider_id,a.id)
 WHERE lower(a.provider_key)=?
) changes`, DataChangeChannel, artist.String())
		if err != nil {
			return 0, fmt.Errorf("notify discography change: %w", err)
		}
	}
	return revision, nil
}

// Consume the live lease and the original traversal order, not the sorted
// membership projection. Both deletes roll back if publishing the result fails.
func consumeDiscographyWalk(ctx context.Context, tx bun.Tx, owner ArtistDiscographyOwner, token uuid.UUID, checkpoint *artistDiscographyCheckpoint) error {
	key := checkpoint.Key
	if err := confirmArtistDiscographyOwner(ctx, tx, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, owner); err != nil {
		return err
	}
	kind, id := artistDiscographyOwnerKey(owner)
	result, err := tx.NewRaw(`DELETE FROM provider_artist_discography_lease
		WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=?
		AND token=? AND owner_kind=? AND owner_id=? AND expires_at>clock_timestamp()`,
		key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, token, kind, id).Exec(ctx)
	if err := checkDiscographyLeaseWrite(result, err, "consume discography lease", ErrArtistDiscographyClaimStale); err != nil {
		return err
	}
	result, err = tx.NewRaw(`DELETE FROM artist_discography_checkpoint
		WHERE owner_kind=? AND owner_id=? AND provider_source_id=? AND configuration_identity=? AND artist_mbid=?
		AND release_total=? AND next_offset=? AND release_keys=?::jsonb AND release_hints=?::jsonb`,
		kind, id, key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID,
		checkpoint.Progress.Total, checkpoint.Offset, checkpoint.ReleaseKeysJSON, checkpoint.ReleaseHintsJSON).Exec(ctx)
	return checkDiscographyLeaseWrite(result, err, "consume discography checkpoint", errArtistDiscographyCheckpointChanged)
}

func canonicalArtistMBID(value string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(value)
	artist, err := uuid.Parse(trimmed)
	if err != nil || !strings.EqualFold(trimmed, artist.String()) {
		return uuid.Nil, errors.New("artist MusicBrainz id is invalid")
	}
	return artist, nil
}
