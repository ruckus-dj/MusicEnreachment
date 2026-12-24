package persistence

import (
	"errors"
	"testing"

	"github.com/uptrace/bun"
)

func TestMatchingControlDistinguishesUnknownInventoryFromInvalidKind(t *testing.T) {
	e := controlEvaluation{ResultKind: MatchingProviderFencedResultKind}
	if kind, err := e.classify(t.Context(), bun.Tx{}); err != nil || kind != "unknown" {
		t.Fatalf("provider-fenced inventory = %q, %v", kind, err)
	}
	e.ResultKind = "invalid"
	if _, err := e.classify(t.Context(), bun.Tx{}); !errors.Is(err, errInvalidMatchingResultKind) {
		t.Fatalf("invalid result kind returned %v", err)
	}
}
