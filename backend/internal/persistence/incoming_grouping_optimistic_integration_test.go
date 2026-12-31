//go:build integration

package persistence

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// TestIncomingGroupingAutomaticRefreshDoesNotOverwriteConcurrentManualGroupingPostgreSQL
// pauses an automatic refresh after it captured its snapshot. A manual
// correction commits while the compute is blocked, so the automatic write must
// lose its CAS, discard the stale result, and recompute from the fresh
// snapshot. The manual group must survive unchanged.
func TestIncomingGroupingAutomaticRefreshDoesNotOverwriteConcurrentManualGroupingPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repository := NewIncomingGroupingRepository(db)

	initial, err := repository.State(ctx)
	if err != nil || !initial.NeedsRefresh {
		t.Fatalf("initial grouping state = %+v, %v; want dirty", initial, err)
	}

	manual := IncomingGroupingGroup{
		ID: uuid.New(), Manual: true, Revision: "manual-correction",
		Members: []domain.IncomingMemberID{domain.MediaMember(domain.MediaVariantID{1})},
	}
	stale := IncomingGroupingGroup{
		ID: uuid.New(), Revision: "stale-automatic",
		Members: []domain.IncomingMemberID{domain.MediaMember(domain.MediaVariantID{2})},
	}

	computing, releaseCompute := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var freshSawManual atomic.Bool
	refreshDone := make(chan error, 1)
	go func() {
		refreshDone <- repository.Refresh(ctx, func(_ []IncomingGroupingCapture, current []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
			if calls.Add(1) == 1 {
				close(computing)
				select {
				case <-releaseCompute:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				// This result was computed before the manual correction. Writing
				// it would delete the manual group, so the CAS must reject it.
				return []IncomingGroupingGroup{stale}, nil
			}
			for _, group := range current {
				if group.ID == manual.ID {
					freshSawManual.Store(true)
				}
			}
			return current, nil
		})
	}()

	waitGroupingTestSignal(t, ctx, computing, "automatic grouping snapshot")
	if err := repository.Confirm(ctx, initial.Revision, func(_ []IncomingGroupingCapture, _ []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return []IncomingGroupingGroup{manual}, nil
	}); err != nil {
		t.Fatalf("confirm concurrent manual grouping: %v", err)
	}
	confirmed, err := repository.State(ctx)
	if err != nil || confirmed.NeedsRefresh || confirmed.Revision != initial.Revision+1 {
		t.Fatalf("state after manual confirmation = %+v, %v; want clean revision %d", confirmed, err, initial.Revision+1)
	}
	close(releaseCompute)
	select {
	case err := <-refreshDone:
		if err != nil {
			t.Fatalf("automatic refresh after concurrent manual grouping: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("automatic refresh did not finish: %v", ctx.Err())
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("automatic grouping computations = %d; want a retry from the fresh snapshot", got)
	}
	if !freshSawManual.Load() {
		t.Fatal("fresh automatic recompute did not observe the concurrent manual grouping")
	}
	final, err := repository.State(ctx)
	if err != nil || final.NeedsRefresh || final.Revision != initial.Revision+2 {
		t.Fatalf("final grouping state = %+v, %v; want clean revision %d", final, err, initial.Revision+2)
	}
	groups, err := repository.List(ctx)
	if err != nil || len(groups) != 1 || groups[0].ID != manual.ID || !groups[0].Manual {
		t.Fatalf("groups after automatic refresh = %+v, %v; want the manual group preserved", groups, err)
	}
}

func TestIncomingGroupingRefreshRecapturesAfterRepeatedInvalidationPostgreSQL(t *testing.T) {
	// Keep a real outer deadline for the SQL and the independent writer.
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repository := NewIncomingGroupingRepository(db)
	initial, err := repository.State(ctx)
	if err != nil {
		t.Fatal(err)
	}

	stale := IncomingGroupingGroup{ID: uuid.New(), Revision: "stale", Members: []domain.IncomingMemberID{domain.MediaMember(domain.MediaVariantID{3})}}
	fresh := IncomingGroupingGroup{ID: uuid.New(), Revision: "fresh", Members: []domain.IncomingMemberID{domain.MediaMember(domain.MediaVariantID{4})}}
	var calls int
	var pass deliverydiagnostic.GroupingPass
	err = repository.RefreshIfNeeded(deliverydiagnostic.WithGroupingPass(ctx, &pass), func(_ []IncomingGroupingCapture, current []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		calls++
		if len(current) != 0 {
			return nil, errors.New("a stale replacement was persisted")
		}
		if calls <= 2 {
			// A separate transaction can invalidate both speculative inputs.
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
					return err
				}
				return InvalidateIncomingGroupingForRoot(ctx, tx, uuid.New())
			}); err != nil {
				return nil, err
			}
			if calls == 1 {
				return nil, errors.New("error from the superseded snapshot")
			}
			return []IncomingGroupingGroup{stale}, nil
		}
		return []IncomingGroupingGroup{fresh}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := repository.State(ctx)
	if pass.Computations != 3 || pass.CASAttempts != 3 || pass.Conflicts != 2 || pass.Comparison != "" {
		t.Fatalf("recovered pass attributed an unmeasured comparison: %+v", pass)
	}
	if err != nil || calls != 3 || state.NeedsRefresh || state.Revision != initial.Revision+3 {
		t.Fatalf("grouping state = %+v after %d computations, %v; want clean revision %d after 3 computations", state, calls, err, initial.Revision+3)
	}
	groups, err := repository.List(ctx)
	if err != nil || len(groups) != 1 || groups[0].ID != fresh.ID {
		t.Fatalf("persisted groups = %+v, %v; want fresh group only", groups, err)
	}
	invalidate := func(change bool) {
		t.Helper()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
				return err
			}
			if change {
				if _, err := tx.NewRaw("UPDATE incoming_group SET revision='later' WHERE id=?", fresh.ID).Exec(ctx); err != nil {
					return err
				}
			}
			return markIncomingGroupingStale(ctx, tx)
		}); err != nil {
			t.Fatal(err)
		}
	}
	invalidate(false)
	observedCtx := WithGroupingViewComparison(ctx, func(context.Context, IncomingGroupingPartition, bool) string {
		t.Error("equal or unconfirmed input must not rebuild the grouping view")
		return "unconfirmed"
	})
	modes := []string{"prepared", "cancel acquire", "cancel pin", "compute error", "invalid replacement", "limited pool"}
	for _, mode := range modes {
		hook := &groupingRollbackHook{}
		want, reads := "unconfirmed", 3
		var limits []time.Duration
		var cancelAt int
		switch mode {
		case "cancel acquire":
			cancelAt = 2
		case "cancel pin":
			cancelAt = 3
		case "limited pool":
			db.DB.SetMaxOpenConns(2)
		case "prepared":
			// A later writer commits before the diagnostic collection SELECT.
			// Only the snapshot pinned under FOR UPDATE still sees "fresh".
			hook.next = func() { invalidate(true) }
			want, reads = "equal", 4
		}
		calls = 0
		observed := NewIncomingGroupingRepository(db.WithQueryHook(hook))
		// Drive the optional reader's three timeouts synchronously. SQL and
		// rollback hooks retain the parent deadline. TestGroupingObservationBudget
		// checks the production timer and remaining-time fences separately.
		observed.observationTimeout = func(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
			limits = append(limits, limit)
			child, stop := context.WithCancel(parent)
			if len(limits) == cancelAt {
				stop()
			}
			return child, stop
		}
		var failed deliverydiagnostic.GroupingPass
		err = observed.RefreshIfNeeded(deliverydiagnostic.WithGroupingPass(observedCtx, &failed), func(_ []IncomingGroupingCapture, current []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
			calls++
			invalidate(false)
			if len(current) != 1 || current[0].ID != fresh.ID {
				t.Fatal("lost the original group during invalidation")
			}
			current[0].Revision = "callback edit"
			switch mode {
			case "compute error":
				return nil, errors.New("superseded computation")
			case "invalid replacement":
				return []IncomingGroupingGroup{{}}, nil
			}
			return current, nil
		})
		t.Logf("%s: limits=%v rollbacks=%d reads=%d pin=%t pinError=%v writer=%t inUse=%d pass=%+v err=%v",
			mode, limits, hook.rollbacks, hook.reads, hook.pin, hook.pinErr, hook.wrote, db.Stats().InUse, failed, err)
		var steps []time.Duration
		switch mode {
		case "prepared", "cancel pin":
			steps = []time.Duration{40 * time.Millisecond, 40 * time.Millisecond}
		case "cancel acquire":
			steps = []time.Duration{40 * time.Millisecond}
		}
		if len(limits) == 0 || limits[0] < 100*time.Millisecond || limits[0] > 2*time.Second || !slices.Equal(limits[1:], steps) {
			t.Fatalf("unexpected observation stages (%s): %v", mode, limits)
		}
		if mode == "prepared" && (!hook.pin || hook.pinErr != nil || !hook.wrote) {
			t.Fatal("snapshot must be pinned before publisher rollback and the later write")
		}
		if mode == "cancel pin" && (!hook.pin || !errors.Is(hook.pinErr, context.Canceled)) {
			t.Fatal("canceled pin did not reach the snapshot query")
		}
		if mode == "cancel acquire" && hook.pin {
			t.Fatal("canceled connection acquisition reached the snapshot query")
		}
		if failed.Computations != 3 || failed.CASAttempts != 3 || failed.Conflicts != 3 || failed.Comparison != want || failed.After != failed.Before+1 {
			t.Fatalf("failed pass diagnostics (%s): %+v", mode, failed)
		}
		var change interface{ GroupingComparison() string }
		if calls != 3 || !errors.Is(err, ErrIncomingGroupingInvalidated) || !errors.Is(err, ErrIncomingGroupingConflict) ||
			deliverydiagnostic.HasInputChange(err) != (want == "significant") || !errors.As(err, &change) || change.GroupingComparison() != want ||
			hook.reads != reads || hook.early || db.DB.Stats().InUse != 0 {
			t.Fatalf("final conflict lost its snapshot or outcome (%s, calls=%d, reads=%d)", mode, calls, hook.reads)
		}
	}
	state, err = repository.State(ctx)
	// Three initial revisions, the dirty wake, three conflicts per mode and the later writer.
	if err != nil || !state.NeedsRefresh || state.Revision != initial.Revision+5+3*int64(len(modes)) {
		t.Fatal("final invalidations must remain dirty for the next wake")
	}
}

