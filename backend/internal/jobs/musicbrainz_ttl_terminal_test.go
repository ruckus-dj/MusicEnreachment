package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

type ttlTerminalResult struct {
	ids []uuid.UUID
	err error
}

func (result ttlTerminalResult) RecoverTerminalMusicBrainzTTL(context.Context, *int64) ([]uuid.UUID, error) {
	return result.ids, result.err
}

type ttlTerminalNotifications struct{ ids []uuid.UUID }

func (notifications *ttlTerminalNotifications) Notify(id uuid.UUID) {
	notifications.ids = append(notifications.ids, id)
}

func TestRecoverTerminalMusicBrainzTTLNotifiesPartialCommits(t *testing.T) {
	id := uuid.New()
	recoveryErr := errors.New("later transaction failed")
	notifications := new(ttlTerminalNotifications)
	err := RecoverTerminalMusicBrainzTTL(context.Background(), ttlTerminalResult{ids: []uuid.UUID{id}, err: recoveryErr}, notifications, nil)
	if !errors.Is(err, recoveryErr) || len(notifications.ids) != 1 || notifications.ids[0] != id {
		t.Fatalf("error %v, notifications %v", err, notifications.ids)
	}
}
