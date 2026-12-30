package persistence

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func (delta MusicBrainzEditionDelta) tableAndKey() (bun.Ident, bun.Ident) {
	if delta.Kind == "artist" {
		return "provider_artist_discography", "artist_mbid"
	}
	return "provider_release_group_list", "group_mbid"
}

// Serialize the decision with list extensions and acknowledgement.
func (delta MusicBrainzEditionDelta) lockPending(ctx context.Context, tx bun.Tx, source uuid.UUID, identity string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
		return err
	}
	table, key := delta.tableAndKey()
	var revision int64
	err := tx.NewRaw(currentEditionListsSQL+`
		SELECT target.content_revision FROM ? target
		WHERE target.provider_source_id=? AND target.configuration_identity=? AND target.?=?
		AND target.content_revision=? AND target.pending_release_mbids=to_jsonb(ARRAY[?]::text[])
		AND EXISTS (SELECT FROM lists WHERE kind=? AND list_mbid=?)
		FOR UPDATE OF target`, source, identity, table, source, identity, key, delta.ListMBID,
		delta.Revision, bun.List(delta.Keys), delta.Kind, delta.ListMBID).Scan(ctx, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIncomingMatchConflict
	}
	return err
}

// A first artist comparison may itself have bound the only new ID.
func (delta MusicBrainzEditionDelta) membership() string {
	artist := ""
	if delta.Kind == "artist" {
		artist = ` OR (d.provider_release_id<>b.provider_release_id AND EXISTS (SELECT FROM release_artist credit JOIN provider_local_artist artist
			ON artist.local_artist_id=credit.artist_id AND artist.provider_id=b.provider_id
			WHERE credit.release_id=d.release_id AND artist.binding_provider_key=l.artist_mbid::text))`
	}
	return `
		AND EXISTS (SELECT FROM ? l WHERE l.provider_source_id=s.id AND l.configuration_identity=s.configuration_identity
			AND l.?=?
			AND (jsonb_exists(l.release_mbids,b.binding_provider_key) OR EXISTS (
				SELECT FROM provider_source_entity e WHERE e.provider_source_id=s.id AND e.entity_kind='release'
				AND e.provider_key=b.binding_provider_key AND (
					(?='release_group' AND lower(e.fields#>>'{release-group,id}')=?)
					OR (?='artist' AND e.fields->'artist-credit' @> jsonb_build_array(jsonb_build_object('artist',jsonb_build_object('id',?::text))))
				))` + artist + `))`
}

// Even within one provider, a detached binding is only a graph candidate.
const publishedSecondarySQL = `(d.provider_id<>b.provider_id OR d.provider_release_id<>b.provider_release_id
	OR NOT (` + acceptedEditionBoundSQL + `))`

type publishedIncumbent struct {
	ReleaseID  uuid.UUID
	CurrentKey string
	Inputs     string
	Secondary  bool
}

func (delta MusicBrainzEditionDelta) incumbents(ctx context.Context, tx bun.Tx, source uuid.UUID, identity string, only uuid.UUID) ([]publishedIncumbent, error) {
	table, key := delta.tableAndKey()
	// Skip a single already-bound ID on replay or initial artist insertion.
	// Keep the post-write witness through ACK for this delivery.
	if len(delta.Keys) == 0 {
		return nil, ErrIncomingMatchConflict
	}
	witnesses := []uuid.UUID{only}
	for id := range delta.secondary {
		witnesses = append(witnesses, id)
	}
	var albums []publishedIncumbent
	err := tx.NewRaw(`SELECT d.release_id,b.binding_provider_key AS current_key,`+publishedSecondarySQL+` AS secondary,
		jsonb_build_array((`+matchingEditionWitnessSQL+`),
		jsonb_agg(jsonb_build_array(t.position_id,t.generation,t.source_sha256,r.track_id,
			(SELECT st.present FROM provider_local_track bt LEFT JOIN provider_source_release_track st
				ON st.provider_source_id=s.id AND st.track_id=bt.provider_track_id
				WHERE bt.provider_id=b.provider_id AND bt.local_track_id=r.track_id)) ORDER BY t.position_id))::text AS inputs`+
		publishedMBFrom+delta.membership()+` AND (? OR d.release_id=?)
		AND (d.provider_id=b.provider_id OR d.release_id IN (?) OR NOT (? AND b.binding_provider_key=?))
		GROUP BY d.decision_id,d.release_id,b.provider_id,b.provider_release_id,b.binding_provider_key ORDER BY d.release_id`,
		source, identity, table, key, delta.ListMBID, delta.Kind, delta.ListMBID, delta.Kind, delta.ListMBID, only == uuid.Nil, only,
		bun.List(witnesses), len(delta.Keys) == 1, delta.Keys[0]).Scan(ctx, &albums)
	return albums, err
}

