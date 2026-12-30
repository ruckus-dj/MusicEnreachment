package persistence

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type secondaryWitness struct {
	PublishedAlbum
	change        secondaryReplacement
	initialArtist bool
}

// A delta is the entire unacknowledged set from one accepted list revision.
type MusicBrainzEditionDelta struct {
	incumbentInputs []publishedIncumbent
	secondary       map[uuid.UUID]secondaryWitness
	Kind            string   `bun:"kind"`
	ListMBID        string   `bun:"list_mbid"`
	Revision        int64    `bun:"content_revision"`
	Keys            []string `bun:"pending_release_mbids"`
}

const currentEditionListsSQL = compilationGroupsSQL + `,
	lists AS (
		SELECT 'artist' AS kind,d.artist_mbid::text AS list_mbid,d.content_revision,d.pending_release_mbids
		FROM provider_artist_discography d JOIN current_source s
			ON s.id=d.provider_source_id AND s.configuration_identity=d.configuration_identity
		WHERE d.pending_release_mbids<>'[]'::jsonb
		UNION ALL
		SELECT 'release_group',l.group_mbid::text,l.content_revision,l.pending_release_mbids
		FROM provider_release_group_list l JOIN current_source s
			ON s.id=l.provider_source_id AND s.configuration_identity=l.configuration_identity
		WHERE l.pending_release_mbids<>'[]'::jsonb AND (
			EXISTS (SELECT FROM compilation_groups g WHERE g.source_id=s.id AND g.configuration_identity=s.configuration_identity
				AND g.group_mbid=l.group_mbid::text)
			-- A crash after replacing the last compilation binding must not
			-- strand this list if the new card lacks compilation evidence.
			OR EXISTS (SELECT FROM jsonb_array_elements_text(l.pending_release_mbids) pending(mbid)
				JOIN provider_local_release b ON b.provider_id=s.provider_id AND b.binding_provider_key=pending.mbid)
		)
	) `

// ReadyEditionDelta reads at most one complete list per sweep. Rotate the
// order so an unavailable projection cannot permanently block other lists.
func (repository *ProviderCacheRepository) ReadyEditionDelta(ctx context.Context, source AutomaticFallbackProviderSource, now time.Time) (*MusicBrainzEditionDelta, error) {
	var delta MusicBrainzEditionDelta
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		err := tx.NewRaw(currentEditionListsSQL+`
			SELECT * FROM lists l WHERE NOT EXISTS (
				SELECT FROM jsonb_array_elements_text(l.pending_release_mbids) AS key(mbid)
				WHERE NOT EXISTS (SELECT FROM provider_source_entity
					WHERE provider_source_id=? AND entity_kind='release' AND provider_key=key.mbid
					AND content_revision>0 AND `+directReleaseTracksSQL+`))
			ORDER BY hashtextextended(kind || list_mbid, ?) LIMIT 1`,
			source.ID, source.ConfigurationIdentity, source.ID, now.Unix()/60).Scan(ctx, &delta)
		if err != nil {
			return err
		}
		snapshot, err := readCanonicalMatchingProjection(ctx, tx, source.Endpoint, source.ConfigurationIdentity, delta.Keys, nil, true, true)
		if err != nil {
			return err
		}
		if snapshot.Source.ID != source.ID {
			return ErrMatchingCanonicalGraphUnavailable
		}
		delta.incumbentInputs, err = delta.incumbents(ctx, tx, source.ID, source.ConfigurationIdentity, uuid.Nil)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Projection reads can take time. Revalidate list membership and source
	// outside the repeatable-read snapshot before handing off to matching.
	var current bool
	err = repository.db.NewRaw(currentEditionListsSQL+`
		SELECT EXISTS (SELECT FROM lists WHERE kind=? AND list_mbid=? AND content_revision=?
			AND pending_release_mbids=to_jsonb(ARRAY[?]::text[]))`, source.ID, source.ConfigurationIdentity,
		delta.Kind, delta.ListMBID, delta.Revision, bun.List(delta.Keys)).Scan(ctx, &current)
	if err != nil || !current {
		return nil, err
	}
	return &delta, nil
}

// A concurrent list refresh or a configuration change leaves the entire
// newer set pending. A repeated delivery must be safe after a caller crash.
func (repository *ProviderCacheRepository) AcknowledgeEditionDelta(ctx context.Context, source AutomaticFallbackProviderSource, delta MusicBrainzEditionDelta, score PublishedChangeScorer) error {
	var misses artistMisses
	switch delta.Kind {
	case "release_group":
	case "artist":
		var err error
		misses, err = repository.reviewArtistDelta(ctx, source, delta, score)
		if err != nil {
			return err
		}
	default:
		return errors.New("unknown MusicBrainz edition list")
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
			return err
		}
		if err := delta.lockPending(ctx, tx, source.ID, source.ConfigurationIdentity); err != nil {
			if errors.Is(err, ErrIncomingMatchConflict) {
				return nil
			}
			return err
		}
		if delta.Kind == "artist" {
			if err := misses.confirm(ctx, tx, source, delta); err != nil {
				return err
			}
		} else if err := delta.lockDestinations(ctx, tx, source.ProviderID, publishedDestinations{}); err != nil {
			return err
		}
		for _, album := range delta.incumbentInputs {
			if witness, ok := delta.secondary[album.ReleaseID]; ok {
				if err := validatePublishedInputs(ctx, tx, album.ReleaseID, witness.PublishedAlbum); err != nil {
					return err
				}
				// A formerly occupied destination or protected edge may
				// have become available since the comparison.
				_, allowed, err := witness.change.allowed(ctx, tx, album.ReleaseID, source.ProviderID, witness.Snapshot)
				if err != nil {
					return err
				}
				if allowed {
					return ErrIncomingMatchConflict
				}
			}
		}
		current, err := delta.incumbents(ctx, tx, source.ID, source.ConfigurationIdentity, uuid.Nil)
		if err != nil {
			return err
		}
		if !slices.Equal(current, delta.incumbentInputs) {
			return ErrIncomingMatchConflict
		}
		for _, album := range current {
			if delta.secondary[album.ReleaseID].initialArtist {
				if err := rememberArtist(ctx, tx, source, album.ReleaseID, delta.ListMBID); err != nil {
					return err
				}
			}
		}
		if err := clearPendingScores(ctx, tx, source.ID, source.ConfigurationIdentity, delta.Kind+":"+delta.ListMBID); err != nil {
			return err
		}
		table, key := delta.tableAndKey()
		return writeCurrentMatchingRow(ctx, tx, "acknowledge edition delta",
			`UPDATE ? SET pending_release_mbids='[]'::jsonb
			WHERE provider_source_id=? AND configuration_identity=? AND ?=? AND content_revision=?
			AND pending_release_mbids=to_jsonb(ARRAY[?]::text[])`, table, source.ID, source.ConfigurationIdentity,
			key, delta.ListMBID, delta.Revision, bun.List(delta.Keys))
	})
}

func (delta MusicBrainzEditionDelta) lockDestinations(ctx context.Context, tx bun.Tx, provider uuid.UUID, destinations publishedDestinations) error {
	for _, album := range delta.incumbentInputs {
		if witness, ok := delta.secondary[album.ReleaseID]; ok || album.Secondary {
			deps := witness.Snapshot.CanonicalDependencies
			if deps == nil {
				return ErrIncomingMatchConflict
			}
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *deps); err != nil {
				return err
			}
			destinations.replace(album.ReleaseID, witness.change)
		} else {
			destinations.albums = append(destinations.albums, album.ReleaseID)
		}
	}
	return destinations.lock(ctx, tx, provider)
}
