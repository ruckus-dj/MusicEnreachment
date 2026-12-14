package bindingidentity

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// InsertAliasSQL consumes an INSERT returning the actual accepted edge, so a
// skipped INSERT cannot retire a key. The circular alias/retired-identity FKs
// remain immediate: both rows change in one statement. Live binding and alias
// target FKs reject retirement if another writer still references the key.
func InsertAliasSQL(insert string) string {
	return `WITH accepted AS (` + insert + ` RETURNING provider_id,entity_kind,old_provider_key,target_provider_key),
		target_provision AS (` + provisionSQL(`SELECT provider_id,entity_kind,target_provider_key AS provider_key FROM accepted`) + `)
		INSERT INTO musicbrainz_binding_eligibility(provider_id,entity_kind,provider_key,bindable)
		SELECT provider_id,entity_kind,old_provider_key,false FROM accepted
		ON CONFLICT (provider_id,entity_kind,provider_key) DO UPDATE SET bindable=false
		WHERE musicbrainz_binding_eligibility.bindable`
}

// RetargetAliases flattens an exact set of predecessor edges. It can change
// only the current destination, never the source or originally accepted issue
// target.
func RetargetAliases(ctx context.Context, db bun.IDB, providerID uuid.UUID, kind, from, to string, predecessors []string) (sql.Result, error) {
	return db.ExecContext(ctx, RetargetAliasesSQL(), providerID, kind, to, from, bun.List(predecessors))
}

// RetargetAliasesSQL is the same exact-edge write exposed for transactional
// fixtures that also exercise a revision fence.
func RetargetAliasesSQL() string {
	return `WITH target AS (
			SELECT ?::uuid AS provider_id,?::text AS entity_kind,?::uuid AS mbid
		), target_provision AS (` + provisionSQL(`SELECT provider_id,entity_kind,mbid::text AS provider_key FROM target`) + `)
		UPDATE musicbrainz_accepted_alias a SET target_mbid=t.mbid FROM target t
		WHERE a.provider_id=t.provider_id AND a.entity_kind=t.entity_kind
			AND a.target_mbid=? AND a.old_mbid IN (?)`
}
