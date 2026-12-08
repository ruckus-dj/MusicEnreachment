//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingAcceptedAliases(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	provider, source := uuid.New(), uuid.New()
	old, target, oldKey, targetKey := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	release, track := uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,'test','https://example.test','config')`, source, provider)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'old'),(?,?,?,'target')`, old, provider, oldKey.String(), target, provider, targetKey.String())
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'release')`, release, provider, oldKey.String())
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,0,0,'1')`, track, provider, release, old)
	for _, kind := range []string{"recording", "release"} {
		exec(`INSERT INTO musicbrainz_accepted_alias(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order) VALUES (?,?,?,?,?,?,'config',1)`, provider, kind, oldKey, targetKey, targetKey, source)
	}
	run := func(fn func(context.Context, bun.Tx) error) error {
		return db.RunInTx(ctx, nil, fn)
	}
	err := run(func(ctx context.Context, tx bun.Tx) error {
		if err := requireCurrentMatchingRelease(ctx, tx, provider, release); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("old release guard: %v", err)
		}
		if err := requireCurrentMatchingTrack(ctx, tx, provider, track); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("old track guard: %v", err)
		}
		got, err := resolveMatchingAlias(ctx, tx, provider, old, "recording")
		if err != nil || got != target {
			t.Fatalf("resolve target: %s %v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	owner, other := uuid.New(), uuid.New()
	rollback := errors.New("rollback fixture")
	err = run(func(ctx context.Context, tx bun.Tx) error {
		execTx := func(query string, args ...any) {
			t.Helper()
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		execTx(`INSERT INTO local_recording(id,title) VALUES (?,'owner'),(?,'other')`, owner, other)
		execTx(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method) VALUES (?,?,?,'manual')`, provider, old, owner)
		if _, err := resolveMatchingAlias(ctx, tx, provider, old, "recording"); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("old owner without target must conflict: %v", err)
		}
		execTx(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method) VALUES (?,?,?,'manual')`, provider, target, other)
		if _, err := resolveMatchingAlias(ctx, tx, provider, old, "recording"); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("contradictory owners must conflict: %v", err)
		}
		execTx(`DELETE FROM provider_local_recording WHERE provider_id=? AND provider_recording_id=?`, provider, old)
		execTx(`UPDATE provider_local_recording SET local_recording_id=? WHERE provider_id=? AND provider_recording_id=?`, owner, provider, target)
		got, created, err := ensureMatchingLocalRecording(ctx, tx, provider, old, "old", nil, materializationAuthority{method: "manual"})
		if err != nil || created || got != owner {
			t.Fatalf("reuse terminal binding: %s %v %v", got, created, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