type groupingRollbackHook struct {
	next      func()
	rollbacks int
	reads     int
	early     bool
	pin       bool
	pinErr    error
	wrote     bool
}

func (*groupingRollbackHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *groupingRollbackHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if h.reads == 3 && h.rollbacks == 2 && event.Query == "SELECT revision, needs_refresh FROM incoming_grouping_state WHERE singleton=true" {
		h.pin, h.pinErr = true, event.Err
	}
	if event.Query == "ROLLBACK" {
		h.rollbacks++
		if h.rollbacks == 3 && h.next != nil {
			h.next()
			h.wrote = true
		}
	}
	if strings.Contains(event.Query, "sha.success_sha_variant_id AS variant_id") {
		h.reads++
		h.early = h.early || h.reads == 4 && (h.rollbacks < 3 || !h.wrote)
	}
}

func TestIncomingGroupingConfirmRejectsInvalidationDuringComputePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repository := NewIncomingGroupingRepository(db)
	initial, err := repository.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	err = repository.Confirm(ctx, initial.Revision, func(_ []IncomingGroupingCapture, _ []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		calls++
		// Invalidation must be able to commit while a correction computes.
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
				return err
			}
			return InvalidateIncomingGroupingForRoot(ctx, tx, uuid.New())
		}); err != nil {
			t.Fatal(err)
		}
		return []IncomingGroupingGroup{{
			ID: uuid.New(), Manual: true, Revision: "obsolete", Members: []domain.IncomingMemberID{domain.MediaMember(domain.MediaVariantID{5})},
		}}, nil
	})
	if !errors.Is(err, ErrIncomingGroupingConflict) || calls != 1 {
		t.Fatalf("confirm returned %v after %d computations, want conflict without rebasing", err, calls)
	}
	groups, err := repository.List(ctx)
	if err != nil || len(groups) != 0 {
		t.Fatalf("obsolete confirmation persisted: %+v, %v", groups, err)
	}
}

