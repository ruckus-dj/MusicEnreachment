package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

func (repository *SetupManagerRepository) SetSecondaryScorer(score PublishedChangeScorer) {
	repository.secondaryScorer = score
}

func (repository *IncomingMatchCandidateRepository) SetSecondaryScorer(score PublishedChangeScorer) {
	repository.secondaryScorer = score
}

// ErrSecondaryCatalogBusy retries the same delivery. Wrapping the promotion
// conflict would instead refresh the search or settle the calculation as stale.
var ErrSecondaryCatalogBusy = errors.New("secondary catalog binding waiting for publication")

type secondaryEdition struct {
	args     PublishedSearchArgs
	provider uuid.UUID
	decision persistedMatchingDecision
	snapshot ProviderMatchingSnapshot
}

// IsPublishedBindingBusy identifies temporary conflicts without a SQLSTATE.
// Both carry ErrIncomingMatchConflict for synchronous callers.
func IsPublishedBindingBusy(err error) bool {
	return errors.Is(err, errPublishedCatalogBusy) || errors.Is(err, errAutomaticBindingBusy)
}

func secondaryBusy(err error) bool {
	var pg *pgconn.PgError
	return IsPublishedBindingBusy(err) || errors.As(err, &pg) && pg.Code == "55P03"
}

// A secondary conflict must undo every secondary write, including the album
// choice, without invalidating the winner or scheduling another publication.
func secondaryConflict(err error) bool {
	var pg *pgconn.PgError
	return !secondaryBusy(err) && !isMatchingWriteContention(err) && (applyInputsUnavailable(err) ||
		errors.Is(err, ErrMatchingAlbumReview) || errors.Is(err, ErrMatchingManualProtection) ||
		errors.Is(err, ErrCatalogDisabled) || errors.Is(err, ErrMatchingCanonicalDependenciesStale) ||
		errors.As(err, &pg) && pg.Code == "23505" && (pg.ConstraintName == "provider_local_release_provider_id_local_release_id_key" ||
			pg.ConstraintName == "provider_local_track_provider_id_local_track_id_key"))
}

// Read the full witness before Local hides the active members. For a late
// publisher the same reader uses the admitted run's frozen target.
func secondaryMusicBrainz(ctx context.Context, tx bun.Tx, groupID, runID uuid.UUID) (secondaryEdition, error) {
	var edition secondaryEdition
	if runID == uuid.Nil {
		return edition, nil
	}
	header, err := readIncomingMatchEvaluationHeader(ctx, tx, groupID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errInvalidMatchingResultKind) {
		return edition, nil
	}
	if err != nil {
		return edition, err
	}
	decision, err := currentAutomaticApplyDecision(header)
	if err != nil || header.TargetRunID != runID || header.CanonicalReviewStale {
		return edition, nil
	}
	edition.args = PublishedSearchArgs{Code: "musicbrainz", SourceID: header.ProviderSourceID, ConfigurationIdentity: header.ProviderConfigurationIdentity}
	edition.provider = header.ProviderID
	if err := lockPublishedCatalog(ctx, tx, edition.args, nil); err != nil {
		return edition, err
	}
	if err := CheckCatalogEnabled(ctx, tx, edition.args.Code); err != nil {
		return edition, err
	}
	if err := lockCatalogMusicBrainzEvidence(ctx, tx, header); err != nil {
		return edition, err
	}
	if err := validateMatchingApplyCanonicalTx(ctx, tx, header); err != nil {
		return edition, err
	}
	source := ProviderSource{ID: header.ProviderSourceID, ProviderID: header.ProviderID,
		Endpoint: header.ProviderEndpoint, ConfigurationIdentity: header.ProviderConfigurationIdentity}
	edition.snapshot, err = readCurrentArtistMatchingProjection(ctx, tx, source, []string{decision.SelectedRelease.ProviderReleaseKey})
	if err != nil {
		return edition, err
	}
	edition.decision = decision
	return edition, nil
}

// A Local outage winner belongs to the dedicated recheck, even when
// MusicBrainz later has a unique result for the same files.
func (receipt catalogApplyReceipt) allowsSecondary(code string) bool {
	return receipt.RecheckID == uuid.Nil && (receipt.Code == "local" && code == "musicbrainz" ||
		receipt.Code == "musicbrainz" && code == "local")
}

func (local LocalCatalogResult) secondaryDecision(groupID uuid.UUID) (persistedMatchingDecision, bool) {
	if local.Failure != nil || local.OutageRunID != nil || len(local.Evidence) == 0 {
		return persistedMatchingDecision{}, false
	}
	review, err := matchingProviderRefreshReviewOnly(local.Evidence)
	if err != nil || review || rejectManualOnlyMatchingEvaluation(local.Evidence) != nil {
		return persistedMatchingDecision{}, false
	}
	decision, err := decodePersistedMatchingDecision(local.Evidence)
	return decision, err == nil && decision.GroupID == groupID && slices.Contains(local.ReleaseIDs, decision.SelectedRelease.ProviderReleaseID)
}

