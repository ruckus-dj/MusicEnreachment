package persistence

import (
	"context"
	"database/sql"
	"errors"
	"slices"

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

const publishedMembership = `
		AND EXISTS (SELECT FROM ? l WHERE l.provider_source_id=s.id AND l.configuration_identity=s.configuration_identity
			AND l.?=? AND (jsonb_exists(l.release_mbids,b.binding_provider_key) OR EXISTS (
				SELECT FROM provider_source_entity e WHERE e.provider_source_id=s.id AND e.entity_kind='release'
				AND e.provider_key=b.binding_provider_key AND (
					(?='release_group' AND lower(e.fields#>>'{release-group,id}')=?)
					OR (?='artist' AND e.fields->'artist-credit' @> jsonb_build_array(jsonb_build_object('artist',jsonb_build_object('id',?::text))))
				))))`

type publishedIncumbent struct {
	ReleaseID uuid.UUID
	Inputs    string
}

func (delta MusicBrainzEditionDelta) incumbents(ctx context.Context, tx bun.Tx, source uuid.UUID, identity string, only uuid.UUID) ([]publishedIncumbent, error) {
	table, key := delta.tableAndKey()
	var albums []publishedIncumbent
	err := tx.NewRaw(`SELECT d.release_id,jsonb_build_array(d.provider_release_id,d.pinned,
		jsonb_agg(jsonb_build_array(t.position_id,t.generation,t.source_sha256) ORDER BY t.position_id))::text AS inputs`+
		publishedMBFrom+publishedMembership+` AND (? OR d.release_id=?) GROUP BY d.release_id,d.provider_release_id,d.pinned ORDER BY d.release_id`,
		source, identity, table, key, delta.ListMBID, delta.Kind, delta.ListMBID, delta.Kind, delta.ListMBID, only == uuid.Nil, only).Scan(ctx, &albums)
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
	err = processPublishedAlbums(ctx, albums, func(current publishedIncumbent) error {
		releaseID := current.ReleaseID
		var committed publishedIncumbent
		var waiting bool
		err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable}, func(ctx context.Context, tx bun.Tx) error {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
				return err
			}
			if err := delta.lockPending(ctx, tx, source, identity); err != nil {
				return err
			}
			album, err := readPublishedAlbum(ctx, tx, releaseID, source, identity, delta)
			if err == ErrMatchingRecordingCardsUnavailable {
				// Commit enrichment intents, but keep the list pending.
				waiting = true
				return nil
			}
			if err != nil {
				return err
			}
			target, pairs, err := compare(ctx, album)
			if err != nil {
				return err
			}
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *album.Snapshot.CanonicalDependencies); err != nil {
				return err
			}
			// Match the destination-before-album lock order of M17.
			if target != uuid.Nil {
				provider := album.Snapshot.Source.ProviderID
				bindings := []uuid.UUID{target}
				for _, row := range album.Snapshot.Releases {
					if row.ProviderKey == album.CurrentKey {
						bindings = append(bindings, row.ID)
					}
				}
				slices.SortFunc(bindings, compareMatchingUUIDs)
				for _, id := range bindings {
					if err := lockAutomaticBinding(ctx, tx, "release", provider, id); err != nil {
						return err
					}
				}
			}
			// A Local admission also locks its binding before local_release.
			// Include every catalog here, ahead of guardMatchingAlbumAuthority.
			if _, err := tx.ExecContext(ctx, `SELECT local_release_id FROM provider_local_release
				WHERE local_release_id=? OR (provider_id=? AND provider_release_id=?)
				ORDER BY provider_release_id,provider_id FOR UPDATE`, releaseID, album.Snapshot.Source.ProviderID, target); err != nil {
				return err
			}
			if _, err := lockMatchingAlbumCurrent(ctx, tx, releaseID); err != nil {
				return err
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
			return err
		}
		err := apply(id)
		switch {
		case err == nil:
		case PublishedEditionPending(err):
			pending = err
		default:
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	return pending
}

// PublishedEditionPending distinguishes routine deferral from a failed sweep.
func PublishedEditionPending(err error) bool {
	// Only explicit deferrals qualify. A conflict joined with a SQL failure
	// must still reach River with its original diagnostics.
	return err == ErrMatchingRecordingCardsUnavailable || err == ErrIncomingMatchConflict ||
		err == ErrMatchingAlbumReview || err == ErrMatchingCanonicalGraphUnavailable
}
