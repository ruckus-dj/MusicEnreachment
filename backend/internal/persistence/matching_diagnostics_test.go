package persistence

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingProjectionDiagnosticsSeparateObservationOrderFromSemanticDrift(t *testing.T) {
	before := ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{{Name: "do not log this title", FetchOrder: 101}}}
	after := ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{{Name: before.Releases[0].Name, FetchOrder: 102}}}
	if acceptedProjectionRevision(before.Releases, nil, nil) == acceptedProjectionRevision(after.Releases, nil, nil) {
		t.Fatal("fixture did not change the raw revision")
	}
	attrs := matchingProjectionDiagnostics(&before, after)
	if len(attrs) != 2 || !attrs[0].Value.Bool() {
		t.Fatalf("observation order was treated as a content change: %v", attrs)
	}
	fields, ok := attrs[1].Value.Group()[0].Value.Any().([]matchingFieldDiff)
	if !ok || len(fields) != 1 || fields[0].Path != "$.Releases[0].FetchOrder" ||
		fields[0].ExpectedOrder != json.Number("101") || fields[0].ObservedOrder != json.Number("102") {
		t.Fatalf("wrong field delta: %+v", fields)
	}
	after.Releases[0].Name = "another private title"
	attrs = matchingProjectionDiagnostics(&before, after)
	if attrs[0].Value.Bool() || strings.Contains(attrs[1].String(), before.Releases[0].Name) ||
		strings.Contains(attrs[1].String(), after.Releases[0].Name) {
		t.Fatalf("content drift suppressed or private data logged: %v", attrs)
	}
	err := matchConflict("provider_projection_revision", append(attrs, slog.String("expected_revision", "r1"))...)
	if !errors.Is(err, ErrIncomingMatchConflict) || err.Error() != ErrIncomingMatchConflict.Error() {
		t.Fatalf("diagnostic error changed public behavior: %v", err)
	}
}
