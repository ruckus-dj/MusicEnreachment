package persistence

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type PublishedSearchResult struct {
	Target   uuid.UUID
	Pairs    []MatchingLayoutDecisionAssignment
	Local    domain.LocalSelectionEvidence
	Evidence []MatchingProviderLayoutEvidence
}

// Release the read transaction before retrieving candidates.
func (repository *ProviderCacheRepository) ReadPublishedSearch(ctx context.Context, args PublishedSearchArgs, now time.Time) (PublishedAlbum, error) {
	var album PublishedAlbum
	d, _ := ctx.Value(musicBrainzJobKey{}).(*musicBrainzDelivery)
	var retry bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		_, until, err := publishedSearchLease(ctx, tx, args, now)
		if err != nil {
			return err
		}
		live := until.After(now)
		retry = args.Code == "musicbrainz" && d != nil && d.job != nil && d.job.Attempt > 0 && d.job.AttemptedAt != nil &&
			(!live || until.Before(d.job.AttemptedAt.Add(15*time.Minute)))
		if !live && !retry {
			return ErrIncomingMatchConflict
		}
		album, err = readPublishedCurrent(ctx, tx, args.ReleaseID)
		return err
	})
	if err != nil || !retry {
		return album, err
	}
	// FIRST can add a previously absent CURRENT even while the old RR
	// snapshot remains readable. Reacquire all gates and read after locking.
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		_, until, err := publishedSearchLease(ctx, tx, args, now)
		if err != nil {
			return err
		}
		return d.recoverPublishedPageOwner(ctx, tx, args, album, now, until.After(now))
	})
	return album, err
}

func (result PublishedSearchResult) validate(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, provider uuid.UUID) error {
	if args.Code == "local" {
		if provider != localProviderID || result.Target != uuid.Nil && !slices.Contains(result.Local.ReleaseIDs, result.Target) {
			return ErrIncomingMatchConflict
		}
		return ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, result.Local.HeaderDigest, result.Local.ReleaseIDs, result.Local.LayoutDigest)
	}
	for _, stage := range result.Evidence {
		if stage.ProviderID != provider || stage.ProviderSourceID != args.SourceID || stage.ConfigurationIdentity != args.ConfigurationIdentity {
			return ErrIncomingMatchConflict
		}
	}
	if err := validateMatchingLocalRecheckEvidenceTx(ctx, tx, result.Evidence); err != nil {
		return err
	}
	if result.Target != uuid.Nil {
		var key string
		if err := tx.NewRaw(`SELECT provider_key FROM provider_release WHERE id=? AND provider_id=?`, result.Target, provider).Scan(ctx, &key); err != nil {
			return err
		}
		if !slices.Contains(result.Evidence[len(result.Evidence)-1].ReleaseKeys, key) {
			return ErrIncomingMatchConflict
		}
	}
	return nil
}

// The provider call has finished. Revalidate its evidence before admitting
// a trial. CompletePublishedSearch still repeats all live application checks.
func (repository *ProviderCacheRepository) ScorePublishedSearch(ctx context.Context, args PublishedSearchArgs, now time.Time,
	album PublishedAlbum, evidence PublishedSearchResult, score PublishedChangeScorer,
) (PublishedSearchResult, error) {
	var result PublishedSearchResult
	var trace publishedTrace
	ctx = context.WithValue(ctx, publishedTraceKey{}, &trace)
	err := runEditionTx(ctx, repository.db, nil, func(tx bun.Tx, attempt *editionAttempt) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		provider, err := lockPublishedSearch(ctx, tx, args, now)
		if err != nil {
			return err
		}
		if err := evidence.validate(ctx, tx, args, provider); err != nil {
			return err
		}
		if err := validatePublishedInputs(ctx, tx, args.ReleaseID, album); err != nil {
			return err
		}
		owner, err := lockPublishedExecution(ctx, tx, args, now)
		if err != nil {
			return err
		}
		trace.owner = owner != nil
		attempt.now = now
		attempt.pending = "{}"
		result, err = attempt.score(ctx, tx, args, MusicBrainzEditionDelta{}, album, trace.observe(score))
		trace.result(attempt, result, err)
		return err
	})
	trace.log(ctx, repository.db, "score", err)
	return result, err
}

