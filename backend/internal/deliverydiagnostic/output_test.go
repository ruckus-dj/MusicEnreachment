package deliverydiagnostic

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDecodeOutputValidatesDurationAsAnOptionalPair(t *testing.T) {
	t.Parallel()

	attemptedAt := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	const fields = `{"delivery_attempted_at":"2026-12-13T00:00:00Z","delivery_attempt":2,"delivery_reason":"http_deadline"`
	for _, tt := range []struct {
		name, extra string
		wantBasis   DurationBasis
		wantMS      int
	}{
		{name: "legacy"},
		{name: "zero", extra: `,"delivery_duration_ms":0,"delivery_duration_basis":"http_exchange"`, wantBasis: DurationBasisHTTPExchange},
		{name: "maximum", extra: `,"delivery_duration_ms":86400000,"delivery_duration_basis":"response_body"`, wantBasis: DurationBasisResponseBody, wantMS: DurationMSMax},
		{name: "negative", extra: `,"delivery_duration_ms":-1,"delivery_duration_basis":"http_exchange"`},
		{name: "fractional", extra: `,"delivery_duration_ms":0.1,"delivery_duration_basis":"http_exchange"`},
		{name: "fractional representation", extra: `,"delivery_duration_ms":0.0,"delivery_duration_basis":"http_exchange"`},
		{name: "out of bounds", extra: `,"delivery_duration_ms":86400001,"delivery_duration_basis":"http_exchange"`},
		{name: "overflow", extra: `,"delivery_duration_ms":9999999999999999999999,"delivery_duration_basis":"http_exchange"`},
		{name: "numeric string", extra: `,"delivery_duration_ms":"1","delivery_duration_basis":"http_exchange"`},
		{name: "null", extra: `,"delivery_duration_ms":null,"delivery_duration_basis":"http_exchange"`},
		{name: "no duration", extra: `,"delivery_duration_basis":"http_exchange"`},
		{name: "no basis", extra: `,"delivery_duration_ms":1`},
		{name: "unknown basis", extra: `,"delivery_duration_ms":1,"delivery_duration_basis":"configured_timeout"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := json.RawMessage(fields + tt.extra + `}`)
			output, ok := DecodeOutput(raw, attemptedAt, 2)
			if !ok || output.Reason != "http_deadline" {
				t.Fatalf("duration validation discarded independent reason: %+v, %v", output, ok)
			}
			if tt.wantBasis == "" {
				if output.DurationMS != nil || output.DurationBasis != "" {
					t.Fatalf("unexpected duration pair: %+v", output.Facts)
				}
			} else if output.DurationMS == nil || *output.DurationMS != tt.wantMS || output.DurationBasis != tt.wantBasis {
				t.Fatalf("lost measured duration: %+v", output.Facts)
			}
			if _, ok := DecodeOutput(raw, attemptedAt.Add(time.Second), 2); ok {
				t.Fatal("accepted evidence from the same attempt number but a different execution start")
			}
		})
	}
}
