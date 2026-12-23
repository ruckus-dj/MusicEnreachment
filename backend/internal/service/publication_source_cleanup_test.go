package service

import (
	"context"
	"errors"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic/testerrno"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationSourceCleanupFake struct {
	input          persistence.PublicationSourceCleanupDeliveryInput
	claim          persistence.PublicationDeliveryClaimOutcome
	start          bool
	startErr       error
	cancel         bool
	cancelErr      error
	retire         bool
	retireErr      error
	removeResult   persistence.PublicationSourceCleanupRemovalOutcome
	removeErr      error
	skipNative     bool
	settle         bool
	settleErr      error
	failure        persistence.PublicationSourceCleanupFailureOutcome
	proof          *persistence.PublicationSourceCleanupNoMutationProof
	failureProof   *persistence.PublicationSourceCleanupNoMutationProof
	native         persistence.PublicationSourceCleanupNativeOutcome
	failErr        error
	returnErr      error
	returnProof    *persistence.PublicationSourceCleanupNoMutationProof
	removeRequests []persistence.PublicationSourceCleanupRemovalRequest
	trace          []string
	guards         []persistence.PublicationSourceCleanupDeliveryGuard
	itemIDs        []uuid.UUID
	loadedID       uuid.UUID
}

func (fake *publicationSourceCleanupFake) LoadPublicationSourceCleanupDelivery(_ context.Context, id uuid.UUID) (persistence.PublicationSourceCleanupDeliveryInput, error) {
	fake.trace = append(fake.trace, "load")
	fake.loadedID = id
	fake.input.OperationID = id
	return fake.input, nil
}
func (fake *publicationSourceCleanupFake) recordGuard(g persistence.PublicationSourceCleanupDeliveryGuard) {
	fake.guards = append(fake.guards, g)
}
func (fake *publicationSourceCleanupFake) ClaimPublicationSourceCleanupDelivery(_ context.Context, g persistence.PublicationSourceCleanupDeliveryGuard) (persistence.PublicationDeliveryClaimOutcome, error) {
	fake.recordGuard(g)
	fake.trace = append(fake.trace, "claim")
	return fake.claim, nil
}
func (fake *publicationSourceCleanupFake) StartPublicationSourceCleanupExecution(_ context.Context, g persistence.PublicationSourceCleanupDeliveryGuard) (bool, error) {
	fake.recordGuard(g)
	fake.trace = append(fake.trace, "start")
	return fake.start, fake.startErr
}
func (fake *publicationSourceCleanupFake) CancelUnstartedPublicationSourceCleanupDelivery(_ context.Context, g persistence.PublicationSourceCleanupDeliveryGuard, safe string) (bool, error) {
	fake.recordGuard(g)
	fake.trace = append(fake.trace, "cancel:"+safe)
	return fake.cancel, fake.cancelErr
}
func (fake *publicationSourceCleanupFake) FailUnstartedPublicationSourceCleanupDelivery(_ context.Context, g persistence.PublicationSourceCleanupDeliveryGuard, safe string) (bool, error) {
	fake.recordGuard(g)
	fake.trace = append(fake.trace, "retire:"+safe)
	return fake.retire, fake.retireErr
}
func (fake *publicationSourceCleanupFake) RemovePublicationSourceCleanupItem(ctx context.Context, g persistence.PublicationSourceCleanupDeliveryGuard, item uuid.UUID, remove func(context.Context, persistence.PublicationSourceCleanupRemovalRequest) (persistence.PublicationSourceCleanupNativeOutcome, error)) (persistence.PublicationSourceCleanupRemovalOutcome, *persistence.PublicationSourceCleanupNoMutationProof, error) {
	fake.recordGuard(g)
	fake.itemIDs = append(fake.itemIDs, item)
	fake.trace = append(fake.trace, "remove")
	request := persistence.PublicationSourceCleanupRemovalRequest{ConfiguredRootPath: `C:\Music`, RelativePath: `Artist\track.flac`, SizeBytes: 123, MTime: time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)}
	fake.removeRequests = append(fake.removeRequests, request)
	if fake.removeErr != nil || fake.skipNative {
		return fake.removeResult, fake.proof, fake.removeErr
	}
	native, err := remove(ctx, request)
	fake.native = native
	return fake.removeResult, fake.proof, err
}
func (fake *publicationSourceCleanupFake) SettlePublicationSourceCleanup(_ context.Context, g persistence.PublicationSourceCleanupDeliveryGuard) (bool, error) {
	fake.recordGuard(g)
	fake.trace = append(fake.trace, "settle")
	return fake.settle, fake.settleErr
}
func (fake *publicationSourceCleanupFake) FailPublicationSourceCleanupDelivery(_ context.Context, g persistence.PublicationSourceCleanupDeliveryGuard, safe string, proof *persistence.PublicationSourceCleanupNoMutationProof) (persistence.PublicationSourceCleanupFailureOutcome, error) {
	fake.recordGuard(g)
	fake.trace = append(fake.trace, "fail:"+safe)
	fake.failureProof = proof
	return fake.failure, fake.failErr
}
func (fake *publicationSourceCleanupFake) ReturnPublicationSourceCleanupDelivery(ctx context.Context, g persistence.PublicationSourceCleanupDeliveryGuard, proof *persistence.PublicationSourceCleanupNoMutationProof) (bool, error) {
	fake.recordGuard(g)
	fake.trace = append(fake.trace, "return")
	fake.returnProof = proof
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return fake.returnErr == nil, fake.returnErr
}

