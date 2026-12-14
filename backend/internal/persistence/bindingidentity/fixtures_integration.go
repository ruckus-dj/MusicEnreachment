//go:build integration

package bindingidentity

// InsertSQL provisions eligibility and inserts fixture bindings in one statement.
func InsertSQL(kind, candidates, suffix string) string {
	return insertBindingSQL(kind, candidates, suffix, true)
}

// InsertResolvedSQL uses the key returned by a fixture's registry write
// in the binding_destination CTE, before the row is visible to a table scan.
func InsertResolvedSQL(kind, destination string) string {
	return insertSQL(table(kind), destination, "", true)
}
