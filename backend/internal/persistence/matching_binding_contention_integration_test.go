//go:build integration

package persistence

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingBindingReverseOrderContentionPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	provider := uuid.New()
	artists := [2]uuid.UUID{uuid.New(), uuid.New()}
	owners := [2][2]uuid.UUID{{uuid.New(), uuid.New()}, {uuid.New(), uuid.New()}}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider); err != nil {
		t.Fatal(err)
	}
	for _, artist := range artists {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Artist')`, artist, provider, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}

	type result struct {
		index int
		err   error
	}
	ready := make(chan result, 2)
	done := make(chan result, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		go func(i int) {
			err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				for _, owner := range owners[i] {
					if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Provisional')`, owner); err != nil {
						ready <- result{i, err}
						return err
					}
				}
				if err := insertMatchingBinding(ctx, tx, "artist", provider, artists[i], owners[i][i], "manual", nil); err != nil {
					ready <- result{i, err}
					return err
				}
				ready <- result{index: i}
				select {
				case <-start:
				case <-ctx.Done():
					return ctx.Err()
				}
				other := 1 - i
				return insertMatchingBinding(ctx, tx, "artist", provider, artists[other], owners[i][other], "manual", nil)
			})
			done <- result{i, err}
		}(i)
	}
	for range 2 {
		select {
		case r := <-ready:
			if r.err != nil {
				cancel()
				t.Fatalf("transaction %d first binding: %v", r.index, r.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(start)
	var winner, loser int
	var commits, aborts int
	for range 2 {
		select {
		case r := <-done:
			if r.err == nil {
				winner = r.index
				commits++
				continue
			}
			loser = r.index
			aborts++
			if !isMatchingWriteContention(r.err) || !errors.Is(matchingWriteConflict(r.err), ErrIncomingMatchConflict) {
				t.Fatalf("transaction %d: error is not classified matching contention: %v", r.index, r.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if commits != 1 || aborts != 1 {
		t.Fatalf("expected exactly one commit and one abort, got commits=%d aborts=%d", commits, aborts)
	}
	for i, owner := range owners[loser] {
		var exists bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM local_artist WHERE id=?)`, owner).Scan(ctx, &exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatalf("aborted transaction retained provisional owner %d", i)
		}
	}
	// A fresh transaction sees both surviving bindings and can resolve them
	// without creating either of the aborted transaction's provisional owners.
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for i, artist := range artists {
			resolved, err := resolveMatchingAlias(ctx, tx, provider, artist, "artist")
			if err != nil {
				return err
			}
			var owner uuid.UUID
			if err := tx.NewRaw(`SELECT local_artist_id FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, provider, resolved).Scan(ctx, &owner); err != nil {
				return err
			}
			if owner != owners[winner][i] {
				return fmt.Errorf("artist %d resolved to %s, want %s", i, owner, owners[winner][i])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
