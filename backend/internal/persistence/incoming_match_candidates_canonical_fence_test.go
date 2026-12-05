package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestCanonicalProviderFenceVersion(t *testing.T) {
	source, release := uuid.New(), uuid.NewString()
	deps := MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope:         MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "config"},
		Entities:      []MatchingCanonicalEntityRef{{Kind: "release", MBID: release, ContentRevision: 1}},
		Discographies: []MatchingCanonicalDiscographyRef{},
	}
	evaluation := IncomingMatchEvaluation{
		Provider: IncomingMatchProviderFence{ProviderSourceID: source, ConfigurationIdentity: "config", ReleaseKeys: []string{release}},
		Groups:   []IncomingMatchGroupEvaluation{{CanonicalDependencies: &deps}},
	}
	if versioned, err := canonicalProviderFenceVersion(evaluation); err != nil || !versioned {
		t.Fatalf("valid scope: versioned=%v err=%v", versioned, err)
	}
	evaluation.Groups = append(evaluation.Groups, IncomingMatchGroupEvaluation{})
	if _, err := canonicalProviderFenceVersion(evaluation); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("mixed versions: %v", err)
	}
	evaluation.Groups = evaluation.Groups[:1]
	evaluation.Provider.ReleaseKeys = append(evaluation.Provider.ReleaseKeys, uuid.NewString())
	if _, err := canonicalProviderFenceVersion(evaluation); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("uncovered release: %v", err)
	}
	evaluation.Provider.ReleaseKeys = evaluation.Provider.ReleaseKeys[:1]
	evaluation.Provider.ConfigurationIdentity = "other"
	if _, err := canonicalProviderFenceVersion(evaluation); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("wrong scope: %v", err)
	}
}
