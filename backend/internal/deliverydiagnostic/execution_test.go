package deliverydiagnostic

import (
	"testing"
	"time"
)

func TestExecutionStampReference(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 12, 12, 34, 56, 123456000, time.UTC)
	stamp := ExecutionStamp{JobID: 73, Attempt: 2, AttemptedAt: start}
	ref := stamp.Reference()
	if ref != "d1_f95cd401c07f3ee5bcfca612cca07a4a" {
		t.Fatalf("unexpected stable reference: %q", ref)
	}
	same := stamp
	same.AttemptedAt = start.In(time.FixedZone("other", 3600))
	if got := same.Reference(); got != ref {
		t.Fatalf("reference depends on timezone: %q != %q", got, ref)
	}
	for _, other := range []ExecutionStamp{
		{JobID: 74, Attempt: 2, AttemptedAt: start},
		{JobID: 73, Attempt: 3, AttemptedAt: start},
		{JobID: 73, Attempt: 2, AttemptedAt: start.Add(time.Nanosecond)},
	} {
		if got := other.Reference(); got == "" || got == ref {
			t.Errorf("reference doesn't distinguish %+v: %q", other, got)
		}
	}
	for _, invalid := range []ExecutionStamp{
		{JobID: 0, Attempt: 2, AttemptedAt: start},
		{JobID: 73, Attempt: 0, AttemptedAt: start},
		{JobID: 73, Attempt: 2},
	} {
		if got := invalid.Reference(); got != "" {
			t.Errorf("invalid stamp %+v has reference: %q", invalid, got)
		}
	}
}
