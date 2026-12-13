package deliverydiagnostic

import (
	"errors"
	"testing"
)

func TestDurationAnnotationsKeepOneMeasuredPair(t *testing.T) {
	t.Parallel()

	ms := 0
	inner := WithFacts(errors.New("body read failed"), Facts{
		DurationMS: &ms, DurationBasis: DurationBasisResponseBody,
	})
	ms = 10
	result := FactsOf(WithFacts(inner, Facts{
		DurationMS: &ms, DurationBasis: DurationBasisHTTPExchange,
	}))
	if result.DurationMS == nil || *result.DurationMS != 0 || result.DurationBasis != DurationBasisResponseBody {
		t.Fatalf("inner observation was changed or split: %+v", result)
	}

	incomplete := WithFacts(errors.New("missing basis"), Facts{DurationMS: &ms})
	result = FactsOf(WithFacts(incomplete, Facts{DurationBasis: DurationBasisHTTPExchange}))
	if result.DurationMS != nil || result.DurationBasis != "" {
		t.Fatalf("unrelated partial annotations became a measurement: %+v", result)
	}

	result = FactsOf(WithFacts(incomplete, Facts{
		DurationMS: &ms, DurationBasis: DurationBasisHTTPExchange,
	}))
	if result.DurationMS == nil || *result.DurationMS != 10 || result.DurationBasis != DurationBasisHTTPExchange {
		t.Fatalf("valid outer measurement did not fill absent inner measurement: %+v", result)
	}
}