func (repository *ProviderCacheRepository) CompletePublishedSearch(ctx context.Context, args PublishedSearchArgs, now time.Time, expected PublishedAlbum, result PublishedSearchResult) error {
	var trace publishedTrace
	ctx = context.WithValue(ctx, publishedTraceKey{}, &trace)
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		provider, err := lockPublishedSearch(ctx, tx, args, now)
		if err != nil {
			return err
		}
		if err := result.validate(ctx, tx, args, provider); err != nil {
			return err
		}
		if err := lockPublishedDestination(ctx, tx, args.ReleaseID, provider, result.Target); err != nil {
			return err
		}
		// Recheck eligibility after waiting for binding, album and pin writers.
		if _, err := lockPublishedSearch(ctx, tx, args, now); err != nil {
			return err
		}
		if err := validatePublishedInputs(ctx, tx, args.ReleaseID, expected); err != nil {
			return err
		}
		owner, err := lockPublishedExecution(ctx, tx, args, now)
		if err != nil {
			return err
		}
		trace.owner = owner != nil
		if err := addPublishedBindings(ctx, tx, args, provider, expected, result); err != nil {
			return err
		}
		err = writeCurrentMatchingRow(ctx, tx, "finish published catalog search",
			`UPDATE catalog_search_schedule SET delivery_id=NULL,mb_river_job_id=NULL,retry_after=NULL,last_success_at=?
				WHERE release_id=? AND code=? AND delivery_id=? AND pending_local_editions='{}'::jsonb
				AND (?::bigint IS NULL OR mb_river_job_id=?)`, now, args.ReleaseID, args.Code, args.DeliveryID, owner, owner)
		if owner != nil && errors.Is(err, errMatchingClaimLost) {
			return ErrIncomingMatchConflict
		}
		return err
	})
	trace.log(ctx, repository.db, "complete", err)
	return err
}

func validatePublishedInputs(ctx context.Context, tx bun.Tx, id uuid.UUID, expected PublishedAlbum) error {
	for i, query := range []string{
		`SELECT source_sha256 FROM media_variant WHERE source_sha256 IN (SELECT p.source_sha256 FROM track_publication p JOIN release_track r ON r.id=p.position_id WHERE r.release_id=?) ORDER BY source_sha256 FOR UPDATE`,
		`SELECT id FROM media_metadata_result WHERE source_sha256 IN (SELECT p.source_sha256 FROM track_publication p JOIN release_track r ON r.id=p.position_id WHERE r.release_id=?) ORDER BY id FOR SHARE`,
		`SELECT id FROM media_fingerprint_result WHERE source_sha256 IN (SELECT p.source_sha256 FROM track_publication p JOIN release_track r ON r.id=p.position_id WHERE r.release_id=?) ORDER BY id FOR SHARE`,
		`SELECT id FROM media_probe_result WHERE id IN (SELECT p.source_probe_result_id FROM track_publication p JOIN release_track r ON r.id=p.position_id WHERE r.release_id=?) ORDER BY id FOR SHARE`,
	} {
		if _, err := tx.ExecContext(ctx, query+" NOWAIT", id); err != nil {
			publishedLockFailure(ctx, [...]string{"variant", "metadata", "fingerprint", "probe"}[i], err)
			return matchingDestinationError(err)
		}
	}
	current, err := readPublishedCurrent(ctx, tx, id)
	if err != nil {
		return err
	}
	if current.editionInputs != expected.editionInputs || current.Threshold != expected.Threshold || !maps.Equal(current.Positions, expected.Positions) || !maps.Equal(current.Generations, expected.Generations) {
		return ErrIncomingMatchConflict
	}
	before, err := matchingLocalRecheckCaptureDigest(expected.Captures)
	if err != nil {
		return err
	}
	after, err := matchingLocalRecheckCaptureDigest(current.Captures)
	if err != nil {
		return err
	}
	if before != after {
		return ErrIncomingMatchConflict
	}
	return nil
}