type publicationSourceCleanupFakeRemover struct {
	paths   []persistence.PublicationSourceCleanupRemovalRequest
	outcome sourcefs.SourceRemovalOutcome
	err     error
}

func (remover *publicationSourceCleanupFakeRemover) RemoveWithOutcome(_ context.Context, root, relative string, size int64, mtime time.Time) (sourcefs.SourceRemovalOutcome, error) {
	remover.paths = append(remover.paths, persistence.PublicationSourceCleanupRemovalRequest{ConfiguredRootPath: root, RelativePath: relative, SizeBytes: size, MTime: mtime})
	if remover.err == nil {
		return sourcefs.SourceRemovalRemoved, nil
	}
	return remover.outcome, remover.err
}

func newPublicationSourceCleanupRunner(t *testing.T, fake *publicationSourceCleanupFake, remover *publicationSourceCleanupFakeRemover) *PublicationSourceCleanupRunner {
	t.Helper()
	runner, err := NewPublicationSourceCleanupRunner(fake, remover, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func validPublicationSourceCleanupFake() *publicationSourceCleanupFake {
	return &publicationSourceCleanupFake{input: persistence.PublicationSourceCleanupDeliveryInput{
		ApplicationAttempt: 2, Epoch: uuid.New(), PositionID: uuid.New(),
		ItemIDs: []uuid.UUID{uuid.New(), uuid.New()}, RemovalEnabled: true,
	}, claim: persistence.PublicationDeliveryAcquired, start: true, failure: persistence.PublicationSourceCleanupFailureBlocked,
		removeResult: persistence.PublicationSourceCleanupRemovalCompleted, settle: true}
}

func TestPublicationSourceCleanupRunnerCompletesExactItemsAndNativeRemoval(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	remover := new(publicationSourceCleanupFakeRemover)
	runner := newPublicationSourceCleanupRunner(t, fake, remover)
	opID := uuid.New()
	outcome, err := runner.ExecutePublicationSourceCleanupDelivery(context.Background(), opID, 91, 4)
	if err != nil || outcome != PublicationSourceCleanupCompleted {
		t.Fatalf("Execute() = %q, %v", outcome, err)
	}
	wantTrace := []string{"load", "claim", "start", "remove", "remove", "settle"}
	if !reflect.DeepEqual(fake.trace, wantTrace) || len(remover.paths) != 2 {
		t.Fatalf("trace/removals = %v / %v", fake.trace, remover.paths)
	}
	for index, request := range fake.removeRequests {
		if !reflect.DeepEqual(request, remover.paths[index]) {
			t.Fatalf("native remover received %v, persistence supplied %v", remover.paths[index], request)
		}
	}
	if fake.loadedID != opID || !reflect.DeepEqual(fake.itemIDs, fake.input.ItemIDs) {
		t.Fatalf("loader/item identities = %s / %v", fake.loadedID, fake.itemIDs)
	}
	guard := fake.guards[0]
	if guard.OperationID != opID || guard.ApplicationAttempt != fake.input.ApplicationAttempt || guard.RiverJobID != 91 || guard.RiverAttempt != 4 || guard.Epoch != fake.input.Epoch || guard.PositionID != fake.input.PositionID || guard.BootUUID != runner.bootUUID || guard.ClaimUUID == uuid.Nil || guard.DeliveryToken == "" {
		t.Fatalf("guard = %+v", guard)
	}
	for _, got := range fake.guards {
		if got != guard {
			t.Fatalf("guards differ: %+v != %+v", got, guard)
		}
	}
}

func TestPublicationSourceCleanupRunnerFreshGuardPerExecution(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	runner := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover))
	for i := 1; i <= 2; i++ {
		if _, err := runner.ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), int64(90+i), i); err != nil {
			t.Fatal(err)
		}
	}
	first, second := fake.guards[0], fake.guards[5]
	if first.BootUUID != second.BootUUID || first.ClaimUUID == second.ClaimUUID || first.DeliveryToken == second.DeliveryToken {
		t.Fatalf("guard identities were not refreshed: %+v / %+v", first, second)
	}
}

