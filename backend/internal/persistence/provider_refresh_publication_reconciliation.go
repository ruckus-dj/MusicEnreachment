package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

const providerRefreshReconciliationScope = "provider_refresh"

// A generic graph refresh grants no audio authority. Only the exact, accepted
// MusicBrainz projection diff below can dirty a publication.
func requestProviderRefreshPublicationReconciliation(context.Context, bun.Tx, ProviderRefreshTicket, acceptedProviderSourceChanges) error {
	return nil
}

type musicBrainzPublicationBefore struct {
	decisionID    uuid.UUID
	catalogSwitch bool
	reviewOnly    bool
	context       *PublicationProviderTagContext
	base          map[string]string
	protected     []string
	tags          map[string][]string
	pathTokens    map[string]string
	extension     string
}

type musicBrainzAlbumCurrent struct {
	position   uuid.UUID
	generation uuid.UUID
}

type musicBrainzPublicationCapture struct {
	edges     []catalogEdgeObservation
	epoch     uuid.UUID
	root      ProviderSourceEntity
	template  string
	positions map[uuid.UUID]musicBrainzPublicationBefore
	current   map[uuid.UUID][]musicBrainzAlbumCurrent
}

// Both position-owned credits and the recording embedded at that position
// can be the source of provider-only artist data.
const providerTrackArtistCredits = `(CASE WHEN jsonb_typeof(track->'artist-credit')='array'
	THEN track->'artist-credit' ELSE '[]'::jsonb END ||
	CASE WHEN jsonb_typeof(track->'recording'->'artist-credit')='array'
	THEN track->'recording'->'artist-credit' ELSE '[]'::jsonb END)`