// One conflict rolls back the release and every position in the caller's
// transaction. Never remap a track shared with a different position.
func insertPublishedBindings(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, providerID, target uuid.UUID, tracks map[uuid.UUID]uuid.UUID) error {
	return bindPublishedBeforePromotion(ctx, tx, args, providerID, target, tracks, nil)
}

func bindPublishedBeforePromotion(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, providerID, target uuid.UUID,
	tracks map[uuid.UUID]uuid.UUID, bindIncoming func() error,
) error {
	releaseID := args.ReleaseID
	positions := slices.SortedFunc(maps.Keys(tracks), compareMatchingUUIDs)
	choices := make(map[uuid.UUID]metadataEdition)
	for _, id := range append(positions, uuid.Nil) {
		choice, err := readMetadataEdition(ctx, tx, releaseID, id)
		if err != nil {
			return err
		}
		if choice.ProviderReleaseID == uuid.Nil {
			return ErrIncomingMatchConflict
		}
		choices[id] = choice
	}
	if err := requireCurrentMatchingRelease(ctx, tx, providerID, target); err != nil {
		return err
	}
	fill := args.EditionEvent != uuid.Nil
	inserted := false
	if !fill {
		if err := insertMatchingBinding(ctx, tx, "release", providerID, target, releaseID, "automatic", DecisionOriginMatching); err != nil {
			return err
		}
		inserted = true
	}
	slices.SortFunc(positions, func(a, b uuid.UUID) int {
		return compareMatchingUUIDs(tracks[a], tracks[b])
	})
	for _, position := range positions {
		entity := tracks[position]
		if err := tryAutomaticBinding(ctx, tx, "track", providerID, entity); err != nil {
			return err
		}
		if fill {
			if choices[position].ProviderReleaseID == target {
				continue
			}
			free, err := publishedPairFree(ctx, tx, position, providerID, entity)
			if err != nil {
				return err
			}
			if !free {
				continue
			}
		}
		var local uuid.UUID
		// MusicBrainz stores presence on the accepted source projection.
		// The shared track row holds its identity even when present is false.
		err := tx.NewRaw(`SELECT r.track_id FROM release_track r
			JOIN provider_release_track pt ON pt.provider_id=? AND pt.release_id=? AND pt.id=?
			WHERE (CASE WHEN ?='local' THEN pt.present ELSE EXISTS (
				SELECT FROM provider_source_release_track st WHERE st.provider_source_id=?
				AND st.provider_id=pt.provider_id AND st.release_id=pt.release_id AND st.track_id=pt.id AND st.present
			) END) AND r.id=? AND r.release_id=? AND NOT EXISTS (
				SELECT FROM release_track other WHERE other.track_id=r.track_id AND other.id<>r.id)`,
			providerID, target, entity, args.Code, args.SourceID, position, releaseID).Scan(ctx, &local)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		if err != nil {
			return err
		}
		if !fill {
			var existing uuid.UUID
			err = tx.NewRaw(`SELECT provider_track_id FROM provider_local_track
				WHERE provider_id=? AND local_track_id=? FOR UPDATE NOWAIT`, providerID, local).Scan(ctx, &existing)
			if err == nil {
				if existing != entity {
					return ErrIncomingMatchConflict
				}
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				publishedDestinationFailure(ctx, "provider_local_track", err)
				return matchingDestinationError(err)
			}
		}
		if err := insertMatchingBinding(ctx, tx, "track", providerID, entity, local, "automatic", DecisionOriginMatching); err != nil {
			return err
		}
		inserted = true
	}
	// Promotion snapshots the whole album. Receipt pairs must be present
	// by then, but cannot themselves authorize a switch.
	if bindIncoming != nil {
		if err := bindIncoming(); err != nil {
			return err
		}
	}
	for id, before := range choices {
		after, err := readMetadataEdition(ctx, tx, releaseID, id)
		if err != nil {
			return err
		}
		if before != after {
			return ErrIncomingMatchConflict
		}
	}
	if !inserted {
		return nil
	}
	return promotePublishedCatalog(ctx, tx, args, choices[uuid.Nil], target, tracks)
}