func TestIncomingGroupingOptimisticPublicationDoesNotLockUnrelatedSourceRowsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	root := SourceRoot{DisplayName: "Unrelated root", ConfiguredPath: "/unrelated", ProcessingMode: "in_place"}
	if err := NewSourceInventoryRepository(db).CreateSourceRoot(ctx, &root); err != nil {
		t.Fatal(err)
	}
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if err := lockSourceMutationCompatibility(ctx, holder); err != nil {
		t.Fatal(err)
	}
	if err := holder.NewRaw(`SELECT id FROM source_root WHERE id=? FOR UPDATE`, root.ID).Scan(ctx, new(uuid.UUID)); err != nil {
		t.Fatal(err)
	}

	repository := NewIncomingGroupingRepository(db)
	if err := repository.RefreshIfNeeded(ctx, func(_ []IncomingGroupingCapture, current []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return current, nil
	}); err != nil {
		t.Fatalf("optimistic refresh while an unrelated source writer holds a root: %v", err)
	}
	state, err := repository.State(ctx)
	if err != nil || state.NeedsRefresh {
		t.Fatalf("grouping state = %+v, %v; want clean", state, err)
	}
}

func TestIncomingMatchingRemovedGroupsShareSourceCoordinationPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	grouping := NewIncomingGroupingRepository(db)
	present, absent := uuid.New(), uuid.New()
	if err := grouping.Refresh(ctx, func(_ []IncomingGroupingCapture, _ []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group(id,revision) VALUES (?,'inactive')`, present); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO incoming_matching_generation(group_id,requested_generation)
		VALUES (?,2),(?,2) ON CONFLICT (group_id) DO UPDATE SET requested_generation=2`, present, absent); err != nil {
		t.Fatal(err)
	}
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if err := lockSourceMutationCompatibility(ctx, holder); err != nil {
		t.Fatal(err)
	}
	repository := NewSourceInventoryRepository(db)
	if ok, err := repository.AcknowledgeRemovedCurrentGroup(ctx, absent, 1); err != nil || !ok {
		t.Fatalf("acknowledge absent group alongside reader: %v, %v", ok, err)
	}
	if ok, err := repository.AcknowledgeRemovedActiveCurrentGroup(ctx, present, 1); err != nil || !ok {
		t.Fatalf("acknowledge inactive group alongside reader: %v, %v", ok, err)
	}
	for _, id := range []uuid.UUID{present, absent} {
		var reconciled int64
		err := db.NewRaw(`SELECT reconciled_generation FROM incoming_matching_generation WHERE group_id=?`, id).Scan(ctx, &reconciled)
		if err != nil || reconciled != 1 {
			t.Fatalf("acknowledgement for %s swallowed a newer request: %d, %v", id, reconciled, err)
		}
	}
}

func waitGroupingTestSignal(t *testing.T, ctx context.Context, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("wait for %s: %v", what, ctx.Err())
	}
}
