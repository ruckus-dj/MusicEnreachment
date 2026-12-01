package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestRequireAutomaticLocalFallbackActiveMembers(t *testing.T) {
	first, second, third := uuid.New(), uuid.New(), uuid.New()
	for _, test := range []struct {
		name     string
		activity IncomingMembershipActivity
		expected []uuid.UUID
		want     error
	}{
		{
			name:     "exact active-ready membership",
			activity: IncomingMembershipActivity{ActiveMembers: []uuid.UUID{first, second}, ActiveReady: []uuid.UUID{first, second}},
			expected: []uuid.UUID{first, second},
		},
		{
			name:     "captured member became dormant",
			activity: IncomingMembershipActivity{ActiveMembers: []uuid.UUID{first}, ActiveReady: []uuid.UUID{first}},
			expected: []uuid.UUID{first, second},
			want:     ErrIncomingMatchConflict,
		},
		{
			name:     "new active unready member",
			activity: IncomingMembershipActivity{ActiveMembers: []uuid.UUID{first, second, third}, ActiveReady: []uuid.UUID{first, second}},
			expected: []uuid.UUID{first, second},
			want:     ErrIncomingMatchConflict,
		},
		{
			name:     "new active ready member",
			activity: IncomingMembershipActivity{ActiveMembers: []uuid.UUID{first, second, third}, ActiveReady: []uuid.UUID{first, second, third}},
			expected: []uuid.UUID{first, second},
			want:     ErrIncomingMatchConflict,
		},
		{
			name:     "different member identity",
			activity: IncomingMembershipActivity{ActiveMembers: []uuid.UUID{first, third}, ActiveReady: []uuid.UUID{first, third}},
			expected: []uuid.UUID{first, second},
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
	member := uuid.New()
	captures := []IncomingGroupingCapture{
		{VariantID: member, LocationID: uuid.New()},
		{VariantID: member, LocationID: uuid.New()},
		{VariantID: uuid.New(), LocationID: uuid.New()},
	}
	members := automaticLocalFallbackTargetMembers(captures)
	if len(members) != 2 || members[0] != member {
		t.Fatalf("target members = %v, want the first member once and one other", members)
	}
}
