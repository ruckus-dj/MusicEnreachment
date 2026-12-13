package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationWorkspaceSweepFixture struct {
	listed           map[persistence.PublicationWorkspaceKind][]uuid.UUID
	visited          []uuid.UUID
	blocked          error
	cancelOnOrdinary context.CancelFunc
}

func (fixture *publicationWorkspaceSweepFixture) ListPublicationWorkspaceCleanupPage(
	_ context.Context, kind persistence.PublicationWorkspaceKind, after uuid.UUID, limit int,
) ([]persistence.PublicationWorkspace, error) {
	fixture.listed[kind] = append(fixture.listed[kind], after)
	count := publicationWorkspaceCleanupPageSize + 1
	if kind == persistence.PublicationWorkspacePrepared {
		count = 1
	}
	var rows []persistence.PublicationWorkspace
	for i := int(after[15]) + 1; i <= count && len(rows) < limit; i++ {
		id := uuid.UUID{15: byte(i)}
		if kind == persistence.PublicationWorkspacePrepared {
			id[0] = 1
		}
		rows = append(rows, persistence.PublicationWorkspace{ID: id})
	}
	return rows, nil
}

func (fixture *publicationWorkspaceSweepFixture) WithPublicationWorkspaceCleanup(
	_ context.Context, workspace persistence.PublicationWorkspace,
	_ func(context.Context, persistence.PublicationWorkspaceCleanupRow, persistence.PublicationWorkspaceCleanupJournal) error,
) (bool, error) {
	fixture.visited = append(fixture.visited, workspace.ID)
	if workspace.ID[0] == 0 && fixture.cancelOnOrdinary != nil {
		fixture.cancelOnOrdinary()
		return false, context.Canceled
	}
	if workspace.ID[0] == 0 && int(workspace.ID[15]) <= publicationWorkspaceCleanupPageSize {
		return false, fixture.blocked
	}
	return true, nil
}

func TestPublicationWorkspaceSweeperAdvancesPastABlockedPage(t *testing.T) {
	fixture := &publicationWorkspaceSweepFixture{
		listed: make(map[persistence.PublicationWorkspaceKind][]uuid.UUID), blocked: errors.New("blocked workspace"),
	}
	sweeper := &PublicationWorkspaceSweeper{repository: fixture}
	if err := sweeper.Sweep(t.Context()); !errors.Is(err, fixture.blocked) {
		t.Fatalf("first pass = %v, want blocked workspace errors", err)
	}
	if len(fixture.visited) != publicationWorkspaceCleanupPageSize+1 ||
		fixture.visited[publicationWorkspaceCleanupPageSize] != (uuid.UUID{0: 1, 15: 1}) {
		t.Fatalf("first pass did not reach independent prepared work: %v", fixture.visited)
	}
	if err := sweeper.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := uuid.UUID{15: publicationWorkspaceCleanupPageSize + 1}
	if fixture.visited[publicationWorkspaceCleanupPageSize+2] != next {
		t.Fatalf("second pass did not reach the workspace beyond the blocked page: %v", fixture.visited)
	}
	ordinary := fixture.listed[persistence.PublicationWorkspaceOrdinary]
	prepared := fixture.listed[persistence.PublicationWorkspacePrepared]
	if ordinary[0] != uuid.Nil || ordinary[1] != (uuid.UUID{15: publicationWorkspaceCleanupPageSize}) ||
		prepared[0] != uuid.Nil || prepared[1] != uuid.Nil {
		t.Fatalf("page cursors ordinary=%v prepared=%v", ordinary, prepared)
	}
}

func TestPublicationWorkspaceSweeperAlternatesWhenFirstKindUsesThePass(t *testing.T) {
	fixture := &publicationWorkspaceSweepFixture{listed: make(map[persistence.PublicationWorkspaceKind][]uuid.UUID)}
	sweeper := &PublicationWorkspaceSweeper{repository: fixture}
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		fixture.cancelOnOrdinary = cancel
		err := sweeper.Sweep(ctx)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted sweep = %v", err)
		}
	}
	if len(fixture.visited) != 3 || fixture.visited[1][0] != 1 {
		t.Fatalf("interrupted ordinary pass starved prepared work: %v", fixture.visited)
	}
}
