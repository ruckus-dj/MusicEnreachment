package service

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
)

func TestProviderFetchGateSeparatesCacheKeys(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var gate providerFetchGate
		source := uuid.New()
		key := providerFetchKey{source, "a"}
		first, err := gate.acquire(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waited := make(chan error, 1)
		go func() {
			release, err := gate.acquire(ctx, key)
			if err == nil {
				release()
			}
			waited <- err
		}()
		synctest.Wait()
		select {
		case err := <-waited:
			t.Errorf("second fetch of the same key did not wait: %v", err)
		default:
			cancel()
			if err := <-waited; !errors.Is(err, context.Canceled) {
				t.Errorf("canceled fetch = %v; want context.Canceled", err)
			}
		}
		other, err := gate.acquire(t.Context(), providerFetchKey{source, "b"})
		if err != nil {
			t.Fatal(err)
		}
		other()
		first()
		release, err := gate.acquire(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		release()
		if len(gate.entries) != 0 {
			t.Fatal("inactive cache keys retained")
		}
	})
}
