package tools

import (
	"context"
	"os"
	"testing"
)

func TestPublicationStagingLeaseContextRoundTrips(t *testing.T) {
	if lease := PublicationStagingLeaseFromContext(context.Background()); lease != nil {
		t.Fatalf("empty context lease = %v, want nil", lease)
	}
	file, err := os.CreateTemp(t.TempDir(), "lease")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	ctx := WithPublicationStagingLease(context.Background(), file)
	if lease := PublicationStagingLeaseFromContext(ctx); lease != file {
		t.Fatalf("context lease = %v, want %v", lease, file)
	}
}