// Include latent positions: FIRST can be invisible in this snapshot. Binding
// writers independently schedule the union of their before/after owners.
func captureMusicBrainzPublicationBefore(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, source ProviderSource, root ProviderSourceEntity) (*musicBrainzPublicationCapture, error) {
	keys := acceptedProviderSourceChanges{}
	switch root.Kind {
	case "release":
		keys.ReleaseKeys = map[string]struct{}{root.ProviderKey: {}}
		keys.TracksReleaseKeys = keys.ReleaseKeys
	case "recording":
		keys.RecordingKeys = map[string]struct{}{root.ProviderKey: {}}
	case "artist":
		keys.ArtistKeys = map[string]struct{}{root.ProviderKey: {}}
	default:
		return nil, nil
	}
	epoch, positions, err := providerRefreshPotentialPublicationPositions(ctx, tx, ticket, keys)
	if err != nil {
		return nil, err
	}
	capture := &musicBrainzPublicationCapture{epoch: epoch, root: root, positions: make(map[uuid.UUID]musicBrainzPublicationBefore)}
	if err := capture.observeBindings(ctx, tx, ticket); err != nil {
		return nil, err
	}
	if len(positions) == 0 {
		return capture, nil
	}
	var refreshedRelease uuid.UUID
	if root.Kind == "release" {
		err := tx.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`,
			ticket.ProviderID, root.ProviderKey).Scan(ctx, &refreshedRelease)
		if err != nil {
			return nil, err
		}
	}
	capture.current = make(map[uuid.UUID][]musicBrainzAlbumCurrent)
	err = tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`,
		appsettings.PublicationPathTemplateKey).Scan(ctx, &capture.template)
	if errors.Is(err, sql.ErrNoRows) {
		capture.template = *appsettings.DefaultRuntimeSettingsExpected().PublicationPathTemplate
	} else if err != nil {
		return nil, err
	}
	var pendingTracks []catalogdb.MatchingReleaseTrack
	for _, position := range positions {
		var releaseID, generation uuid.UUID
		var audioRaw, inputsRaw []byte
		var currentPath string
		var reviewing bool
		err := tx.NewRaw(`SELECT position.release_id,COALESCE(publication.generation, ?::uuid),publication.actual_audio,
			COALESCE(publication.relative_path, ''), COALESCE(attempt.current_first_start->'inputs', attempt.frozen_inputs),
			`+activeAlbumReviewSQL+`
			FROM release_track position
			JOIN local_release album ON album.id=position.release_id
			LEFT JOIN track_publication publication ON publication.position_id=position.id AND publication.epoch=?
			LEFT JOIN track_publication_attempt attempt
				ON attempt.position_id=position.id AND attempt.epoch=? AND attempt.expected_generation IS NULL
			WHERE position.id=?`, uuid.Nil, epoch, epoch, position).Scan(ctx, &releaseID, &generation, &audioRaw, &currentPath, &inputsRaw, &reviewing)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		choice, err := readMetadataEdition(ctx, tx, releaseID, position)
		if err != nil {
			return nil, err
		}
		if choice.ProviderID != ticket.ProviderID || choice.Code != "musicbrainz" || choice.ProviderTrackID == uuid.Nil ||
			root.Kind == "release" && choice.ProviderReleaseID != refreshedRelease {
			continue
		}
		// CURRENT membership survives a pending source graph.
		if root.Kind == "release" && generation != uuid.Nil {
			capture.current[releaseID] = append(capture.current[releaseID], musicBrainzAlbumCurrent{position, generation})
		} else if reviewing {
			continue
		}
		var container publication.AudioContainer
		var extension string
		var reviewOnly bool
		if len(audioRaw) != 0 {
			var audio PublicationCurrentAudio
			reviewOnly = decodeStrictJSON(audioRaw, &audio) != nil
			if !reviewOnly {
				container, extension = audio.Facts.Container, strings.TrimPrefix(path.Ext(currentPath), ".")
			} else if generation == uuid.Nil {
				continue
			}
		} else if len(inputsRaw) != 0 {
			input, err := DecodePublicationInputs(inputsRaw)
			if err != nil || input.Audio == nil {
				continue
			}
			// A started attempt's output format can differ from both its
			// admission seed and runtime settings. Project for its output.
			plan, err := publication.PlanAudioTransform(input.Format, input.Audio.AudioFacts.AudioSourceFacts())
			if err != nil {
				continue
			}
			container, extension = plan.OutputContainer, plan.Extension
		} else {
			// Compare tokens with a common suffix and no container-specific
			// filtering. Only the eventual CURRENT determines output format.
			extension = "audio"
		}
		var provider *PublicationProviderTagContext
		var pending bool
		err = readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, position, source.Endpoint, ticket.ConfigurationIdentity, &provider, &pending, choice)
		if pending && root.Kind == "release" && generation != uuid.Nil {
			// Restoring missing graph evidence alone does not change a track.
			// Retain only the previous structural facts for comparison. Without
			// an accepted before projection this position cannot emit a delta.
			if pendingTracks == nil {
				if err := tx.NewRaw(`SELECT t.track_id AS id,t.medium,t.position,r.provider_key AS recording_provider_key
					FROM provider_source_release_track t JOIN provider_recording r ON r.id=t.recording_id
					WHERE t.provider_source_id=? AND t.release_id=? AND t.present
					ORDER BY t.medium,t.position,t.track_id`, source.ID, refreshedRelease).Scan(ctx, &pendingTracks); err != nil {
					return nil, err
				}
			}
			for _, prior := range pendingTracks {
				if prior.ID == choice.ProviderTrackID {
					capture.positions[position] = musicBrainzPublicationBefore{decisionID: choice.DecisionID, reviewOnly: true, context: &PublicationProviderTagContext{
						ReleaseOwner: PublicationProviderTagOwner{ID: releaseID},
						Release:      catalogdb.MatchingRelease{ID: refreshedRelease, ProviderKey: root.ProviderKey, Tracks: pendingTracks}, Position: prior,
					}}
					break
				}
			}
		}
		if pending || errors.Is(err, ErrPublicationAdmissionConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if provider == nil {
			continue
		}
		if root.Kind != "release" && generation != uuid.Nil {
			capture.current[releaseID] = append(capture.current[releaseID], musicBrainzAlbumCurrent{position, generation})
		}
		// An unreadable output format prevents a delta, but CURRENT still
		// participates in the album decision through its original capture.
		if reviewOnly || reviewing {
			capture.positions[position] = musicBrainzPublicationBefore{decisionID: choice.DecisionID, reviewOnly: true, context: provider}
			continue
		}
		provider.OutputContainer = container
		protection, err := BuildPublicationProviderTagProtection(provider)
		if err != nil {
			return nil, err
		}
		projection, err := BuildMusicBrainzRefreshTagProjection(*provider)
		if err != nil {
			return nil, err
		}
		var first *LibraryFirstPublicationContext
		if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, position, &first); err != nil {
			return nil, err
		}
		base := first.PublicationPathTokens()
		capture.positions[position] = musicBrainzPublicationBefore{
			decisionID: choice.DecisionID, context: provider, base: base, protected: protection.Keys,
			tags:       projection.Tags,
			extension:  extension,
			pathTokens: BuildMusicBrainzPublicationPathTokens(provider, base, protection.Keys),
		}
	}
	return capture, nil
}