func TestPublicationSourceCleanupRunnerFalseTransitionsAndCancelErrors(t *testing.T) {
	t.Run("disabled cancellation false", func(t *testing.T) {
		fake := validPublicationSourceCleanupFake()
		fake.input.RemovalEnabled = false
		outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
		if err != nil || outcome != PublicationSourceCleanupBlocked {
			t.Fatalf("= %q, %v", outcome, err)
		}
	})
	t.Run("disabled cancellation error", func(t *testing.T) {
		fake := validPublicationSourceCleanupFake()
		fake.input.RemovalEnabled = false
		want := errors.New("cancel failed")
		fake.cancelErr = want
		outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
		if outcome != PublicationSourceCleanupBlocked || !errors.Is(err, want) {
			t.Fatalf("= %q, %v", outcome, err)
		}
	})
	t.Run("blocked start cancel false", func(t *testing.T) {
		fake := validPublicationSourceCleanupFake()
		fake.start = false
		outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
		if err != nil || outcome != PublicationSourceCleanupBlocked {
			t.Fatalf("= %q, %v", outcome, err)
		}
	})
	t.Run("blocked start cancel error", func(t *testing.T) {
		fake := validPublicationSourceCleanupFake()
		fake.start = false
		want := errors.New("cancel failed")
		fake.cancelErr = want
		outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
		if outcome != PublicationSourceCleanupBlocked || !errors.Is(err, want) {
			t.Fatalf("= %q, %v", outcome, err)
		}
	})
	t.Run("blocked item stops before settlement", func(t *testing.T) {
		fake := validPublicationSourceCleanupFake()
		fake.removeResult = persistence.PublicationSourceCleanupRemovalBlocked
		fake.skipNative = true
		outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
		if outcome != PublicationSourceCleanupBlocked || err != nil || !reflect.DeepEqual(fake.trace, []string{"load", "claim", "start", "remove", "fail:" + publicationSourceCleanupSafeError, "cancel:Publication source removal is disabled.", "retire:" + publicationSourceCleanupSafeError}) {
			t.Fatalf("= %q, %v, %v", outcome, err, fake.trace)
		}
	})
	t.Run("failure false is not recovery", func(t *testing.T) {
		fake := validPublicationSourceCleanupFake()
		fake.removeResult = persistence.PublicationSourceCleanupRemovalBlocked
		outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
		if outcome != PublicationSourceCleanupBlocked || err != nil {
			t.Fatalf("= %q, %v", outcome, err)
		}
	})
	t.Run("settlement false is not completion", func(t *testing.T) {
		fake := validPublicationSourceCleanupFake()
		fake.settle = false
		outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
		if outcome != PublicationSourceCleanupBlocked || err != nil {
			t.Fatalf("= %q, %v", outcome, err)
		}
	})
	t.Run("settlement error preserves cause", func(t *testing.T) {
		fake := validPublicationSourceCleanupFake()
		want := errors.New("commit failed")
		fake.settleErr = want
		outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
		if outcome != PublicationSourceCleanupBlocked || !errors.Is(err, want) {
			t.Fatalf("= %q, %v", outcome, err)
		}
	})
}

