package persistence

import "testing"

func TestLocalEditionCatalogProgress(t *testing.T) {
	local := CatalogPolicy{Code: "local", Priority: 5, Enabled: true}
	mb := CatalogPolicy{Code: "musicbrainz", Priority: 10, Enabled: true}
	for _, tc := range []struct {
		name, publication, previous string
		changed, active, mbFirst    bool
		code                        string
		pending, snooze             bool
	}{
		{"MB arrives during Local review", "unique", "infeasible", true, false, false, "", true, true},
		{"negative review resumes MB", "unique", "infeasible", false, false, false, "musicbrainz", false, false},
		{"Local wins before MB", "", "unique", false, false, false, "local", false, false},
		{"Local wins after MB", "unique", "unique", false, false, false, "local", false, false},
		{"priority changed", "unique", "infeasible", true, false, true, "musicbrainz", false, false},
		{"no previous evidence", "unique", "", true, false, true, "musicbrainz", false, false},
		{"MB still running", "", "unique", false, false, true, "", true, false},
		{"MB miss releases Local", "infeasible", "unique", false, false, true, "local", false, false},
		{"active calculation invalidated", "unique", "unique", true, true, false, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policies := []CatalogPolicy{local, mb}
			if tc.mbFirst {
				policies[1].Priority = 1
			}
			var choice catalogSelection
			choice.selectCatalog(policies, currentMatchingPublication{outcome: tc.publication}, CatalogOutcome{Outcome: tc.previous}, tc.changed, tc.active)
			if choice.code != tc.code || choice.pending != tc.pending || choice.waitingLocal != tc.snooze {
				t.Fatalf("unexpected selection: %+v", choice)
			}
		})
	}
}