// An uncommitted binding may be absent from the position scan. Compare the
// inverse edges even when that scan was empty, including provider-only credits.
func (capture *musicBrainzPublicationCapture) observeBindings(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket) error {
	return tx.NewRaw(`WITH input AS (
		SELECT ?::uuid AS provider_id, ?::uuid AS source_id, ?::text AS kind, ?::text AS key
	), credits AS (
		SELECT e.entity_kind,e.provider_key FROM input i JOIN provider_source_entity e
			ON i.kind='artist' AND e.provider_source_id=i.source_id AND e.entity_kind IN ('recording','release')
		WHERE EXISTS (
			SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(e.fields->'artist-credit')='array'
				THEN e.fields->'artist-credit' ELSE '[]'::jsonb END) credit WHERE lower(credit->'artist'->>'id')=i.key
		) OR EXISTS (
			SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(e.fields->'normalized_tracks')='array'
				THEN e.fields->'normalized_tracks' ELSE '[]'::jsonb END) track
			CROSS JOIN LATERAL jsonb_array_elements(`+providerTrackArtistCredits+`) credit
			WHERE lower(credit->'artist'->>'id')=i.key
		)
		UNION ALL SELECT kind,key FROM input
	), releases AS (
		SELECT r.id FROM input i JOIN provider_release r USING(provider_id)
		JOIN credits c ON c.entity_kind='release' AND c.provider_key=r.provider_key
		UNION SELECT c.release_id FROM input i JOIN provider_artist a
			ON i.kind='artist' AND a.provider_id=i.provider_id AND a.provider_key=i.key
			JOIN provider_source_release_artist_credit c ON c.provider_source_id=i.source_id AND c.artist_id=a.id
	), recordings AS (
		SELECT r.id FROM input i JOIN provider_recording r USING(provider_id)
		JOIN credits c ON c.entity_kind='recording' AND c.provider_key=r.provider_key
	), edges(scope,owner_id) AS (
		SELECT 'provider_release',id FROM releases
		UNION SELECT 'provider_recording',id FROM recordings
		UNION SELECT 'provider_track',id FROM provider_release_track
			WHERE release_id IN (SELECT id FROM releases) OR recording_id IN (SELECT id FROM recordings)
		UNION SELECT 'provider_track',track_id FROM provider_source_release_track
			WHERE provider_source_id=? AND present AND recording_id IN (SELECT id FROM recordings)
	)
	SELECT scope,owner_id,revision FROM edges JOIN catalog_edge_revision USING(scope,owner_id)
	ORDER BY scope,owner_id`, ticket.ProviderID, ticket.ProviderSourceID, capture.root.Kind, capture.root.ProviderKey, ticket.ProviderSourceID).Scan(ctx, &capture.edges)
}