func TestPublicationSourceCleanupRunnerNativeRemovalErrorFailsDelivery(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.removeResult = persistence.PublicationSourceCleanupRemovalBlocked
	fake.failure = persistence.PublicationSourceCleanupFailureRecoveryRequired
	// ENOENT from a deletion attempt is not evidence that the leaf was
	// already missing at the first no-follow observation.
	nativeErr := &os.PathError{Op: "unlink", Path: "/private/source", Err: os.ErrNotExist}
	remover := &publicationSourceCleanupFakeRemover{outcome: sourcefs.SourceRemovalUncertain, err: nativeErr}
	outcome, err := newPublicationSourceCleanupRunner(t, fake, remover).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	if outcome != PublicationSourceCleanupRecoveryRequired || !errors.Is(err, nativeErr) || filedecision.KindOf(err) != filedecision.RecoveryRequired {
		t.Fatalf("Execute() = %q, %v", outcome, err)
	}
	if !reflect.DeepEqual(fake.trace, []string{"load", "claim", "start", "remove", "fail:" + publicationSourceCleanupSafeError}) {
		t.Fatalf("trace = %v", fake.trace)
	}
	if fake.native != persistence.PublicationSourceCleanupNativeUnresolved || fake.failureProof != nil {
		t.Fatalf("uncertain native result = %q, proof present = %t", fake.native, fake.failureProof != nil)
	}
}

func TestPublicationSourceCleanupDecisionsFollowNativeOutcomeNotErrno(t *testing.T) {
	for _, tt := range []struct {
		name       string
		native     sourcefs.SourceRemovalOutcome
		cause      error
		failure    persistence.PublicationSourceCleanupFailureOutcome
		failSettle bool
		want       filedecision.Kind
	}{
		{name: "missing before mutation", native: sourcefs.SourceRemovalMissingLeaf, cause: os.ErrNotExist, failure: persistence.PublicationSourceCleanupFailureKnown, want: filedecision.RefusedBeforeMutation},
		{name: "changed before mutation", native: sourcefs.SourceRemovalNotRemoved, cause: sourcefs.ErrSourceChanged, failure: persistence.PublicationSourceCleanupFailureKnown, want: filedecision.RefusedBeforeMutation},
		{name: "refusal with failed settlement", native: sourcefs.SourceRemovalNotRemoved, cause: sourcefs.ErrSourceChanged, failSettle: true, want: filedecision.RefusedBeforeMutation},
		{name: "cancelled before mutation", native: sourcefs.SourceRemovalNotRemoved, cause: context.Canceled, failure: persistence.PublicationSourceCleanupFailureKnown, want: filedecision.TemporaryFailure},
		{name: "temporary I/O before mutation", native: sourcefs.SourceRemovalNotRemoved, cause: syscall.EAGAIN, failure: persistence.PublicationSourceCleanupFailureKnown, want: filedecision.TemporaryFailure},
		{name: "unknown I/O before mutation", native: sourcefs.SourceRemovalNotRemoved, cause: syscall.EIO, failure: persistence.PublicationSourceCleanupFailureKnown},
		{name: "missing root does not imply missing leaf", native: sourcefs.SourceRemovalNotRemoved, cause: errors.Join(sourcefs.ErrSourcePathUnavailable, os.ErrNotExist), failure: persistence.PublicationSourceCleanupFailureKnown, want: filedecision.TemporaryFailure},
		{name: "uncertain deletion", native: sourcefs.SourceRemovalUncertain, cause: os.ErrNotExist, failure: persistence.PublicationSourceCleanupFailureRecoveryRequired, want: filedecision.RecoveryRequired},
		{name: "unrecognized result", native: sourcefs.SourceRemovalOutcome(88), cause: os.ErrNotExist, failure: persistence.PublicationSourceCleanupFailureRecoveryRequired, want: filedecision.RecoveryRequired},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repository := validPublicationSourceCleanupFake()
			repository.removeResult = persistence.PublicationSourceCleanupRemovalBlocked
			repository.failure = tt.failure
			if tt.want == filedecision.TemporaryFailure {
				repository.proof = new(persistence.PublicationSourceCleanupNoMutationProof)
			}
			if tt.failSettle {
				repository.failErr = errors.New("failure settlement unavailable")
			}
			cause := &os.PathError{Op: "remove", Err: tt.cause}
			remover := &publicationSourceCleanupFakeRemover{outcome: tt.native, err: cause}
			outcome, err := newPublicationSourceCleanupRunner(t, repository, remover).ExecutePublicationSourceCleanupDelivery(t.Context(), uuid.New(), 91, 1)
			if !errors.Is(err, cause) || filedecision.KindOf(err) != tt.want {
				t.Fatalf("cleanup error = %v (decision %v, want %v)", err, filedecision.KindOf(err), tt.want)
			}
			if tt.want == filedecision.TemporaryFailure &&
				(outcome != PublicationSourceCleanupBlocked || repository.trace[len(repository.trace)-1] != "return" || repository.returnProof != repository.proof) {
				t.Fatalf("interruption = %q, trace=%v; want retryable return of the exact proof", outcome, repository.trace)
			}
			if tt.failSettle && (outcome != PublicationSourceCleanupBlocked || !errors.Is(err, repository.failErr)) {
				t.Fatalf("unacknowledged refusal = %q, %v; want blocked with settlement cause", outcome, err)
			}
		})
	}
}

