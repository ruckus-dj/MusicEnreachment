package deliverydiagnostic

import "testing"

func TestKnownReasonsReturnsIndependentCopy(t *testing.T) {
	t.Parallel()

	codes := KnownReasons()
	first := codes[0]
	codes[0] = "not_canonical"

	if !KnownReason(first) || KnownReason(codes[0]) || KnownReasons()[0] != first {
		t.Fatal("mutating a returned list changed the canonical reasons")
	}
}