func finishMusicBrainzPublicationCapture(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, source ProviderSource, accepted acceptedProviderSourceChanges, capture *musicBrainzPublicationCapture, scorer PublicationMatchingScorer, catalogMatchLookup bool) error {
	var changed bool
	switch capture.root.Kind {
	case "release":
		_, changed = accepted.ReleaseKeys[capture.root.ProviderKey]
		if _, ok := accepted.TracksReleaseKeys[capture.root.ProviderKey]; ok {
			changed = true
		}
	case "recording":
		_, changed = accepted.RecordingKeys[capture.root.ProviderKey]
	case "artist":
		_, changed = accepted.ArtistKeys[capture.root.ProviderKey]
	}
	if !changed {
		return nil
	}
	positions := make([]uuid.UUID, 0, len(capture.positions))
	for position := range capture.positions {
		positions = append(positions, position)
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i].String() < positions[j].String() })
	updates := make(map[uuid.UUID]*PublicationProviderTagContext, len(positions))
	for _, position := range positions {
		before := capture.positions[position]
		choice, err := readMetadataEdition(ctx, tx, before.context.ReleaseOwner.ID, position)
		if err != nil {
			return err
		}
		if choice.DecisionID != before.decisionID || choice.ProviderID != ticket.ProviderID ||
			choice.ProviderReleaseID != before.context.Release.ID || choice.ProviderTrackID != before.context.Position.ID {
			return ErrPublicationAdmissionConflict
		}
		var present bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM provider_source_release_track
			WHERE provider_source_id=? AND provider_id=? AND release_id=? AND track_id=? AND present)`,
			ticket.ProviderSourceID, choice.ProviderID, choice.ProviderReleaseID, choice.ProviderTrackID).Scan(ctx, &present); err != nil {
			return err
		}
		if !present {
			continue
		}
		// A present edge without usable projection is unconfirmed, not lost.
		updates[position] = nil
		var after *PublicationProviderTagContext
		var pending bool
		err = readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, before.context.ReleaseOwner.ID, position,
			source.Endpoint, ticket.ConfigurationIdentity, &after, &pending, choice)
		if pending || errors.Is(err, ErrPublicationAdmissionConflict) {
			continue
		}
		if err != nil {
			return err
		}
		updates[position] = after
	}
	var threshold *float64
	confirm := func(position, generation uuid.UUID, provider *PublicationProviderTagContext) (bool, error) {
		if scorer == nil {
			return false, nil
		}
		if threshold == nil {
			raw, err := readMatchingLayoutPairThreshold(ctx, tx, false)
			if err != nil {
				return false, err
			}
			value, err := parseMatchingLayoutPairThreshold(raw)
			if err != nil {
				return false, err
			}
			threshold = &value
		}
		input := PublicationInputs{Rewrite: &PublicationRewriteInput{CurrentGeneration: generation}}
		original, err := publicationMatchingCapture(ctx, tx, position, input)
		if err != nil || original == nil {
			return false, err
		}
		score, err := scorer(*original, *provider)
		return score != nil && *score >= *threshold && *score <= 1, err
	}
	blocked := make(map[uuid.UUID]bool)
	for _, releaseID := range slices.SortedFunc(maps.Keys(capture.current), func(a, b uuid.UUID) int {
		return strings.Compare(a.String(), b.String())
	}) {
		reason, ids, err := capture.albumReviewReason(releaseID, updates, confirm)
		if err != nil {
			return err
		}
		if reason != "" {
			if catalogMatchLookup {
				return ErrCatalogMatchRefreshRequired
			}
			if err := recordAlbumReview(ctx, tx, releaseID, reason, ids...); err != nil {
				return err
			}
			blocked[releaseID] = true
		}
	}
	// Validate the whole album before scheduling even its first position.
	deltas := make(map[uuid.UUID]*PublicationMusicBrainzDelta)
	for _, position := range positions {
		before := capture.positions[position]
		after := updates[position]
		if after == nil || before.reviewOnly || blocked[before.context.ReleaseOwner.ID] {
			continue
		}
		after.OutputContainer = before.context.OutputContainer
		after.ReleaseOwner = before.context.ReleaseOwner
		after.PositionOwner = before.context.PositionOwner
		after.TrackOwner = before.context.TrackOwner
		after.RecordingOwner = before.context.RecordingOwner
		after.RecordingBound = before.context.RecordingBound
		after.ArtistFacts = before.context.ArtistFacts
		delta, err := musicBrainzProjectionDelta(source, capture.template, before, after)
		if errors.Is(err, publication.ErrInvalidTemplate) || errors.Is(err, publication.ErrInvalidValue) {
			// A path error must not roll back accepted catalog cards.
			blocked[before.context.ReleaseOwner.ID] = true
			slog.WarnContext(ctx, "MusicBrainz publication path unavailable", "position_id", position, "error", err)
			continue
		}
		if err != nil {
			return err
		}
		if delta != nil {
			deltas[position] = delta
		}
	}
	for _, position := range positions {
		delta := deltas[position]
		if delta == nil || blocked[capture.positions[position].context.ReleaseOwner.ID] {
			continue
		}
		if err := applyMusicBrainzPublicationDelta(ctx, tx, capture.epoch, position, *delta, catalogMatchLookup); err != nil {
			return err
		}
	}
	if r := ticket.catalogRefresh; r != nil && r.intent.Authority == "standard" {
		// checkCatalogRefresh holds this owner row FOR SHARE and freezes
		// binding writes. Keep the original revision usable for ACK recovery.
		capture.edges = slices.DeleteFunc(capture.edges, func(edge catalogEdgeObservation) bool {
			return edge.Scope == "provider_release" && edge.OwnerID == r.intent.EditionID
		})
	}
	return advanceCatalogEdgeRevisions(ctx, tx, capture.edges)
}

func musicBrainzPathChanged(template, extension string, before, after map[string]string) (bool, error) {
	oldPath, err := publication.RenderPathFromTokens(template, extension, before)
	if err != nil {
		return false, fmt.Errorf("%w: render previous MusicBrainz path: %w", ErrPublicationAdmissionConflict, err)
	}
	newPath, err := publication.RenderPathFromTokens(template, extension, after)
	if err != nil {
		return false, fmt.Errorf("%w: render proposed MusicBrainz path: %w", ErrPublicationAdmissionConflict, err)
	}
	return !slices.Equal(oldPath, newPath), nil
}

func musicBrainzProjectionDelta(source ProviderSource, template string, before musicBrainzPublicationBefore,
	after *PublicationProviderTagContext,
) (*PublicationMusicBrainzDelta, error) {
	projection, err := BuildMusicBrainzReconciliationProjection(*after, before.tags, before.catalogSwitch)
	if err != nil {
		return nil, err
	}
	afterPath := BuildMusicBrainzPublicationPathTokens(after, before.base, before.protected)
	delta := PublicationMusicBrainzDelta{
		CatalogSwitch: before.catalogSwitch, ProviderSourceID: source.ID,
		Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
		ReleaseKey: before.context.Release.ProviderKey, TrackKey: before.context.Position.ID.String(),
		BeforeTags: map[string][]string{}, AfterTags: map[string][]string{},
		BeforePathTokens: map[string]string{}, AfterPathTokens: map[string]string{},
	}
	protected := make(map[string]bool, len(before.protected))
	for _, key := range before.protected {
		protected[key] = true
	}
	for key, value := range projection.Tags {
		old, present := before.tags[key]
		if protected[key] || protected["MUSICBRAINZ_PERFORMERID"] && isMusicBrainzPerformerTag(key) ||
			(present && reflect.DeepEqual(old, value)) {
			continue
		}
		if present {
			delta.BeforeTags[key] = old
		}
		delta.AfterTags[key] = value
	}
	changed, err := musicBrainzPathChanged(template, before.extension, before.pathTokens, afterPath)
	if err != nil {
		return nil, err
	}
	if changed {
		delta.PathTemplate = template
		for key, value := range afterPath {
			if before.pathTokens[key] != value {
				delta.BeforePathTokens[key], delta.AfterPathTokens[key] = before.pathTokens[key], value
			}
		}
		for key, value := range before.pathTokens {
			if _, present := afterPath[key]; !present && value != "" {
				delta.BeforePathTokens[key], delta.AfterPathTokens[key] = value, ""
			}
		}
	}
	if len(delta.AfterTags)+len(delta.AfterPathTokens) == 0 {
		return nil, nil
	}
	return &delta, nil
}

// Compare the values used by matchingEdition and ScoreTrack after applying
// position overrides. Tag-only changes still go through projection deltas.
func matchingTrackInputsChanged(a, b catalogdb.MatchingReleaseTrack) bool {
	type inputs struct {
		title, credited, canonical string
		length                     *int64
	}
	project := func(t catalogdb.MatchingReleaseTrack) inputs {
		title := t.TrackTitle
		if title == "" {
			title = t.RecordingTitle
		}
		length := t.ReleaseLengthMS
		if length == nil {
			length = t.TrackLengthMS
		}
		if length == nil {
			length = t.RecordingLengthMS
		}
		credits := t.ScoringCredits
		if credits == nil {
			names, join := t.RecordingArtists, ""
			if t.TrackArtists != nil {
				names, join = *t.TrackArtists, "; "
			}
			for _, name := range names {
				credits = append(credits, domain.ArtistCredit{Name: name, JoinPhrase: join})
			}
		}
		credited, canonical := matching.ArtistCandidates(credits)
		return inputs{title, credited, canonical, length}
	}
	return !reflect.DeepEqual(project(a), project(b))
}

func (capture *musicBrainzPublicationCapture) albumReviewReason(releaseID uuid.UUID, updates map[uuid.UUID]*PublicationProviderTagContext, confirm func(uuid.UUID, uuid.UUID, *PublicationProviderTagContext) (bool, error)) (string, []uuid.UUID, error) {
	// Each projection includes the same full tracklist, ordered by medium,
	// position and ID. Check it once, even when only a sibling moved.
	var compared, changed, missing bool
	var ids []uuid.UUID
	for _, current := range capture.current[releaseID] {
		before := capture.positions[current.position]
		after, bound := updates[current.position]
		if before.context == nil || (capture.root.Kind == "release" && before.context.Release.ProviderKey != capture.root.ProviderKey) {
			ids = append(ids, current.position)
			continue
		}
		if after == nil {
			missing = missing || !bound
			ids = append(ids, current.position)
			continue
		}
		if capture.root.Kind != "release" {
			changed = matchingTrackInputsChanged(before.context.Position, after.Position)
		} else if !compared {
			changed = !slices.EqualFunc(before.context.Release.Tracks, after.Release.Tracks, func(a, b catalogdb.MatchingReleaseTrack) bool {
				return a.ID == b.ID && a.Medium == b.Medium && a.Position == b.Position && a.RecordingProviderKey == b.RecordingProviderKey
			})
			compared = true
		}
		if changed {
			ok, err := confirm(current.position, current.generation, after)
			if err != nil {
				return "", nil, err
			}
			// A restored graph can prove that nothing moved. When it did
			// change, scoring alone cannot authorize a rewrite without the
			// accepted prior projection. Confirm against CURRENT in review.
			if !ok || before.reviewOnly {
				ids = append(ids, current.position)
			}
		}
	}
	if missing {
		return "track_missing", ids, nil
	}
	if len(ids) != 0 {
		return "assignment_unconfirmed", ids, nil
	}
	return "", nil, nil
}

func publicationDeltaTagsEqual(left, right []string) bool {
	return len(left) == 0 && len(right) == 0 || reflect.DeepEqual(left, right)
}

func writeMusicBrainzPublicationDelta(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, delta PublicationMusicBrainzDelta) error {
	return applyMusicBrainzPublicationDelta(ctx, tx, epoch, position, delta, false)
}

func applyMusicBrainzPublicationDelta(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, delta PublicationMusicBrainzDelta, catalogMatchLookup bool) error {
	// The provider transaction uses repeatable read. Never prune against an
	// absent CURRENT: a first attempt can be committing in another transaction.
	var metadataRaw []byte
	var unsettled bool
	err := tx.NewRaw(`SELECT p.actual_metadata,p.position_id IS NULL OR a.operation_id IS NOT NULL
		FROM release_track position
		LEFT JOIN track_publication p ON p.epoch=? AND p.position_id=position.id
		LEFT JOIN track_publication_attempt a ON a.epoch=? AND a.position_id=position.id
		WHERE position.id=?`,
		epoch, epoch, position).Scan(ctx, &metadataRaw, &unsettled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read publication state for MusicBrainz reconciliation: %w", err)
	}
	var observed PublicationCommitMetadata
	if len(metadataRaw) != 0 && strictMetadata(metadataRaw, &observed) != nil {
		return nil
	}
	var oldRaw []byte
	var oldGeneration int64
	// Serialize the read/merge/write with retirement of the guarded scope.
	// Otherwise a writer that read the old switch before CURRENT changed
	// could reinsert its payload after the guard was removed.
	err = tx.NewRaw(`SELECT provider_delta,generation FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=? FOR UPDATE`, epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &oldRaw, &oldGeneration)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(oldRaw) != 0 {
		var old PublicationMusicBrainzDelta
		if err := json.Unmarshal(oldRaw, &old); err != nil {
			return err
		}
		if sameMusicBrainzDeltaAuthority(old, delta.ProviderSourceID, delta.Endpoint, delta.ConfigurationIdentity, delta.ReleaseKey, delta.TrackKey) {
			if old.BeforeTags == nil {
				old.BeforeTags = map[string][]string{}
			}
			if old.AfterTags == nil {
				old.AfterTags = map[string][]string{}
			}
			if old.BeforePathTokens == nil {
				old.BeforePathTokens = map[string]string{}
			}
			if old.AfterPathTokens == nil {
				old.AfterPathTokens = map[string]string{}
			}
			if delta.PathTemplate != "" && old.PathTemplate != delta.PathTemplate {
				clear(old.BeforePathTokens)
				clear(old.AfterPathTokens)
				old.PathTemplate = delta.PathTemplate
			}
			for key, after := range delta.AfterTags {
				// For a revert back to the original value, retain the immediate
				// accepted transition. CURRENT may still be changed by an
				// admitted attempt, and the planner ignores equal tag pairs.
				if _, exists := old.AfterTags[key]; !exists || reflect.DeepEqual(old.BeforeTags[key], after) {
					if before, ok := delta.BeforeTags[key]; ok {
						old.BeforeTags[key] = before
					} else {
						delete(old.BeforeTags, key)
					}
				}
				old.AfterTags[key] = after
			}
			for key, after := range delta.AfterPathTokens {
				if _, exists := old.AfterPathTokens[key]; !exists {
					old.BeforePathTokens[key] = delta.BeforePathTokens[key]
				}
				old.AfterPathTokens[key] = after
			}
			delta = old
		}
	}
	if !unsettled {
		for key, after := range delta.AfterTags {
			if publicationDeltaTagsEqual(observed.Tags[key], after) {
				delete(delta.BeforeTags, key)
				delete(delta.AfterTags, key)
			}
		}
		// During an attempt even A→A can be a pending path revert. Settlement
		// compares the installed path against the newer desired path.
		if maps.Equal(delta.BeforePathTokens, delta.AfterPathTokens) {
			clear(delta.BeforePathTokens)
			clear(delta.AfterPathTokens)
		}
	}
	empty := len(delta.AfterTags)+len(delta.AfterPathTokens) == 0
	if empty && len(oldRaw) == 0 {
		return nil
	}
	// Only the merged, CURRENT-pruned delta distinguishes a no-op from
	// cancellation of an existing pending rewrite.
	if catalogMatchLookup {
		return ErrCatalogMatchRefreshRequired
	}
	if empty {
		result, err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
			WHERE output_epoch=? AND position_id=? AND scope=? AND generation=?`, epoch, position, musicbrainzMetadataReconciliationScope, oldGeneration).Exec(ctx)
		if err != nil {
			return err
		}
		return requireRowsAffected(result, 1, "cancel observed provider delta")
	}
	data, err := json.Marshal(delta)
	if err != nil {
		return err
	}
	if err := requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{musicbrainzMetadataReconciliationScope}); err != nil {
		return err
	}
	result, err := tx.NewRaw(`UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
		WHERE output_epoch=? AND position_id=? AND scope=?`, string(data), epoch, position, musicbrainzMetadataReconciliationScope).Exec(ctx)
	if err != nil {
		return err
	}
	return requireRowsAffected(result, 1, "attach provider delta to new generation")
}

