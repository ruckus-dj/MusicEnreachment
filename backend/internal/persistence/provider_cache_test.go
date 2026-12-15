package persistence

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

type providerRetrySQLState string

func (s providerRetrySQLState) Error() string    { return string(s) }
func (s providerRetrySQLState) SQLState() string { return string(s) }

func TestRetryProviderProjection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fence := ProviderDeliveryFence{Attempt: 1, RiverJobID: 2, ExecutionEpoch: 3}
		response := ProviderSuccessfulResponse{
			Ticket:   ProviderRefreshTicket{CacheKey: "artist-lookup", Generation: 4, FetchOrder: 5},
			Delivery: &fence,
			Payload:  []byte(`{"name":"original"}`),
			Graph:    ProviderGraph{Artists: []ProviderArtist{{Name: "original"}}},
		}
		// Traverse all three accepted rollback causes before succeeding.
		outcomes := []error{errMusicBrainzMergeStale, providerRetrySQLState("40001"), providerRetrySQLState("40P01"), nil}
		calls := 0
		err := retryProviderProjection(t.Context(), response, func(current ProviderSuccessfulResponse) error {
			if current.Ticket != response.Ticket || current.Delivery != response.Delivery ||
				string(current.Payload) != `{"name":"original"}` || current.Graph.Artists[0].Name != "original" {
				t.Fatalf("attempt %d did not use the original response: %+v", calls+1, current)
			}
			current.Graph.Artists[0].Name = "remapped"
			outcome := outcomes[calls]
			calls++
			if outcome != nil {
				return fmt.Errorf("save projection: %w", outcome)
			}
			return nil
		})
		if err != nil || calls != len(outcomes) {
			t.Fatalf("attempts=%d, error=%v; want %d attempts and success", calls, err, len(outcomes))
		}
	})
}

func TestRetryProviderDBRollbackExhaustion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		last := time.Now()
		var lastErr error
		err := retryProviderDBRollback(t.Context(), func() error {
			now := time.Now()
			if calls > 0 {
				if pause := now.Sub(last); pause <= 0 || pause > 80*time.Millisecond {
					t.Errorf("pause before attempt %d = %v, want (0, 80ms]", calls+1, pause)
				}
			}
			last = now
			calls++
			lastErr = fmt.Errorf("rollback %d: %w", calls, providerRetrySQLState("40001"))
			return lastErr
		})
		if calls != 7 || err != lastErr {
			t.Fatalf("attempts=%d, error=%v; want 7 attempts and final rollback %v", calls, err, lastErr)
		}
	})
}

func TestRetryProviderDBRollbackDoesNotReplayOtherErrors(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"uncertain commit", fmt.Errorf("commit projection: %w", io.ErrUnexpectedEOF)},
		{"stale reservation", errProviderReservationSettled},
		{"other SQL state", providerRetrySQLState("55P03")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			err := retryProviderDBRollback(t.Context(), func() error {
				calls++
				return tt.err
			})
			if calls != 1 || err != tt.err {
				t.Fatalf("attempts=%d, error=%v; want one attempt and %v", calls, err, tt.err)
			}
		})
	}
}

func TestRetryProviderDBRollbackCanceledDuringPause(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Expire before even the minimum first backoff can finish.
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		calls := 0
		start := time.Now()
		err := retryProviderDBRollback(ctx, func() error {
			calls++
			return errMusicBrainzMergeStale
		})
		if calls != 1 || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Millisecond {
			t.Fatalf("attempts=%d, error=%v, elapsed=%v; want one attempt and prompt cancellation", calls, err, time.Since(start))
		}
	})
}
