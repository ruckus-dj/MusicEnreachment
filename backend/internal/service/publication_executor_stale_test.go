package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type staleResultPreparationCommand struct {
	calls int
}

type blockedPublicationProbe struct {
	staleResultPreparationCommand
	entered chan struct{}
	resume  chan struct{}
}

func (runner *blockedPublicationProbe) RunFile(ctx context.Context, request tools.FileCommandRequest) (PublicationCommandResult, error) {
	select {
	case runner.entered <- struct{}{}:
	case <-runner.resume:
	case <-ctx.Done():
		return PublicationCommandResult{QuiescenceEstablished: true}, ctx.Err()
	}
	select {
	case <-runner.resume:
	case <-ctx.Done():
		return PublicationCommandResult{QuiescenceEstablished: true}, ctx.Err()
	}
	return runner.staleResultPreparationCommand.RunFile(ctx, request)
}

func TestOrdinaryPublicationWriterLocksDoNotCoverPreparation(t *testing.T) {
	commands := &blockedPublicationProbe{entered: make(chan struct{}), resume: make(chan struct{})}
	fixture := newQuiescenceExecutorFixture(t, commands)
	attempt, err := fixture.repository.ReadPublicationAttempt(t.Context(), fixture.operationID)
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := publicationTarget(attempt.NamespaceManifest)
	if err != nil {
		t.Fatal(err)
	}
	// Hold both final keys during the command. Preparation must reach the
	// probe anyway, but durable admission must wait for these keys.
	release, err := fixture.executor.coordinator.Acquire(t.Context(), publicationWriterResources(attempt.Epoch, attempt.PositionID, target.CanonicalKey))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	admission := make(chan struct{})
	fixture.repository.obsoleteOutput = func(context.Context, persistence.PublicationDeliveryGuard, string) (*persistence.PublicationObsoleteOutputCandidate, error) {
		return nil, nil
	}
	fixture.repository.resultCurrent = func(context.Context, persistence.PublicationDeliveryGuard) (bool, error) {
		close(admission)
		return false, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	var result error
	go func() {
		defer close(done)
		result = fixture.executor.ExecutePublicationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-commands.entered:
	case <-done:
		t.Fatalf("delivery returned before preparation probe: %v", result)
	case <-ctx.Done():
		t.Fatal("preparation waited for final writer keys")
	}
	resetCtx, stopReset := context.WithTimeout(ctx, 30*time.Millisecond)
	resetUnlock, err := fixture.executor.coordinator.Acquire(resetCtx, []publication.ResourceLock{{Key: OutputResetResource, Mode: publication.Exclusive}})
	stopReset()
	if err == nil {
		resetUnlock()
		t.Fatal("output reset entered while ordinary preparation was running")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	close(commands.resume)
	select {
	case <-admission:
		t.Fatal("admission ran without the final writer keys")
	case <-done:
		t.Fatalf("delivery returned before acquiring final writer keys: %v", result)
	case <-time.After(30 * time.Millisecond):
	}
	release()
	<-done
	if !errors.Is(result, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("admission refusal = %v", result)
	}
	select {
	case <-admission:
	default:
		t.Fatal("durable admission did not run")
	}
	if fixture.repository.pendingOrdinary != nil || fixture.repository.committedResult != nil {
		t.Fatal("admission refusal incorrectly issued a permit or committed a result")
	}
}

func (runner *staleResultPreparationCommand) Run(_ context.Context, name string, _ ...string) (PublicationCommandResult, error) {
	runner.calls++
	executable := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	if executable != "ffmpeg" && executable != "ffprobe" {
		return PublicationCommandResult{}, fmt.Errorf("unexpected publication executable %q", executable)
	}
	return PublicationCommandResult{
		Output:                []byte(executable + " version 7.0"),
		QuiescenceEstablished: true,
	}, nil
}

func (runner *staleResultPreparationCommand) RunFile(_ context.Context, request tools.FileCommandRequest) (PublicationCommandResult, error) {
	if strings.TrimSuffix(filepath.Base(request.Executable), ".exe") != "ffprobe" || request.Input == nil {
		return PublicationCommandResult{}, fmt.Errorf("unexpected publication file command %+v", request)
	}
	return PublicationCommandResult{
		Output:                []byte(`{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","channels":2}]}`),
		QuiescenceEstablished: true,
	}, nil
}

// The persistence callback is deliberately a denial rather than a simulated
// SQL implementation. This exercises the real executor's late-result guard:
// native preparation runs, but an obsolete result must not be committed.
func TestPublicationExecutorRejectsStaleResultAfterPreparation(t *testing.T) {
	commands := &staleResultPreparationCommand{}
	fixture := newQuiescenceExecutorFixture(t, commands)
	fixture.repository.obsoleteOutput = func(context.Context, persistence.PublicationDeliveryGuard, string) (*persistence.PublicationObsoleteOutputCandidate, error) {
		return nil, nil
	}
	resultCurrentCalls := 0
	fixture.repository.resultCurrent = func(_ context.Context, _ persistence.PublicationDeliveryGuard) (bool, error) {
		resultCurrentCalls++
		return false, nil
	}
	fixture.repository.commit = func(context.Context, persistence.PublicationDeliveryGuard, persistence.PublicationResult) (bool, error) {
		t.Fatal("stale publication result was committed")
		return false, nil
	}

	err := fixture.executor.ExecutePublicationDelivery(context.Background(), fixture.operationID, fixture.riverJobID, 1)
	if err == nil {
		t.Fatal("stale publication delivery unexpectedly succeeded")
	}
	if !errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
		t.Fatalf("stale publication delivery failed before its late currentness check: %v", err)
	}
	if resultCurrentCalls != 1 {
		t.Fatalf("result-current checks = %d, want exactly one", resultCurrentCalls)
	}
	if fixture.repository.committedResult != nil {
		t.Fatalf("stale publication produced a committed result: %+v", fixture.repository.committedResult)
	}
	if commands.calls != 0 {
		t.Fatalf("ready tools ran %d version checks before the result guard", commands.calls)
	}
	if len(fixture.repository.guards) == 0 || fixture.repository.guards[len(fixture.repository.guards)-1].OperationID != fixture.operationID {
		t.Fatalf("delivery guard was not propagated through result checking: %+v", fixture.repository.guards)
	}
}
