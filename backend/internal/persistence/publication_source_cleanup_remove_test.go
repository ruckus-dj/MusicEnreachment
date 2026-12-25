package persistence

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCleanupNoMutationProof(t *testing.T) {
	t.Parallel()
	guard := PublicationSourceCleanupDeliveryGuard{
		OperationID: uuid.New(), ApplicationAttempt: 2, RiverJobID: 3, RiverAttempt: 4,
		ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: "cleanup",
		Epoch: uuid.New(), PositionID: uuid.New(),
	}
	itemID, start := uuid.New(), time.Unix(42, 0)
	want := PublicationSourceCleanupNoMutationProof{guard: guard, itemID: itemID, start: start}
	for _, test := range []struct {
		invoked bool
		native  PublicationSourceCleanupNativeOutcome
		proven  bool
	}{
		{false, "", true},
		{true, PublicationSourceCleanupNativeMissingLeaf, true},
		{true, PublicationSourceCleanupNativeNotRemoved, true},
		{true, PublicationSourceCleanupNativeUnresolved, false},
		{true, PublicationSourceCleanupNativeRemoved, false},
		{true, "", false},
	} {
		got := cleanupNoMutationProof(guard, itemID, start, test.invoked, test.native)
		if (got != nil) != test.proven || got != nil && *got != want {
			t.Errorf("invoked=%t native=%q: proof=%+v, want exact proof=%t", test.invoked, test.native, got, test.proven)
		}
	}
}