// Process one album per transaction. A failed later album cannot lose the
// earlier decision or cause the same review to be issued again on retry.
func (repository *SetupManagerRepository) ApplyPublishedEditions(ctx context.Context, source uuid.UUID, identity string, delivery *MusicBrainzEditionDelta,
	compare func(context.Context, PublishedAlbum) (uuid.UUID, []MatchingLayoutDecisionAssignment, error),
) error {
	if delivery == nil || (delivery.Kind != "artist" && delivery.Kind != "release_group") || delivery.Revision < 1 || len(delivery.Keys) == 0 {
		return ErrIncomingMatchConflict
	}
	delivery.secondary = nil
	delta := *delivery
	if err := ctx.Err(); err != nil {
		return err
	}
	var albums []publishedIncumbent
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
			return err
		}
		if err := delta.lockPending(ctx, tx, source, identity); err != nil {
			return err
		}
		var err error
		albums, err = delta.incumbents(ctx, tx, source, identity, uuid.Nil)
		return err
	})
	if err != nil {
		return err
	}
	// Do not expose provisional decisions from an aborted transaction.
	expected := make([]publishedIncumbent, 0, len(albums))
	secondary := make(map[uuid.UUID]secondaryWitness)
	err = processPublishedAlbums(ctx, albums, func(current publishedIncumbent) error {
		releaseID := current.ReleaseID
		var committed publishedIncumbent
		var waiting bool
		err := runEditionTx(ctx, repository.db, &sql.TxOptions{Isolation: sql.LevelSerializable}, func(tx bun.Tx, attempt *editionAttempt) error {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
				return err
			}
			if err := delta.lockPending(ctx, tx, source, identity); err != nil {
				return err
			}
			// A late artist binding needs the entire discography in this
			// comparison. The original pending set remains the ACK fence.
			comparison := delta
			var initial bool
			if current.Secondary && delta.Kind == "artist" {
				if err := tx.NewRaw(`SELECT EXISTS (SELECT 1`+artistReviewFrom+`
					AND target.release_id=? AND target.artist_mbid=? AND NOT `+reviewedArtistSQL+`)`,
					source, identity, releaseID, delta.ListMBID).Scan(ctx, &initial); err != nil {
					return err
				}
				if initial {
					scope := AutomaticFallbackProviderSource{ID: source, ConfigurationIdentity: identity}
					keys, err := initialArtistKeys(ctx, tx, scope, delta)
					if err == ErrMatchingRecordingCardsUnavailable {
						waiting = true
						return nil
					}
					if err != nil {
						return err
					}
					comparison.Keys = keys
				}
			}
			album, err := readPublishedAlbum(ctx, tx, current, source, identity, comparison)
			if err == ErrMatchingRecordingCardsUnavailable {
				// Commit enrichment intents, but keep the list pending.
				waiting = true
				return nil
			}
			if err != nil {
				return err
			}
			args := PublishedSearchArgs{ReleaseID: releaseID, Code: "musicbrainz", SourceID: source, ConfigurationIdentity: identity}
			result, err := attempt.score(ctx, tx, args, delta, album, func(ctx context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
				target, pairs, err := compare(ctx, album)
				return PublishedSearchResult{Target: target, Pairs: pairs}, err
			})
			if err != nil {
				return err
			}
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *album.Snapshot.CanonicalDependencies); err != nil {
				return err
			}
			if current.Secondary {
				change, err := result.replacement(album)
				if err != nil {
					return err
				}
				provider := album.Snapshot.Source.ProviderID
				if err := change.lock(ctx, tx, releaseID, provider); err != nil {
					return err
				}
				before, err := delta.incumbents(ctx, tx, source, identity, releaseID)
				if err != nil {
					return err
				}
				if len(before) != 1 || before[0] != current {
					return ErrIncomingMatchConflict
				}
				if err := validatePublishedInputs(ctx, tx, releaseID, album); err != nil {
					return err
				}
				if err := change.apply(ctx, tx, args, provider, album.Snapshot); err != nil {
					return err
				}
				after, err := delta.incumbents(ctx, tx, source, identity, releaseID)
				if err != nil {
					return err
				}
				if len(after) != 1 {
					return ErrIncomingMatchConflict
				}
				committed = after[0]
				attempt.keepPairs = committed.CurrentKey == current.CurrentKey
				if err := tx.NewRaw(`SELECT (`+matchingEditionWitnessSQL+`)::text FROM (VALUES (?::uuid)) d(release_id)`, releaseID).Scan(ctx, &album.editionInputs); err != nil {
					return err
				}
				album.CurrentKey = committed.CurrentKey
				album.Snapshot = ProviderMatchingSnapshot{CanonicalDependencies: album.Snapshot.CanonicalDependencies}
				secondary[releaseID] = secondaryWitness{PublishedAlbum: album, change: change, initialArtist: initial}
				return nil
			}
			target, pairs := result.Target, result.Pairs
			destinations := publishedDestinations{albums: []uuid.UUID{releaseID}, editions: []uuid.UUID{target}}
			if target != uuid.Nil {
				for _, row := range album.Snapshot.Releases {
					if row.ProviderKey == album.CurrentKey {
						destinations.editions = append(destinations.editions, row.ID)
					}
				}
			}
			if err := destinations.lock(ctx, tx, album.Snapshot.Source.ProviderID); err != nil {
				return err
			}
			before, err := delta.incumbents(ctx, tx, source, identity, releaseID)
			if err != nil {
				return err
			}
			if len(before) != 1 || before[0] != current {
				return ErrIncomingMatchConflict
			}
			if err := replacePublishedEdition(ctx, tx, releaseID, album, target, pairs); err != nil {
				return err
			}
			after, err := delta.incumbents(ctx, tx, source, identity, releaseID)
			if err != nil {
				return err
			}
			if len(after) != 1 {
				return ErrIncomingMatchConflict
			}
			committed = after[0]
			attempt.keepPairs = committed.CurrentKey == current.CurrentKey
			return nil
		})
		if err != nil {
			return err
		}
		if waiting {
			return ErrMatchingRecordingCardsUnavailable
		}
		expected = append(expected, committed)
		return nil
	})
	if err == nil {
		delivery.incumbentInputs = expected
		delivery.secondary = secondary
	}
	return err
}

// A blocked album leaves the delta pending without starving later albums.
// Re-read every affected album on retry, including previously completed ones.
func processPublishedAlbums[T any](ctx context.Context, albums []T, apply func(T) error) error {
	var failures []error
	var pending error
	for _, id := range albums {
		if err := ctx.Err(); err != nil {
			if len(failures) != 0 {
				return errors.Join(append(failures, err)...)
			}
			return err
		}
		err := apply(id)
		switch {
		case err == nil:
		case PublishedEditionPending(err):
			if pending != ErrEditionScoreBlocked {
				pending = err
			}
		default:
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		if pending == ErrEditionScoreBlocked {
			failures = append(failures, pending)
		}
		return errors.Join(failures...)
	}
	return pending
}

// PublishedEditionPending distinguishes routine deferral from a failed sweep.
func PublishedEditionPending(err error) bool {
	// Only explicit deferrals qualify. A conflict joined with a SQL failure
	// must still reach River with its original diagnostics.
	return err == ErrEditionScoreBlocked || err == ErrMatchingRecordingCardsUnavailable || err == ErrIncomingMatchConflict ||
		err == ErrMatchingAlbumReview || err == ErrMatchingCanonicalGraphUnavailable
}
