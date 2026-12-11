package service

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
)

func TestAcoustIDCommandDoesNotAcceptDerivedInputs(t *testing.T) {
	workID := uuid.New()
	command := fmt.Sprintf(`{"schema_version":1,"work_id":%q}`, workID.String())
	intent, err := decodeAcoustIDLookupIntent([]byte(command))
	if err != nil || intent.WorkID != workID {
		t.Fatalf("read AcoustID command: %v, %v", intent, err)
	}
	withFingerprint := fmt.Sprintf(`{"schema_version":1,"work_id":%q,"winner_fingerprint":"stale"}`, workID.String())
	if _, err := decodeAcoustIDLookupIntent([]byte(withFingerprint)); err == nil {
		t.Fatal("AcoustID command accepted an obsolete snapshot of its inputs")
	}
}
