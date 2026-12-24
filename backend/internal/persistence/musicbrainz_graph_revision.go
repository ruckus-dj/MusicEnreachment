package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type graphIdentity struct {
	kind string
	key  string
}

const invalidateMusicBrainzEvidenceSet = `base_revision=CASE WHEN last_writer=pg_current_xact_id() THEN base_revision ELSE revision END,
	last_writer=pg_current_xact_id(), revision=nextval('public.catalog_edge_revision_seq')`

// Keep the first observation, including absence. Re-reading a key during a
// move must not replace the version used for an earlier decision.
type musicBrainzGraphCapture struct {
	providerID uuid.UUID
	sourceID   uuid.UUID
	observed   map[graphIdentity]int64
	changed    map[graphIdentity]struct{}
}

// Record an effective write against its original observation. The caller
// must observe the key before writing; untouched observations are not bumped.
func (g *musicBrainzGraphCapture) markChanged(kind, key string) {
	if g.sourceID == uuid.Nil {
		key = strings.ToLower(key)
	}
	id := graphIdentity{kind, key}
	if g.changed == nil {
		g.changed = make(map[graphIdentity]struct{})
	}
	g.changed[id] = struct{}{}
}

func (g *musicBrainzGraphCapture) advanceChanges(ctx context.Context, tx bun.Tx) error {
	if len(g.changed) == 0 {
		return nil
	}
	writes := musicBrainzGraphCapture{providerID: g.providerID, sourceID: g.sourceID, observed: make(map[graphIdentity]int64, len(g.changed))}
	for key := range g.changed {
		revision, ok := g.observed[key]
		if !ok {
			return fmt.Errorf("missing MusicBrainz write observation for %s/%s", key.kind, key.key)
		}
		writes.observed[key] = revision
	}
	return writes.advance(ctx, tx)
}