func sameMusicBrainzDeltaAuthority(delta PublicationMusicBrainzDelta, source uuid.UUID, endpoint, configuration, release, track string) bool {
	return delta.ProviderSourceID == source && delta.Endpoint == endpoint &&
		delta.ConfigurationIdentity == configuration && delta.ReleaseKey == release && delta.TrackKey == track
}

const publishedDependencyTracks = `SELECT edge.provider_id,edge.release_id,edge.track_id
	FROM provider_source_release_track edge
	JOIN provider_recording r ON r.provider_id=edge.provider_id AND r.id=edge.recording_id
	WHERE edge.provider_source_id=? AND edge.present AND (r.provider_key=ANY(ARRAY[?]::text[]) OR (? AND EXISTS (
		SELECT FROM provider_source_entity e
		CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(e.fields->'artist-credit')='array'
			THEN e.fields->'artist-credit' ELSE '[]'::jsonb END) credit
		WHERE e.provider_source_id=edge.provider_source_id AND e.entity_kind='recording'
		AND e.provider_key=r.provider_key AND lower(credit#>>'{artist,id}')=ANY(ARRAY[?]::text[]))))`

// Start inverse lookups at the provider indexes. An album pair hidden by a
// position pin is not a publication dependency. Only undecided positions
// participate in ranking, including before the first admission.
const publicationPairsSQL = `SELECT m.position_id,m.release_id,m.provider_id,m.provider_release_id,m.provider_track_id
	FROM metadata_edition_track m JOIN metadata_edition e USING (decision_id)
	WHERE e.position_id IS NOT NULL OR NOT EXISTS (
		SELECT FROM metadata_edition pin WHERE pin.release_id=m.release_id AND pin.position_id=m.position_id)
	UNION ALL
	SELECT target.position_id,target.release_id,target.provider_id,target.provider_release_id,target.provider_track_id
	FROM bound_metadata_pair target
	JOIN LATERAL (` + rankBoundAlbumSQL + `) best USING (provider_id,provider_release_id)
	WHERE NOT EXISTS (SELECT FROM metadata_edition e WHERE e.release_id=target.release_id
		AND (e.position_id IS NULL OR e.position_id=target.position_id))`