func lockPublishedDestination(ctx context.Context, tx bun.Tx, releaseID, provider, target uuid.UUID) error {
	return (publishedDestinations{albums: []uuid.UUID{releaseID}, editions: []uuid.UUID{target}}).lock(ctx, tx, provider)
}

type publishedDestinations struct {
	albums   []uuid.UUID
	editions []uuid.UUID
	parents  []uuid.UUID
}

func (d *publishedDestinations) replace(release uuid.UUID, change secondaryReplacement) {
	d.albums = append(d.albums, release)
	d.editions = append(d.editions, change.old, change.target)
	d.parents = append(d.parents, change.old, change.target)
}

func orderedDestinations(ids []uuid.UUID) []uuid.UUID {
	slices.SortFunc(ids, compareMatchingUUIDs)
	return slices.DeleteFunc(slices.Compact(ids), func(id uuid.UUID) bool { return id == uuid.Nil })
}

// Collect the entire ACK before taking the first binding. A per-album loop
// would acquire the next album's binding below the previous album's pairs.
func (d publishedDestinations) lock(ctx context.Context, tx bun.Tx, provider uuid.UUID) error {
	if len(d.albums) == 0 {
		return nil
	}
	albums, editions, parents := orderedDestinations(d.albums), orderedDestinations(d.editions), orderedDestinations(d.parents)
	for _, id := range editions {
		if err := tryAutomaticBinding(ctx, tx, "release", provider, id); err != nil {
			return err
		}
	}
	if err := lockMatchingDestinations(ctx, tx, albums, provider, editions); err != nil {
		return err
	}
	// The parent FK protects absent track bindings. Never hold it while
	// acquiring the album or a position already owned by FIRST.
	if len(parents) != 0 {
		if _, err := tx.ExecContext(ctx, `SELECT id FROM provider_release WHERE provider_id=? AND id IN (?)
			ORDER BY id FOR UPDATE NOWAIT`, provider, bun.List(parents)); err != nil {
			publishedDestinationFailure(ctx, "provider_release", err)
			return matchingDestinationError(err)
		}
	}
	return matchingDestinationError(lockMatchingAlbumAuthority(ctx, tx, albums, editions...))
}

func lockMatchingDestinations(ctx context.Context, tx bun.Tx, albums []uuid.UUID, provider uuid.UUID, editions []uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=ANY(ARRAY[?]::uuid[]) OR (provider_id=? AND provider_release_id=ANY(ARRAY[?]::uuid[]))
		ORDER BY provider_release_id,provider_id FOR UPDATE NOWAIT`, bun.List(albums), provider, bun.List(editions)); err != nil {
		publishedDestinationFailure(ctx, "provider_local_release", err)
		return matchingDestinationError(err)
	}
	if len(albums) == 0 {
		return nil
	}
	return matchingDestinationError(lockMatchingAlbumRowsNowait(ctx, tx, albums))
}

func matchingDestinationError(err error) error {
	if err != nil && deliverydiagnostic.SQLStateOf(err) == "55P03" {
		return errors.Join(ErrIncomingMatchConflict, err)
	}
	return err
}

func addPublishedBindings(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, provider uuid.UUID, expected PublishedAlbum, result PublishedSearchResult) error {
	tracks, err := result.bindingTargets(expected)
	if err != nil || len(tracks) == 0 {
		return err
	}
	return insertPublishedBindings(ctx, tx, args, provider, result.Target, tracks)
}

// Secondary bindings may omit CURRENT positions. Each supplied pair must
// identify exactly one position and a distinct track on the winning release.
func (result PublishedSearchResult) bindingTargets(expected PublishedAlbum) (map[uuid.UUID]uuid.UUID, error) {
	if len(result.Pairs) == 0 {
		return nil, nil
	}
	if result.Target == uuid.Nil {
		return nil, ErrIncomingMatchConflict
	}
	tracks, lost := publishedTargets(expected.Positions, result.Pairs)
	for _, position := range lost {
		delete(tracks, position)
	}
	// Each pair contributes at most one surviving position because shared
	// targets are lost. Equal counts mean every pair matched exactly once.
	if len(tracks) != len(result.Pairs) {
		return nil, ErrIncomingMatchConflict
	}
	return tracks, nil
}
