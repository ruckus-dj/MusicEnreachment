package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestManualCanonicalReceiptMatchesSelectedRelease(t *testing.T) {
	source, release := uuid.New(), uuid.New()
	deps := &persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
		Scope: persistence.MatchingCanonicalScope{
			ProviderSourceID: source, ConfigurationIdentity: "config",
		},
		Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: release.String(), ContentRevision: 7}},
		Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	run := persistence.ManualMatchingRunSnapshot{
		SelectedReleaseMBID: release, AcceptedProviderSourceID: source,
		AcceptedConfigurationID: "config", CanonicalDependencies: deps,
	}
	currentDeps := *deps
	currentDeps.Entities = append([]persistence.MatchingCanonicalEntityRef(nil), deps.Entities...)
	current := persistence.ProviderMatchingSnapshot{
		Source:                persistence.ProviderSource{ID: source, ConfigurationIdentity: "config"},
		CanonicalDependencies: &currentDeps,
	}
	if !manualCanonicalReceiptMatches(run, current) {
		t.Fatal("unchanged canonical release should match")
	}
	currentDeps.Entities[0].ContentRevision++
	if manualCanonicalReceiptMatches(run, current) {
		t.Fatal("changed selected release should be stale")
	}
	currentDeps.Entities[0].ContentRevision--
	run.SelectedReleaseMBID = uuid.New()
	if manualCanonicalReceiptMatches(run, current) {
		t.Fatal("different selected release should not match")
	}
	run.SelectedReleaseMBID = release
	run.CanonicalDependencies = nil
	if manualCanonicalReceiptMatches(run, current) {
		t.Fatal("legacy receipt should not be recertified")
	}
}
