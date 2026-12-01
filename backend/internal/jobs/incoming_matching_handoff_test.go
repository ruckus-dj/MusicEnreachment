package jobs

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
)

func TestIncomingMatchingDispatchRetriesWithoutAnotherWake(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wake := make(chan struct{}, 1)
		signalIncomingMatching(wake)
		done := make(chan struct{})
		calls := 0
		go runIncomingMatchingDispatch(ctx, wake, func(context.Context) error {
			calls++
			if calls == 1 {
				return errors.New("temporary dispatch failure")
			}
			close(done)
			return nil
		}, slog.Default())
		<-done
	})
}