func TestPublicationSourceCleanupRunnerReturnsClaimAfterInterruptedStart(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.startErr = context.Canceled
	fake.returnErr = errors.New("return acknowledgement unavailable")
	remover := new(publicationSourceCleanupFakeRemover)
	outcome, err := newPublicationSourceCleanupRunner(t, fake, remover).ExecutePublicationSourceCleanupDelivery(t.Context(), uuid.New(), 91, 1)
	if outcome != PublicationSourceCleanupBlocked || !errors.Is(err, context.Canceled) || !errors.Is(err, fake.returnErr) ||
		filedecision.KindOf(err) != filedecision.TemporaryFailure || len(remover.paths) != 0 ||
		!reflect.DeepEqual(fake.trace, []string{"load", "claim", "start", "return"}) {
		t.Fatalf("interrupted start = %q, %v, trace=%v, removals=%v", outcome, err, fake.trace, remover.paths)
	}
}

func TestPublicationSourceCleanupFailureFacts(t *testing.T) {
	for _, tt := range []struct {
		name, reason string
		err          error
		outcome      sourcefs.SourceRemovalOutcome
		native       persistence.PublicationSourceCleanupNativeOutcome
		action       deliverydiagnostic.Action
		next         deliverydiagnostic.NextStep
		osCode       int
	}{
		{name: "unknown blocked removal", reason: "reason_unknown", action: deliverydiagnostic.ActionCleanup},
		{name: "changed source", outcome: sourcefs.SourceRemovalNotRemoved, native: persistence.PublicationSourceCleanupNativeNotRemoved, err: sourcefs.ErrSourceChanged, reason: "inputs_changed",
			action: deliverydiagnostic.ActionRemoveSourceFile, next: deliverydiagnostic.NextCheckInputs},
		{name: "missing leaf", outcome: sourcefs.SourceRemovalMissingLeaf, native: persistence.PublicationSourceCleanupNativeMissingLeaf, err: os.ErrNotExist, reason: "inputs_changed",
			action: deliverydiagnostic.ActionRemoveSourceFile, next: deliverydiagnostic.NextCheckInputs},
		{name: "path unavailable", outcome: sourcefs.SourceRemovalNotRemoved, native: persistence.PublicationSourceCleanupNativeNotRemoved, err: errors.Join(sourcefs.ErrSourcePathUnavailable, os.ErrNotExist),
			reason: deliverydiagnostic.ReasonSourcePathUnavailable, action: deliverydiagnostic.ActionRemoveSourceFile, next: deliverydiagnostic.NextCheckInputs},
		{name: "permission denied", outcome: sourcefs.SourceRemovalNotRemoved, native: persistence.PublicationSourceCleanupNativeNotRemoved,
			err:    &os.PathError{Op: "remove", Path: "/private/source", Err: testerrno.AccessDenied},
			reason: deliverydiagnostic.ReasonPermissionDenied, action: deliverydiagnostic.ActionRemoveSourceFile, next: deliverydiagnostic.NextCheckPermissions, osCode: int(testerrno.AccessDenied)},
		{name: "permission denied resolving parent", outcome: sourcefs.SourceRemovalNotRemoved, native: persistence.PublicationSourceCleanupNativeNotRemoved,
			err:    errors.Join(sourcefs.ErrSourcePathUnavailable, testerrno.AccessDenied),
			reason: deliverydiagnostic.ReasonPermissionDenied, action: deliverydiagnostic.ActionRemoveSourceFile, next: deliverydiagnostic.NextCheckPermissions, osCode: int(testerrno.AccessDenied)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := validPublicationSourceCleanupFake()
			fake.removeResult = persistence.PublicationSourceCleanupRemovalBlocked
			fake.retire = true
			if tt.native != "" {
				fake.proof = new(persistence.PublicationSourceCleanupNoMutationProof)
				fake.failure = persistence.PublicationSourceCleanupFailureKnown
			} else {
				fake.skipNative = true
			}
			ctx, reported := deliverydiagnostic.WithOutcome(t.Context())
			remover := &publicationSourceCleanupFakeRemover{err: tt.err, outcome: tt.outcome}
			outcome, err := newPublicationSourceCleanupRunner(t, fake, remover).ExecutePublicationSourceCleanupDelivery(ctx, uuid.New(), 91, 1)
			if filedecision.KindOf(err) == filedecision.TemporaryFailure {
				if outcome != PublicationSourceCleanupBlocked || !errors.Is(err, tt.err) {
					t.Fatalf("interrupted cleanup = %q, %v", outcome, err)
				}
				facts := deliverydiagnostic.FactsOf(err)
				if facts.Reason != tt.reason || facts.Action != tt.action || facts.NextStep != tt.next || deliverydiagnostic.FailureWasPersisted(ctx) {
					t.Fatalf("interruption facts = %+v; want diagnostic on River error without terminal settlement", facts)
				}
				return
			}
			if outcome != PublicationSourceCleanupFailed || !errors.Is(err, tt.err) {
				t.Fatalf("Execute() = %q, %v", outcome, err)
			}
			if tt.native != "" && (fake.native != tt.native || fake.failureProof != fake.proof || len(fake.itemIDs) != 1) {
				t.Fatalf("typed native result = %q, proof carried = %t, attempted items = %v", fake.native, fake.failureProof == fake.proof, fake.itemIDs)
			}
			facts, ok := reported()
			if !ok || deliverydiagnostic.FailureWasPersisted(ctx) ||
				facts.Reason != tt.reason || facts.Action != tt.action || facts.NextStep != tt.next || facts.OSCode != tt.osCode ||
				facts.Role != deliverydiagnostic.RoleSourceFile || facts.Stage != deliverydiagnostic.StageCleaningUp {
				t.Fatalf("reported facts = %+v, %v", facts, ok)
			}
		})
	}
}

