// Package bindingidentity implements explicit writes to canonical binding eligibility.
package bindingidentity

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type bindingTable struct {
	kind, eligibilityKind                                      string
	registryJoin, releaseColumn, releaseSelect, releaseDerived string
}

func table(kind string) bindingTable {
	switch kind {
	case "artist", "recording", "release":
		return bindingTable{
			kind: kind, eligibilityKind: kind,
			registryJoin: "provider_" + kind + " r",
		}
	case "track":
		return bindingTable{
			kind: kind, eligibilityKind: "release",
			registryJoin: `(provider_release_track t JOIN provider_release r
				ON (r.provider_id,r.id)=(t.provider_id,t.release_id))`,
			releaseColumn:  ",binding_release_id",
			releaseSelect:  ",release_id",
			releaseDerived: ",t.release_id",
		}
	default:
		panic("unsupported provider binding kind: " + kind)
	}
}

func (b bindingTable) registryAlias() string {
	if b.kind == "track" {
		return "t"
	}
	return "r"
}

// ProvisionEntity prepares the canonical identity for a binding write inside
// the caller's transaction. No existing identity is changed or locked by a read.
func ProvisionEntity(ctx context.Context, tx bun.Tx, kind string, providerID, entityID uuid.UUID) error {
	b := table(kind)
	alias := b.registryAlias()
	_, err := tx.ExecContext(ctx, provisionSQL(`SELECT `+alias+`.provider_id,'`+b.eligibilityKind+`'::text AS entity_kind,r.binding_provider_key AS provider_key
		FROM `+b.registryJoin+` WHERE (`+alias+`.provider_id,`+alias+`.id)=(?,?)`), providerID, entityID)
	if err != nil {
		return fmt.Errorf("provision provider binding identity: %w", err)
	}
	return nil
}

// provisionSQL intentionally does not rewrite an existing eligibility row.
// In particular, it cannot revive a retired key. The live FK on the binding
// or alias target, not a preliminary existence check, decides the race.
func provisionSQL(identitySQL string) string {
	return `INSERT INTO musicbrainz_binding_eligibility(provider_id,entity_kind,provider_key)
		SELECT DISTINCT i.provider_id,i.entity_kind,i.provider_key FROM (` + identitySQL + `) i
		WHERE i.provider_key IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM musicbrainz_binding_eligibility e
			WHERE (e.provider_id,e.entity_kind,e.provider_key)=(i.provider_id,i.entity_kind,i.provider_key)
		)
		ON CONFLICT (provider_id,entity_kind,provider_key) DO NOTHING`
}

// InsertProvisionedSQL is used with ProvisionEntity when the caller nests
// the binding DML in a larger statement (for example, catalog edge capture).
// candidates returns provider ID, entity ID, local ID, method and decision origin.
// Both candidates and the optional ON CONFLICT suffix must be trusted SQL.
func InsertProvisionedSQL(kind, candidates, suffix string) string {
	return insertBindingSQL(kind, candidates, suffix, false)
}

func insertBindingSQL(kind, candidates, suffix string, provision bool) string {
	b := table(kind)
	return insertSQL(b, `WITH binding_input(provider_id,entity_id,local_id,method,decision_origin) AS (`+candidates+`),
		binding_destination AS (
			SELECT i.provider_id::uuid AS provider_id,i.entity_id::uuid AS entity_id,i.local_id::uuid AS local_id,
				i.method::text AS method,i.decision_origin::text AS decision_origin,r.binding_provider_key`+b.releaseDerived+`
			FROM binding_input i LEFT JOIN `+b.registryJoin+` ON (`+b.registryAlias()+`.provider_id,`+b.registryAlias()+`.id)=(i.provider_id::uuid,i.entity_id::uuid)
		)`, suffix, provision)
}

func (b bindingTable) provisionDestinationSQL() string {
	return `, binding_provision AS (` + provisionSQL(`SELECT provider_id,'`+b.eligibilityKind+`'::text AS entity_kind,binding_provider_key AS provider_key FROM binding_destination`) + `)`
}

func insertSQL(b bindingTable, destination, suffix string, provision bool) string {
	if provision {
		destination += b.provisionDestinationSQL()
	}
	return destination + `
		INSERT INTO provider_local_` + b.kind + `(provider_id,provider_` + b.kind + `_id,local_` + b.kind + `_id,method,decision_origin,binding_provider_key` + b.releaseColumn + `)
		SELECT provider_id,entity_id,local_id,method,decision_origin,binding_provider_key` + b.releaseSelect + `
		FROM binding_destination ` + suffix
}

// MoveSQL takes the destination entity ID first. The remaining arguments
// belong to trusted SQL fragments extraSet (including its leading comma, if
// present) and where. It preserves the caller's exact conditional DML.
func MoveSQL(kind, extraSet, where string) string {
	return moveBindingSQL(kind, extraSet, where, true)
}

// MoveProvisionedSQL is used with ProvisionEntity when nesting a move.
func MoveProvisionedSQL(kind, extraSet, where string) string {
	return moveBindingSQL(kind, extraSet, where, false)
}

func moveBindingSQL(kind, extraSet, where string, provision bool) string {
	b := table(kind)
	alias := b.registryAlias()
	bindings := "provider_local_" + kind
	destination := `WITH binding_destination AS (
			SELECT ` + alias + `.id AS entity_id,` + alias + `.provider_id,r.binding_provider_key` + b.releaseDerived + `
			FROM ` + b.registryJoin + ` WHERE ` + alias + `.id=?::uuid
		)`
	if provision {
		destination += b.provisionDestinationSQL()
	}
	return destination + `
		UPDATE ` + bindings + ` SET (provider_` + kind + `_id,binding_provider_key` + b.releaseColumn + `)=(
			SELECT entity_id,binding_provider_key` + b.releaseSelect + `
			FROM binding_destination WHERE provider_id=` + bindings + `.provider_id
		)` + extraSet + ` WHERE ` + where
}
