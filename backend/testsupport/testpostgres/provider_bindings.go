//go:build integration

package testpostgres

import (
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
)

// ManualBindingSQL inserts one or more manual fixture bindings. Each row
// takes provider ID, provider entity ID, and local ID as arguments.
func ManualBindingSQL(kind string, count int) string {
	rows := strings.Repeat("(?,?,?,'manual',NULL),", count)
	return BindingSQL(kind, "VALUES "+strings.TrimSuffix(rows, ","))
}

// BindingSQL inserts fixture bindings from trusted SQL. The columns are
// provider ID, provider entity ID, local ID, method and decision origin.
func BindingSQL(kind, candidates string) string {
	return bindingidentity.InsertSQL(kind, candidates, "")
}

// ResolvedBindingSQL inserts bindings to registry rows created in the same statement.
func ResolvedBindingSQL(kind, destination string) string {
	return bindingidentity.InsertResolvedSQL(kind, destination)
}

// MoveBindingSQL changes a fixture's binding using the same canonical
// eligibility checks as an application move.
func MoveBindingSQL(kind, extraSet, where string) string {
	return bindingidentity.MoveSQL(kind, extraSet, where)
}

// AliasSQL inserts a fixture edge and retires its source atomically.
func AliasSQL(insert string) string {
	return bindingidentity.InsertAliasSQL(insert)
}

// DeleteAliasSQL models removal of an edge by a competing writer in tests.
// The application has no single-alias deletion path.
func DeleteAliasSQL(predicate string) string {
	return `WITH deleted AS (
			DELETE FROM musicbrainz_accepted_alias WHERE ` + predicate + `
			RETURNING provider_id,entity_kind,old_provider_key
		)
		UPDATE musicbrainz_binding_eligibility e SET bindable=true FROM deleted d
		WHERE (e.provider_id,e.entity_kind,e.provider_key)=(d.provider_id,d.entity_kind,d.old_provider_key)`
}

// RekeyProviderSQL supports fixtures that simulate provider registry identity
// changes. Provision the new key before the registry FK cascades into bindings.
func RekeyProviderSQL(kind, predicate string) string {
	switch kind {
	case "artist", "recording", "release":
	default:
		panic("unsupported provider fixture kind: " + kind)
	}
	return `WITH replacement AS (SELECT ?::text AS provider_key),
		registry_target AS (SELECT id,provider_id, (SELECT provider_key FROM replacement) AS provider_key
			FROM provider_` + kind + ` WHERE ` + predicate + `),
		provision AS (
			INSERT INTO musicbrainz_binding_eligibility(provider_id,entity_kind,provider_key)
			SELECT DISTINCT provider_id,'` + kind + `',lower(provider_key) FROM registry_target
			ON CONFLICT (provider_id,entity_kind,provider_key) DO NOTHING
		)
		UPDATE provider_` + kind + ` SET provider_key=r.provider_key
		FROM registry_target r WHERE provider_` + kind + `.id=r.id`
}
