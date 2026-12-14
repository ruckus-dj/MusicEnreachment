//go:build integration

package persistence

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// For concurrency scenarios that stage synthetic writes outside the public
// writers, publish the same revision protocol in that transaction.
func writeMusicBrainzTestChange(ctx context.Context, tx bun.Tx, capture musicBrainzGraphCapture, kind string, keys []string, query string, args ...any) error {
	if err := capture.observe(ctx, tx, kind, keys...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	return capture.advance(ctx, tx)
}

func TestMusicBrainzExplicitRevisionRejectsABA(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	_, source := seedMusicBrainzMergeSource(t, ctx, db)
	for _, scope := range []struct {
		name        string
		capture     musicBrainzGraphCapture
		insert      string
		insertArgs  func(string) []any
		remove      string
		removeOwner uuid.UUID
	}{
		{
			name: "graph", capture: musicBrainzGraphCapture{providerID: source.ProviderID},
			insert:     `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Artist')`,
			insertArgs: func(key string) []any { return []any{uuid.New(), source.ProviderID, key} },
			remove:     `DELETE FROM provider_artist WHERE provider_id=? AND provider_key=?`, removeOwner: source.ProviderID,
		},
		{
			name: "evidence", capture: musicBrainzGraphCapture{sourceID: source.ID},
			insert: `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order)
				VALUES (?,?,'artist',?,1,1)`,
			insertArgs: func(key string) []any { return []any{source.ID, source.ProviderID, key} },
			remove:     `DELETE FROM provider_source_entity WHERE provider_source_id=? AND provider_key=?`, removeOwner: source.ID,
		},
	} {
		t.Run(scope.name, func(t *testing.T) {
			key, untouched := uuid.NewString(), uuid.NewString()
			err := db.RunInTx(ctx, nil, func(ctx context.Context, waiting bun.Tx) error {
				proof := scope.capture
				if err := proof.observe(ctx, waiting, "artist", key, untouched); err != nil {
					return err
				}
				err := db.RunInTx(ctx, nil, func(ctx context.Context, writer bun.Tx) error {
					if err := writeMusicBrainzTestChange(ctx, writer, scope.capture, "artist", []string{key}, scope.insert, scope.insertArgs(key)...); err != nil {
						return err
					}
					if err := writeMusicBrainzTestChange(ctx, writer, scope.capture, "artist", []string{key}, scope.remove, scope.removeOwner, key); err != nil {
						return err
					}
					prewrite := scope.capture
					if err := prewrite.observe(ctx, writer, "artist", key); err != nil {
						return err
					}
					if prewrite.observed[graphIdentity{"artist", key}] != 0 {
						return fmt.Errorf("same-transaction observation forgot original absence")
					}
					return nil
				})
				if err != nil {
					return err
				}
				return proof.advance(ctx, waiting)
			})
			if !errors.Is(err, errMusicBrainzMergeStale) {
				t.Fatalf("insert/delete ABA accepted: %v", err)
			}
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				fresh := scope.capture
				if err := fresh.observe(ctx, tx, "artist", key, untouched); err != nil {
					return err
				}
				if fresh.observed[graphIdentity{"artist", key}] <= 0 || fresh.observed[graphIdentity{"artist", untouched}] != 0 {
					return fmt.Errorf("ABA tombstone missing or rolled-back guard leaked: %v", fresh.observed)
				}
				return fresh.advance(ctx, tx)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