func TestPublicationSourceCleanupRunnerDisabledCancelsWithoutClaim(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.input.RemovalEnabled = false
	fake.cancel = true
	outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	if err != nil || outcome != PublicationSourceCleanupCancelled || !reflect.DeepEqual(fake.trace, []string{"load", "cancel:Publication source removal is disabled."}) {
		t.Fatalf("Execute() = %q, %v, trace %v", outcome, err, fake.trace)
	}
}

func TestPublicationSourceCleanupRunnerAlreadyOwnedDoesNotExecuteOrCancel(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.claim = persistence.PublicationDeliveryAlreadyOwned
	remover := new(publicationSourceCleanupFakeRemover)
	outcome, err := newPublicationSourceCleanupRunner(t, fake, remover).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	if err != nil || outcome != PublicationSourceCleanupBlocked || !reflect.DeepEqual(fake.trace, []string{"load", "claim"}) {
		t.Fatalf("Execute() = %q, %v, trace %v", outcome, err, fake.trace)
	}
	if len(remover.paths) != 0 || len(fake.itemIDs) != 0 || len(fake.guards) != 1 {
		t.Fatalf("owned delivery performed work: paths=%v items=%v guards=%v", remover.paths, fake.itemIDs, fake.guards)
	}
}

func TestPublicationSourceCleanupRunnerBlockedStartAttemptsOnlySafeCancel(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.start = false
	fake.cancel = true
	outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	if err != nil || outcome != PublicationSourceCleanupCancelled || !reflect.DeepEqual(fake.trace, []string{"load", "claim", "start", "cancel:Publication source removal is disabled."}) {
		t.Fatalf("Execute() = %q, %v, trace %v", outcome, err, fake.trace)
	}
}