func (receipt catalogApplyReceipt) linkLocal(ctx context.Context, tx bun.Tx, groupID uuid.UUID, local LocalCatalogResult, score PublishedChangeScorer) error {
	if !receipt.allowsSecondary("local") {
		return nil
	}
	decision, ok := local.secondaryDecision(groupID)
	if !ok {
		return nil
	}
	edition := secondaryEdition{args: PublishedSearchArgs{Code: "local"}, provider: localProviderID, decision: decision}
	snapshot, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, []uuid.UUID{decision.SelectedRelease.ProviderReleaseID})
	if err != nil {
		return err
	}
	edition.snapshot.Source.ProviderID = localProviderID
	edition.snapshot.Releases = snapshot.Releases
	return edition.link(ctx, tx, receipt, score)
}

func (receipt catalogApplyReceipt) linkSavedLocal(ctx context.Context, tx bun.Tx, groupID uuid.UUID, local LocalCatalogResult) error {
	outcome, err := decodeMatchingApplyOutcome(local.Evidence)
	if err != nil || outcome.GroupID != groupID || outcome.Outcome != "unique" {
		return nil
	}
	if _, err := RecheckMatchingLayoutTargetTx(ctx, tx, groupID, local.LayoutTarget); err != nil {
		if secondaryConflict(err) {
			return nil
		}
		return err
	}
	err = ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, local.HeaderDigest, local.ReleaseIDs, local.LayoutDigest)
	if secondaryConflict(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// The winning MB apply already excluded CURRENT and locked the policies.
	return receipt.linkLocal(ctx, tx, groupID, local, nil)
}

