package persistence

import (
	"testing"
	"time"
)

func TestFoldPublicationSourceCleanupResolution(t *testing.T) {
	t.Parallel()
	firstStart := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	firstEnd := firstStart.Add(time.Minute)
	nextStart := firstEnd.Add(time.Minute)
	nextEnd := nextStart.Add(time.Minute)
	removed, absent, original := "native_removed", "absent_after_explicit_retry", "original_native_completed"

	for _, tt := range []struct {
		name        string
		incoming    SourceCleanupRecoveryItem
		completedAt *time.Time
		kind        *string
		noMutation  *time.Time
		want        SourceCleanupRecoveryItem
		compatible  bool
	}{
		{
			name: "definitive no-op preserves uncertainty", incoming: SourceCleanupRecoveryItem{Kind: "uncertain", StartedAt: &firstStart},
			noMutation: &nextEnd, want: SourceCleanupRecoveryItem{Kind: "uncertain", StartedAt: &firstStart}, compatible: true,
		},
		{
			name: "definitive no-op preserves never started", incoming: SourceCleanupRecoveryItem{Kind: "never_started"},
			noMutation: &nextEnd, want: SourceCleanupRecoveryItem{Kind: "never_started"}, compatible: true,
		},
		{
			name: "interrupted resolution adds uncertainty", incoming: SourceCleanupRecoveryItem{Kind: "never_started"},
			want: SourceCleanupRecoveryItem{Kind: "uncertain", StartedAt: &nextStart}, compatible: true,
		},
		{
			name: "interrupted resolution cannot downgrade completion", incoming: SourceCleanupRecoveryItem{Kind: removed, StartedAt: &firstStart, CompletedAt: &firstEnd},
			want: SourceCleanupRecoveryItem{Kind: removed, StartedAt: &firstStart, CompletedAt: &firstEnd}, compatible: true,
		},
		{
			name: "exact original completion acknowledgement", incoming: SourceCleanupRecoveryItem{Kind: original, StartedAt: &firstStart, CompletedAt: &firstEnd},
			completedAt: &nextEnd, kind: &original, want: SourceCleanupRecoveryItem{Kind: original, StartedAt: &nextStart, CompletedAt: &nextEnd}, compatible: true,
		},
		{
			name: "confirmed removal can resolve never started", incoming: SourceCleanupRecoveryItem{Kind: "never_started"},
			completedAt: &nextEnd, kind: &removed, want: SourceCleanupRecoveryItem{Kind: removed, StartedAt: &nextStart, CompletedAt: &nextEnd}, compatible: true,
		},
		{
			name: "absence can resolve uncertainty", incoming: SourceCleanupRecoveryItem{Kind: "uncertain", StartedAt: &firstStart},
			completedAt: &nextEnd, kind: &absent, want: SourceCleanupRecoveryItem{Kind: absent, StartedAt: &nextStart, CompletedAt: &nextEnd}, compatible: true,
		},
		{
			name: "absence cannot resolve never started", incoming: SourceCleanupRecoveryItem{Kind: "never_started"},
			completedAt: &nextEnd, kind: &absent,
		},
		{
			name: "completed resolution cannot replace different completion", incoming: SourceCleanupRecoveryItem{Kind: removed, StartedAt: &firstStart, CompletedAt: &firstEnd},
			completedAt: &nextEnd, kind: &absent,
		},
		{
			name: "completion before start", incoming: SourceCleanupRecoveryItem{Kind: "never_started"},
			completedAt: &firstEnd, kind: &removed,
		},
		{
			name: "completion without kind", incoming: SourceCleanupRecoveryItem{Kind: "never_started"},
			completedAt: &nextEnd,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.incoming
			compatible := foldPublicationSourceCleanupResolution(&got, publicationSourceCleanupFrontierResolution{
				StartedAt: nextStart, CompletedAt: tt.completedAt, ResolutionKind: tt.kind, NoMutationAt: tt.noMutation,
			})
			if compatible != tt.compatible {
				t.Fatalf("compatible = %t, want %t", compatible, tt.compatible)
			}
			sameTime := func(a, b *time.Time) bool {
				return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
			}
			if compatible && (got.Kind != tt.want.Kind || !sameTime(got.StartedAt, tt.want.StartedAt) || !sameTime(got.CompletedAt, tt.want.CompletedAt)) {
				t.Fatalf("folded item = %+v, want %+v", got, tt.want)
			}
		})
	}
}