// Registry upserts return true only for a newly inserted identity. An
// existing row's mutable display metadata is not graph topology.
func (g *musicBrainzGraphCapture) writeRegistry(ctx context.Context, tx bun.Tx, kind, key string, id uuid.UUID, query string, args ...any) error {
	var inserted bool
	err := tx.NewRaw(query, args...).Scan(ctx, &inserted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if inserted {
		g.markChanged(kind, key)
		if kind == "release" || kind == "recording" {
			return provisionCatalogOwner(ctx, tx, "provider_"+kind, id)
		}
	}
	return nil
}

// A response can contain many cards. Batch the initial reads by kind before
// any card or cache write can change the evidence being compared.
func observeProviderCards(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, graph ProviderGraph) (musicBrainzGraphCapture, error) {
	capture := musicBrainzGraphCapture{sourceID: sourceID}
	grouped := make(map[string][]string)
	for _, entity := range graph.Entities {
		grouped[entity.Kind] = append(grouped[entity.Kind], entity.ProviderKey)
	}
	for kind, keys := range grouped {
		if err := capture.observe(ctx, tx, kind, keys...); err != nil {
			return capture, err
		}
	}
	return capture, nil
}

// Every effective cache/card mutation already conditionally advances its
// evidence row in the same transaction. Compare the pre-write version for
// those rows; skipped cards require no write and must not invalidate peers.
func (g *musicBrainzGraphCapture) validateCardWrites(ctx context.Context, tx bun.Tx) error {
	if len(g.observed) == 0 {
		return nil
	}
	kinds, keys, versions := g.columns()
	var stale bool
	err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM unnest(ARRAY[?]::text[],ARRAY[?]::text[],ARRAY[?]::bigint[])
			AS e(entity_kind,provider_key,revision)
		LEFT JOIN musicbrainz_evidence_revision r ON r.provider_source_id=?
			AND (r.entity_kind,r.provider_key)=(e.entity_kind,e.provider_key)
		WHERE COALESCE(CASE WHEN r.last_writer=pg_current_xact_id_if_assigned()
			THEN r.base_revision ELSE r.revision END,0)<>e.revision
	)`, bun.List(kinds), bun.List(keys), bun.List(versions), g.sourceID).Scan(ctx, &stale)
	if err != nil {
		return fmt.Errorf("validate source card writes: %w", err)
	}
	if stale {
		return fmt.Errorf("source card changed during projection: %w", errMusicBrainzMergeStale)
	}
	return nil
}

// Logical identities are shared across a provider, accepted evidence is not.
// Both tables use the same sparse revision protocol. Only these fixed SQL
// identifiers vary; owner IDs and keys are always query parameters.
func (g *musicBrainzGraphCapture) revisionSQL(template string) (string, uuid.UUID) {
	if g.sourceID != uuid.Nil {
		return strings.NewReplacer("$table", "musicbrainz_evidence_revision", "$owner", "provider_source_id").Replace(template), g.sourceID
	}
	return strings.NewReplacer("$table", "musicbrainz_graph_revision", "$owner", "provider_id").Replace(template), g.providerID
}

func (g *musicBrainzGraphCapture) remember(id graphIdentity, revision int64) {
	if g.observed == nil {
		g.observed = make(map[graphIdentity]int64)
	}
	if _, ok := g.observed[id]; !ok {
		g.observed[id] = revision
	}
}

func (g *musicBrainzGraphCapture) observe(ctx context.Context, tx bun.Tx, kind string, keys ...string) error {
	var missing []string
	for _, key := range keys {
		// Registry binding keys are normalized; source cards use the exact
		// provider key, including any noncanonical discovery identifier.
		if g.sourceID == uuid.Nil {
			key = strings.ToLower(key)
		}
		id := graphIdentity{kind, key}
		if _, ok := g.observed[id]; !ok {
			missing = append(missing, id.key)
			g.remember(id, 0)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var rows []struct {
		ProviderKey string
		Revision    int64
	}
	query, owner := g.revisionSQL(`SELECT provider_key,
		CASE WHEN last_writer=pg_current_xact_id_if_assigned() THEN base_revision ELSE revision END AS revision FROM $table
		WHERE $owner=? AND entity_kind=? AND provider_key IN (?)`)
	if err := tx.NewRaw(query, owner, kind, bun.List(missing)).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("observe MusicBrainz graph: %w", err)
	}
	for _, row := range rows {
		g.observed[graphIdentity{kind, row.ProviderKey}] = row.Revision
	}
	return nil
}

func (g *musicBrainzGraphCapture) columns() ([]string, []string, []int64) {
	kinds := make([]string, 0, len(g.observed))
	keys := make([]string, 0, len(g.observed))
	versions := make([]int64, 0, len(g.observed))
	for id, revision := range g.observed {
		kinds = append(kinds, id.kind)
		keys = append(keys, id.key)
		versions = append(versions, revision)
	}
	return kinds, keys, versions
}

// The two writes are disjoint: only a previously absent key that the move
// did not create can be inserted. Never recreate a lost positive revision.
func (g *musicBrainzGraphCapture) advance(ctx context.Context, tx bun.Tx) error {
	if len(g.observed) == 0 {
		return nil
	}
	kinds, keys, versions := g.columns()
	var matched int
	query, owner := g.revisionSQL(`WITH expected AS (
			SELECT ?::uuid AS $owner, e.* FROM unnest(ARRAY[?]::text[],ARRAY[?]::text[],ARRAY[?]::bigint[])
				AS e(entity_kind,provider_key,revision)
			ORDER BY entity_kind,provider_key
		), created AS (
			INSERT INTO $table
				($owner,entity_kind,provider_key,revision,last_writer,base_revision)
			SELECT $owner,entity_kind,provider_key,nextval('public.catalog_edge_revision_seq'),pg_current_xact_id(),0
			FROM expected e WHERE e.revision=0 AND NOT EXISTS (
				SELECT 1 FROM $table r WHERE (r.$owner,r.entity_kind,r.provider_key)
					=(e.$owner,e.entity_kind,e.provider_key))
			ON CONFLICT DO NOTHING RETURNING 1
		), advanced AS (
			UPDATE $table r SET revision=nextval('public.catalog_edge_revision_seq'),
				last_writer=pg_current_xact_id(),base_revision=e.revision
			FROM expected e WHERE (r.$owner,r.entity_kind,r.provider_key)=(e.$owner,e.entity_kind,e.provider_key)
				AND CASE WHEN r.last_writer=pg_current_xact_id() THEN r.base_revision ELSE r.revision END=e.revision
			RETURNING 1
		)
		SELECT (SELECT count(*) FROM created)+(SELECT count(*) FROM advanced)`)
	err := tx.NewRaw(query, owner, bun.List(kinds), bun.List(keys), bun.List(versions)).Scan(ctx, &matched)
	if err != nil {
		return fmt.Errorf("advance MusicBrainz graph: %w", err)
	}
	if matched != len(g.observed) {
		return fmt.Errorf("matched %d of %d MusicBrainz graph keys: %w", matched, len(g.observed), errMusicBrainzMergeStale)
	}
	return nil
}

// Refresh and automatic apply acquire all card keys in the same order. Row
// locks alone cannot protect a missing artist card against its first insert.
// The source and entity kind separate identical keys in different catalogs.
func lockMatchingCards[T any](ctx context.Context, tx bun.Tx, sourceID uuid.UUID, cards map[graphIdentity]T, shared bool) error {
	if len(cards) == 0 {
		return nil
	}
	keys := make([]string, 0, len(cards))
	for card := range cards {
		keys = append(keys, card.kind+":"+card.key)
	}
	fn := "pg_advisory_xact_lock"
	if shared {
		fn = "pg_advisory_xact_lock_shared"
	}
	_, err := tx.ExecContext(ctx, `SELECT `+fn+`(key) FROM (
 SELECT DISTINCT hashtextextended('matching-card:' || ?::text || ':' || card, 0) AS key
 FROM unnest(ARRAY[?]::text[]) AS cards(card) ORDER BY key
 ) ordered`, sourceID, bun.List(keys))
	if err != nil {
		return fmt.Errorf("lock matching provider cards: %w", err)
	}
	return nil
}