func (edition secondaryEdition) bind(ctx context.Context, tx bun.Tx, receipt catalogApplyReceipt, score PublishedChangeScorer) error {
	args := edition.args
	args.ReleaseID = receipt.LocalReleaseID
	if receipt.OperationID == uuid.Nil || args.ReleaseID == uuid.Nil || receipt.ProviderReleaseID == uuid.Nil || len(receipt.Positions) == 0 ||
		len(edition.snapshot.Releases) != 1 || !fallbackDecisionFitsCurrentRelease(edition.decision, edition.snapshot.Releases[0]) {
		return ErrIncomingMatchConflict
	}
	target := edition.decision.SelectedRelease.ProviderReleaseID
	if err := lockPublishedDestination(ctx, tx, args.ReleaseID, edition.provider, target); err != nil {
		return err
	}
	if err := lockPublishedCatalog(ctx, tx, args, nil); err != nil {
		return err
	}
	if err := CheckCatalogEnabled(ctx, tx, args.Code); err != nil {
		return err
	}
	var published bool
	if err := tx.NewRaw(matchingAlbumCurrentSQL, args.ReleaseID).Scan(ctx, &published); err != nil {
		return err
	}
	var winner, occupied, same bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM provider_local_release b JOIN provider p ON p.id=b.provider_id
			WHERE b.local_release_id=? AND b.provider_release_id=? AND p.code=? AND b.method='automatic'),
		EXISTS (SELECT FROM provider_local_release WHERE provider_id=? AND (local_release_id=? OR provider_release_id=?)),
		EXISTS (SELECT FROM provider_local_release WHERE provider_id=? AND local_release_id=? AND provider_release_id=? AND method='automatic')`,
		args.ReleaseID, receipt.ProviderReleaseID, receipt.Code, edition.provider, args.ReleaseID, target,
		edition.provider, args.ReleaseID, target).Scan(ctx, &winner, &occupied, &same); err != nil {
		return err
	}
	if !winner || occupied && !same {
		return ErrIncomingMatchConflict
	}
	if occupied {
		args.EditionEvent = receipt.OperationID
	}
	if !published {
		return edition.bindIncoming(ctx, tx, receipt, occupied, nil)
	}
	if score == nil {
		return errors.New("secondary edition scorer unavailable")
	}
	current, err := readMetadataEdition(ctx, tx, args.ReleaseID, uuid.Nil)
	if err != nil {
		return err
	}
	if current.ProviderReleaseID != receipt.ProviderReleaseID {
		return ErrIncomingMatchConflict
	}
	album, err := readPublishedCurrent(ctx, tx, args.ReleaseID)
	if err != nil {
		return err
	}
	album.Snapshot = edition.snapshot
	attempt, ok := ctx.Value(secondaryAttemptKey{}).(*editionAttempt)
	if !ok || attempt.outer == nil || attempt.outer.group != edition.decision.GroupID ||
		attempt.outer.winner != receipt.ProviderReleaseID || attempt.outer.generation != receipt.Generation {
		return ErrSecondaryCatalogBusy
	}
	result, err := attempt.score(ctx, tx, args, MusicBrainzEditionDelta{}, album, score)
	if err != nil {
		return err
	}
	if result.Target != uuid.Nil && result.Target != target {
		return ErrIncomingMatchConflict
	}
	tracks, err := result.bindingTargets(album)
	if err != nil {
		return err
	}
	if err := validatePublishedInputs(ctx, tx, args.ReleaseID, album); err != nil {
		return err
	}
	// Only a fresh CURRENT pair can trigger promotion. A miss still leaves
	// the receipt authoritative for unpublished positions.
	if len(tracks) != 0 {
		if err := bindPublishedBeforePromotion(ctx, tx, args, edition.provider, target, tracks, func() error {
			return edition.bindIncoming(ctx, tx, receipt, true, album.Generations)
		}); err != nil {
			return err
		}
		after, err := readMetadataEdition(ctx, tx, args.ReleaseID, uuid.Nil)
		if err != nil {
			return err
		}
		if after != current && (after.Code != args.Code || after.ProviderReleaseID != target) {
			return ErrIncomingMatchConflict
		}
		return nil
	}
	return edition.bindIncoming(ctx, tx, receipt, occupied, album.Generations)
}

type secondaryTrack struct {
	entity  uuid.UUID
	members []string
}

// Intersect by member, never by ordinal. Multiple captures of a position
// must agree, and one provider track cannot claim two different positions.
func (receipt catalogApplyReceipt) secondaryTracks(pairs []FrozenMatchingAssignment, published map[uuid.UUID]uuid.UUID) (map[uuid.UUID]secondaryTrack, error) {
	tracks := make(map[uuid.UUID]secondaryTrack)
	owners := make(map[uuid.UUID]uuid.UUID)
	for _, pair := range pairs {
		position, ok := receipt.Positions[pair.FileMemberID]
		if _, current := published[position.PositionID]; !ok || current {
			continue
		}
		id, track := position.PositionID, pair.ProviderTrackID
		link := tracks[id]
		if id == uuid.Nil || track == uuid.Nil || link.entity != uuid.Nil && link.entity != track ||
			owners[track] != uuid.Nil && owners[track] != id {
			return nil, ErrIncomingMatchConflict
		}
		link.entity = track
		link.members = append(link.members, pair.FileMemberID.String())
		tracks[id], owners[track] = link, id
	}
	return tracks, nil
}

func (edition secondaryEdition) bindIncoming(ctx context.Context, tx bun.Tx, receipt catalogApplyReceipt, occupied bool, published map[uuid.UUID]uuid.UUID) error {
	tracks, err := receipt.secondaryTracks(edition.decision.Assignments, published)
	if err != nil || len(tracks) == 0 {
		return err
	}
	album, provider, target := receipt.LocalReleaseID, edition.provider, edition.decision.SelectedRelease.ProviderReleaseID
	if err := guardMatchingAlbumAuthority(ctx, tx, []uuid.UUID{album}, receipt.ProviderReleaseID, target); err != nil {
		return err
	}
	if err := requireCurrentMatchingRelease(ctx, tx, provider, target); err != nil {
		return err
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	// Both branches have locked and revalidated their own target. Manual
	// composition additionally requires an explicit return to automatic
	// under the authority of this admission, not a later return.
	var owned bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM incoming_matching_generation m
		JOIN incoming_group g ON g.id=m.group_id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE m.group_id=? AND m.requested_generation=? AND m.catalog_apply_receipt=?::jsonb
		AND COALESCE(a.mode,'automatic')='automatic'
		AND (NOT g.manual OR (a.revision>0 AND EXISTS (
			SELECT FROM matching_run_target t WHERE t.group_id=m.group_id AND t.run_id=m.current_run_id
			AND t.reconciliation_generation=m.requested_generation AND t.target_generation=m.high_water
			AND t.authority_revision=a.revision)))
		FOR SHARE OF m,g)`,
		edition.decision.GroupID, receipt.Generation, string(encoded)).Scan(ctx, &owned); err != nil {
		return err
	}
	if !owned {
		return ErrIncomingMatchConflict
	}
	if len(published) == 0 {
		// Preserve the original source without granting publication or a pin.
		if _, err := writeMetadataEdition(ctx, tx, `INSERT INTO metadata_edition(release_id,provider_id,provider_release_id,pinned,admitted)
			SELECT local_release_id,provider_id,provider_release_id,false,false FROM provider_local_release
			WHERE local_release_id=? AND provider_release_id=? ON CONFLICT DO NOTHING`, album, receipt.ProviderReleaseID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		current, err := readMetadataEdition(ctx, tx, album, uuid.Nil)
		if err != nil {
			return err
		}
		if current.DecisionID == uuid.Nil || current.ProviderReleaseID != receipt.ProviderReleaseID {
			return ErrIncomingMatchConflict
		}
		var complete bool
		if err := tx.NewRaw(`SELECT NOT EXISTS (
			SELECT FROM jsonb_each(?::jsonb->'positions') pair
			WHERE NOT EXISTS (SELECT FROM metadata_edition_track m WHERE m.decision_id=?
				AND m.position_id=(pair.value->>'position_id')::uuid
				AND m.provider_track_id=(pair.value->>'provider_track_id')::uuid))`, string(encoded), current.DecisionID).Scan(ctx, &complete); err != nil {
			return err
		}
		if !complete {
			return ErrIncomingMatchConflict
		}
	}
	if !occupied {
		if err := insertMatchingBinding(ctx, tx, "release", provider, target, album, "automatic", DecisionOriginMatching); err != nil {
			return err
		}
	}
	for _, position := range slices.SortedFunc(maps.Keys(tracks), func(a, b uuid.UUID) int {
		return compareMatchingUUIDs(tracks[a].entity, tracks[b].entity)
	}) {
		entity, members := tracks[position].entity, tracks[position].members
		if err := tryAutomaticBinding(ctx, tx, "track", provider, entity); err != nil {
			return err
		}
		var local uuid.UUID
		var same bool
		err := tx.NewRaw(`SELECT r.track_id,EXISTS (SELECT FROM provider_local_track t WHERE t.provider_id=?
			AND t.local_track_id=r.track_id AND t.provider_track_id=? AND t.binding_release_id=? AND t.method='automatic')
			FROM release_track r JOIN incoming_matching_generation g ON g.group_id=?
			JOIN provider_local_track w ON w.local_track_id=r.track_id AND w.binding_release_id=? AND w.method='automatic'
			WHERE r.release_id=? AND r.id=? AND g.requested_generation=?
			AND (SELECT count(DISTINCT pair.key) FROM jsonb_each(g.catalog_apply_receipt->'positions') pair
				JOIN incoming_group_location_execution l ON l.group_id=g.group_id AND encode(l.variant_id,'hex')=pair.key
				JOIN source_work_variant_identity i ON i.work_id=l.work_id
				JOIN track_source s ON s.track_id=r.track_id AND s.media_variant_id=i.media_variant_id AND s.decision_method='automatic'
				WHERE pair.key IN (?) AND (pair.value->>'position_id')::uuid=r.id
				AND (pair.value->>'provider_track_id')::uuid=w.provider_track_id)=?
			FOR SHARE OF w NOWAIT`, provider, entity, target, edition.decision.GroupID, receipt.ProviderReleaseID,
			album, position, receipt.Generation, bun.List(members), len(members)).Scan(ctx, &local, &same)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		if err != nil {
			return err
		}
		if same {
			continue
		}
		free, err := publishedPairFree(ctx, tx, position, provider, entity)
		if err != nil {
			return err
		}
		if !free {
			return ErrIncomingMatchConflict
		}
		if err := insertMatchingBinding(ctx, tx, "track", provider, entity, local, "automatic", DecisionOriginMatching); err != nil {
			return err
		}
	}
	return nil
}

func (repository *SetupManagerRepository) linkMusicBrainz(ctx context.Context, tx bun.Tx, groupID, runID uuid.UUID, receipt catalogApplyReceipt) error {
	if !receipt.allowsSecondary("musicbrainz") {
		return nil
	}
	edition, err := secondaryMusicBrainz(ctx, tx, groupID, runID)
	if secondaryConflict(err) {
		return nil
	}
	if err != nil || edition.decision.SelectedRelease == nil {
		return err
	}
	return edition.link(ctx, tx, receipt, repository.secondaryScorer)
}

func (edition secondaryEdition) link(ctx context.Context, tx bun.Tx, receipt catalogApplyReceipt, score PublishedChangeScorer) error {
	if !receipt.allowsSecondary(edition.args.Code) {
		return nil
	}
	// Bun supplies the parent transaction's lifetime to the callback.
	// Keep the caller's admission, cancellation and deadline on the savepoint.
	err := tx.RunInTx(ctx, nil, func(_ context.Context, nested bun.Tx) error {
		return edition.bind(ctx, nested, receipt, score)
	})
	if secondaryBusy(err) {
		return ErrSecondaryCatalogBusy
	}
	if secondaryConflict(err) {
		return nil
	}
	return err
}
