//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/uptrace/bun"
)

func TestRecordingAliasReuseChecksGraphBeforeCommit(t *testing.T) {
	t.Parallel()
	f := newEligibilityFixture(t, "recording")
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	if err := f.alias(f.db); err != nil {
		t.Fatal(err)
	}
	target := uuid.New()
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// A direct response may supply the canonical recording for the first time.
		if _, err := tx.ExecContext(ctx, `INSERT INTO provider_recording(id,provider_id,provider_key,title)
			VALUES (?,?,?,'target')`, target, f.provider, f.target.String()); err != nil {
			return err
		}
		proof := musicBrainzGraphCapture{providerID: f.provider}
		if ok, err := compareRecordingAliases(ctx, tx, f.provider, f.entity, target, &proof); err != nil || !ok {
			t.Fatalf("new registry row not equivalent: %v, %v", ok, err)
		}
		return proof.advance(ctx, tx)
	}); err != nil {
		t.Fatal(err)
	}
	err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		proof := musicBrainzGraphCapture{providerID: f.provider}
		if ok, err := compareRecordingAliases(ctx, tx, f.provider, f.entity, target, &proof); err != nil || !ok {
			t.Fatalf("expected equivalent recordings: %v, %v", ok, err)
		}
		replacement := uuid.New()
		if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, writer bun.Tx) error {
			return writeMusicBrainzTestChange(ctx, writer, musicBrainzGraphCapture{providerID: f.provider}, "recording",
				[]string{f.old.String(), f.target.String(), replacement.String()}, bindingidentity.RetargetAliasesSQL(),
				f.provider, "recording", replacement, f.target, bun.List([]string{f.old.String()}))
		}); err != nil {
			return err
		}
		return proof.advance(ctx, tx)
	})
	if !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("changed alias accepted: %v", err)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if ok, err := acceptedRecordingAliasIDsEqual(ctx, tx, f.provider, f.entity, target); err != nil || ok {
			t.Fatalf("fresh comparison: equal=%v err=%v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMusicBrainzGraphRevisionKeepsFirstObservation(t *testing.T) {
	t.Parallel()
	f := newEligibilityFixture(t, "recording")
	missing := uuid.NewString()
	attempt := func(compete bool) error {
		return f.db.RunInTx(f.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			proof := musicBrainzGraphCapture{providerID: f.provider}
			if err := proof.observe(ctx, tx, "recording", f.target.String(), missing); err != nil {
				return err
			}
			if compete {
				if err := f.db.RunInTx(f.ctx, nil, func(ctx context.Context, writer bun.Tx) error {
					return writeMusicBrainzTestChange(ctx, writer, musicBrainzGraphCapture{providerID: f.provider}, "recording",
						[]string{f.target.String()}, `INSERT INTO provider_recording(id,provider_id,provider_key,title)
						VALUES (?,?,?,'target')`, uuid.New(), f.provider, f.target)
				}); err != nil {
					return err
				}
			}
			if err := proof.observe(ctx, tx, "recording", f.target.String(), f.old.String()); err != nil {
				return err
			}
			return proof.advance(ctx, tx)
		})
	}
	if err := attempt(true); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("re-observed missing key accepted: %v", err)
	}
	var exists bool
	if err := f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM musicbrainz_graph_revision
		WHERE provider_id=? AND entity_kind='recording' AND provider_key=?)`, f.provider, missing).
		Scan(f.ctx, &exists); err != nil || exists {
		t.Fatalf("partial insert survived: exists=%v err=%v", exists, err)
	}
	if err := attempt(false); err != nil {
		t.Fatalf("retry with fresh and absent keys: %v", err)
	}
}
