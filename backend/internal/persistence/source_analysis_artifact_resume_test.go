package persistence

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestResumeSourceAnalysisArtifactCleanupTxEmptyAndMissingClient(t *testing.T) {
	if err := ResumeSourceAnalysisArtifactCleanupTx(context.Background(), bun.Tx{}, nil, nil); err != nil {
		t.Fatalf("empty work set: %v", err)
	}
	if err := ResumeSourceAnalysisArtifactCleanupTx(context.Background(), bun.Tx{}, []uuid.UUID{uuid.New()}, nil); err == nil {
		t.Fatal("expected missing client error")
	}
}

func TestSourceAnalysisArtifactCleanupArgsContract(t *testing.T) {
	id := uuid.New()
	args := sourceAnalysisArtifactCleanupArgs{OperationID: id}
	if args.Kind() != SourceAnalysisArtifactCleanupJobKind {
		t.Fatalf("unexpected job kind %q", args.Kind())
	}
	if err := validateCleanupJobArgs(args, id); err != nil {
		t.Fatalf("cleanup arguments rejected: %v", err)
	}
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"operation_id":"`+id.String()+`"}` {
		t.Fatalf("unexpected job arguments %s", data)
	}
}
