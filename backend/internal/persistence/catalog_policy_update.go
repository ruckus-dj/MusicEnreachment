package persistence

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"

	"github.com/uptrace/bun"
)

var (
	ErrCatalogPolicyConflict = errors.New("catalog policies changed")
	ErrCatalogPolicyInvalid  = errors.New("invalid catalog policy change")
)

type CatalogPreference struct {
	Code    string `json:"code" enum:"musicbrainz,local"`
	Enabled bool   `json:"enabled"`
}

// The caller supplies the order returned by GET. Change either the order
// or one switch, never both. Equal priorities put MusicBrainz first.
func catalogPolicyChanges(expected []CatalogPolicy, desired []CatalogPreference) ([]CatalogPolicy, error) {
	if len(expected) != 2 || len(desired) != 2 {
		return nil, ErrCatalogPolicyInvalid
	}
	first, second := expected[0], expected[1]
	if first.Code == second.Code {
		return nil, ErrCatalogPolicyInvalid
	}
	for _, policy := range expected {
		if policy.Code != "musicbrainz" && policy.Code != "local" || policy.Priority < 1 || policy.Priority > math.MaxInt32 {
			return nil, ErrCatalogPolicyInvalid
		}
	}
	if desired[0].Code == first.Code && desired[1].Code == second.Code {
		var changes []CatalogPolicy
		for i, policy := range expected {
			if desired[i].Enabled != policy.Enabled {
				policy.Enabled = desired[i].Enabled
				changes = append(changes, policy)
			}
		}
		if len(changes) != 1 {
			return nil, ErrCatalogPolicyInvalid
		}
		return changes, nil
	}
	if desired[0].Code != second.Code || desired[1].Code != first.Code ||
		desired[0].Enabled != second.Enabled || desired[1].Enabled != first.Enabled {
		return nil, ErrCatalogPolicyInvalid
	}
	if first.Priority == second.Priority {
		if second.Priority > 1 {
			second.Priority--
			return []CatalogPolicy{second}, nil
		}
		first.Priority++
		return []CatalogPolicy{first}, nil
	}
	first.Priority, second.Priority = second.Priority, first.Priority
	return []CatalogPolicy{first, second}, nil
}

func (repository *SetupManagerRepository) UpdateCatalogPolicies(ctx context.Context, expected []CatalogPolicy, desired []CatalogPreference) error {
	changes, err := catalogPolicyChanges(expected, desired)
	if err != nil {
		return err
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// Defaults can have no backing row. Fence inserts as well as updates
		// before reading the current order, including both enabled flags.
		if _, err := tx.ExecContext(ctx, "LOCK TABLE catalog_policy IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		current, err := readCatalogPolicies(ctx, tx)
		if err != nil {
			return err
		}
		if !slices.Equal(current, expected) {
			return ErrCatalogPolicyConflict
		}
		for _, change := range changes {
			if err := setCatalogPolicy(ctx, tx, change); err != nil {
				return err
			}
		}
		return nil
	})
}
