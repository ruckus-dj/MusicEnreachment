package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestRequireAutomaticLocalFallbackActiveMembers(t *testing.T) {
	first, second, third := domain.MediaVariantID{1}, domain.MediaVariantID{2}, domain.MediaVariantID{3}
	for _, test := range []struct {
		name     string
		activity IncomingMembershipActivity
		expected []domain.MediaVariantID
		want     error
	}{
		{
			name:     "exact active-ready membership",
			activity: IncomingMembershipActivity{ActiveMembers: domain.MediaMembers([]domain.MediaVariantID{first, second}), ActiveReady: []domain.MediaVariantID{first, second}},
			expected: []domain.MediaVariantID{first, second},
		},
		{
			name:     "captured member became dormant",
			activity: IncomingMembershipActivity{ActiveMembers: domain.MediaMembers([]domain.MediaVariantID{first}), ActiveReady: []domain.MediaVariantID{first}},
			expected: []domain.MediaVariantID{first, second},
			want:     ErrIncomingMatchConflict,
		},
		{
			name:     "new active unready member",
			activity: IncomingMembershipActivity{ActiveMembers: domain.MediaMembers([]domain.MediaVariantID{first, second, third}), ActiveReady: []domain.MediaVariantID{first, second}},
			expected: []domain.MediaVariantID{first, second},
			want:     ErrIncomingMatchConflict,
		},
		{
			name:     "new active ready member",
			activity: IncomingMembershipActivity{ActiveMembers: domain.MediaMembers([]domain.MediaVariantID{first, second, third}), ActiveReady: []domain.MediaVariantID{first, second, third}},
			expected: []domain.MediaVariantID{first, second},
			want:     ErrIncomingMatchConflict,
		},
		{
			name:     "different member identity",
			activity: IncomingMembershipActivity{ActiveMembers: domain.MediaMembers([]domain.MediaVariantID{first, third}), ActiveReady: []domain.MediaVariantID{first, third}},
			expected: []domain.MediaVariantID{first, second},
			want:     ErrIncomingMatchConflict,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := requireAutomaticLocalFallbackActiveMembers(test.activity, test.expected)
			if !errors.Is(err, test.want) {
				t.Fatalf("membership error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestMapMatchingLocalCatalogLockError(t *testing.T) {
	lockNotAvailable := &pgconn.PgError{Code: "55P03"}
	if err := mapMatchingLocalCatalogLockError(lockNotAvailable); !errors.Is(err, ErrMatchingLocalCatalogLocked) {
		t.Fatalf("lock_not_available error = %v, want %v", err, ErrMatchingLocalCatalogLocked)
	}
	other := &pgconn.PgError{Code: "23505"}
	if err := mapMatchingLocalCatalogLockError(other); errors.Is(err, ErrMatchingLocalCatalogLocked) || !errors.Is(err, other) {
		t.Fatalf("unrelated PostgreSQL error = %v, want unchanged %v", err, other)
	}
	if err := mapMatchingLocalCatalogLockError(nil); err != nil {
		t.Fatalf("nil error = %v, want nil", err)
	}
}

func TestAutomaticLocalFallbackTargetMembersCollapsesLocations(t *testing.T) {
	member := domain.MediaVariantID{1}
	captures := []IncomingGroupingCapture{
		{VariantID: &member, LocationID: uuid.New()},
		{VariantID: &member, LocationID: uuid.New()},
		{VariantID: &domain.MediaVariantID{2}, LocationID: uuid.New()},
	}
	members := matchingCaptureMembers(captures)
	if len(members) != 2 || members[0] != member {
		t.Fatalf("target members = %v, want the first member once and one other", members)
	}
	held := assignedLocalCaptures(captures, []MatchingLocalAssignment{{FileMemberID: member}})
	if len(held) != 2 || *held[0].VariantID != member || *held[1].VariantID != member {
		t.Fatalf("Local recheck should hold both assigned locations only, got %v", held)
	}
}