func TestPublicationSourceCleanupRunnerBlockedStartRetiresExactDelivery(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.start = false
	fake.retire = true
	outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	want := []string{"load", "claim", "start", "cancel:Publication source removal is disabled.", "retire:Source cleanup inputs changed before source removal could start."}
	if err != nil || outcome != PublicationSourceCleanupFailed || !reflect.DeepEqual(fake.trace, want) {
		t.Fatalf("Execute() = %q, %v, trace %v", outcome, err, fake.trace)
	}
}

func TestPublicationSourceCleanupRunnerPropagatesCancellationAfterBlockedRemoval(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.removeResult = persistence.PublicationSourceCleanupRemovalBlocked
	fake.removeErr = errors.New("removal permission changed")
	fake.cancel = true
	remover := new(publicationSourceCleanupFakeRemover)
	outcome, err := newPublicationSourceCleanupRunner(t, fake, remover).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	if outcome != PublicationSourceCleanupCancelled || !errors.Is(err, fake.removeErr) || len(remover.paths) != 0 {
		t.Fatalf("cancelled removal = %q, %v, paths=%v", outcome, err, remover.paths)
	}
	if fake.trace[len(fake.trace)-1] != "cancel:Publication source removal is disabled." {
		t.Fatalf("cancellation continued to another settlement: %v", fake.trace)
	}
}

func TestPublicationSourceCleanupRunnerRemovalErrorFailsWithoutSettlement(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.removeErr = errors.New("native removal failed")
	fake.failure = persistence.PublicationSourceCleanupFailureRecoveryRequired
	outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	if outcome != PublicationSourceCleanupRecoveryRequired || !errors.Is(err, fake.removeErr) || fake.trace[len(fake.trace)-1] != "fail:"+publicationSourceCleanupSafeError {
		t.Fatalf("Execute() = %q, %v, trace %v", outcome, err, fake.trace)
	}
	if fake.trace[len(fake.trace)-1] == "settle" {
		t.Fatalf("failure was incorrectly settled: %v", fake.trace)
	}
}

func TestPublicationSourceCleanupRunnerFailureWriteErrorDoesNotAcknowledge(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.removeErr = errors.New("native removal failed")
	fake.failErr = errors.New("database unavailable")
	outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	if outcome != PublicationSourceCleanupBlocked || !errors.Is(err, fake.removeErr) || !errors.Is(err, fake.failErr) {
		t.Fatalf("Execute() = %q, %v", outcome, err)
	}
	if fake.trace[len(fake.trace)-1] == "settle" {
		t.Fatalf("failure-write error was acknowledged: %v", fake.trace)
	}
}

func TestPublicationSourceCleanupRunnerSettlementErrorIsNotCompleted(t *testing.T) {
	fake := validPublicationSourceCleanupFake()
	fake.settleErr = errors.New("settlement failed")
	outcome, err := newPublicationSourceCleanupRunner(t, fake, new(publicationSourceCleanupFakeRemover)).ExecutePublicationSourceCleanupDelivery(context.Background(), uuid.New(), 91, 1)
	if outcome != PublicationSourceCleanupBlocked || !errors.Is(err, fake.settleErr) {
		t.Fatalf("Execute() = %q, %v", outcome, err)
	}
}