func providerRefreshPotentialPublicationPositions(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, accepted acceptedProviderSourceChanges) (uuid.UUID, []uuid.UUID, error) {
	releaseKeys := providerChangeKeys(accepted.ReleaseKeys)
	recordingKeys := providerChangeKeys(accepted.RecordingKeys)
	artistKeys := providerChangeKeys(accepted.ArtistKeys)
	releaseKeys = slices.Concat(releaseKeys, providerChangeKeys(accepted.TracksReleaseKeys))
	if len(releaseKeys)+len(recordingKeys)+len(artistKeys) == 0 {
		return uuid.Nil, nil, nil
	}

	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		return uuid.Nil, nil, fmt.Errorf("read current output epoch: %w", err)
	}
	positions := make(map[uuid.UUID]struct{})
	queries := []struct {
		query string
		args  []any
	}{
		{
			query: `SELECT DISTINCT p.position_id FROM (` + publishedDependencyTracks + `) edge
				JOIN (` + publicationPairsSQL + `) p ON (p.provider_id,p.provider_release_id,p.provider_track_id)
					=(edge.provider_id,edge.release_id,edge.track_id)`,
			args: []any{ticket.ProviderSourceID, bun.List(recordingKeys), len(artistKeys) != 0, bun.List(artistKeys)},
		},
		{
			query: `SELECT DISTINCT p.position_id FROM provider_release r
				JOIN (` + publicationPairsSQL + `) p ON (p.provider_id,p.provider_release_id)=(r.provider_id,r.id)
				WHERE r.provider_id=? AND r.provider_key IN (?)`,
			args: []any{ticket.ProviderID, bun.List(releaseKeys)},
		},
		{
			query: `SELECT DISTINCT p.position_id FROM (` + publicationPairsSQL + `) p
				JOIN provider_release r ON (r.provider_id,r.id)=(p.provider_id,p.provider_release_id)
				WHERE r.provider_id=? AND (EXISTS (
					SELECT FROM provider_source_release_artist_credit c JOIN provider_artist a
						ON a.provider_id=c.provider_id AND a.id=c.artist_id
					WHERE c.provider_source_id=? AND c.provider_id=r.provider_id AND c.release_id=r.id
						AND c.present AND a.provider_key IN (?)
				) OR EXISTS (
					SELECT FROM provider_source_entity e
					CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(e.fields->'artist-credit')='array'
						THEN e.fields->'artist-credit' ELSE '[]'::jsonb END) credit
					WHERE e.provider_source_id=? AND e.provider_id=r.provider_id AND e.entity_kind='release'
						AND e.provider_key=r.provider_key AND jsonb_exists(e.field_evidence,'artist-credit')
						AND lower(credit->'artist'->>'id') IN (?)
				))`,
			args: []any{ticket.ProviderID, ticket.ProviderSourceID, bun.List(artistKeys), ticket.ProviderSourceID, bun.List(artistKeys)},
		},
		{
			query: `SELECT DISTINCT p.position_id FROM provider_source_entity refreshed
				JOIN provider_release release ON release.provider_id=refreshed.provider_id AND release.provider_key=refreshed.provider_key
			JOIN provider_source_release_track edge ON edge.provider_source_id=refreshed.provider_source_id
				AND edge.provider_id=release.provider_id AND edge.release_id=release.id AND edge.present
			JOIN (` + publicationPairsSQL + `) p ON (p.provider_id,p.provider_release_id,p.provider_track_id)
				=(edge.provider_id,edge.release_id,edge.track_id)
			JOIN provider_recording recording ON recording.provider_id=edge.provider_id AND recording.id=edge.recording_id
			CROSS JOIN LATERAL jsonb_array_elements(CASE
				WHEN jsonb_typeof(refreshed.fields->'normalized_tracks')='array' THEN refreshed.fields->'normalized_tracks'
				ELSE '[]'::jsonb END) track
			CROSS JOIN LATERAL jsonb_array_elements(` + providerTrackArtistCredits + `) credit
			WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='release'
				AND jsonb_exists(refreshed.field_evidence,'normalized_tracks')
				AND track->>'medium'=edge.medium::text
				AND track->>'position'=edge.position::text
				AND lower(track->>'recording_provider_key')=recording.provider_key
				AND lower(credit->'artist'->>'id') IN (?)`,
			args: []any{ticket.ProviderSourceID, ticket.ProviderID, bun.List(artistKeys)},
		},
	}
	inputs := [][]string{slices.Concat(recordingKeys, artistKeys), releaseKeys, artistKeys, artistKeys}
	for i, query := range queries {
		if len(inputs[i]) == 0 {
			continue
		}
		var affected []uuid.UUID
		if err := tx.NewRaw(query.query, query.args...).Scan(ctx, &affected); err != nil {
			return uuid.Nil, nil, fmt.Errorf("derive publication positions for refreshed provider graph: %w", err)
		}
		for _, position := range affected {
			positions[position] = struct{}{}
		}
	}
	if len(positions) == 0 {
		return epoch, nil, nil
	}
	positionIDs := make([]uuid.UUID, 0, len(positions))
	for position := range positions {
		positionIDs = append(positionIDs, position)
	}
	sort.Slice(positionIDs, func(i, j int) bool { return positionIDs[i].String() < positionIDs[j].String() })
	return epoch, positionIDs, nil
}

func providerChangeKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
