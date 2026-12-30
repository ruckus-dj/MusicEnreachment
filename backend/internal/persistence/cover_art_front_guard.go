package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

var ErrCoverFrontStale = errors.New("cover provider policy or front changed during lookup")

type frontGuardKey struct{}

type frontGuard struct {
	mbid         string
	version      string
	checkpoint   string
	policy       string
	replaceApple bool
}

// WithFrontGuard binds one lookup to the release and settings snapshot read
// before contacting providers. A missing policy row means the default order.
func (state CoverArtArchiveRelease) WithFrontGuard(ctx context.Context, order []string, refresh bool) (context.Context, error) {
	if state.frontVersion == "" {
		return ctx, nil
	}
	var covers []string
	if state.policyVersion != "" {
		if err := json.Unmarshal([]byte(state.policyCovers), &covers); err != nil {
			return ctx, err
		}
		if !slices.Equal(order, covers) {
			return ctx, ErrCoverFrontStale
		}
	} else if !slices.Equal(order, []string{"apple_music", "caa"}) && !slices.Equal(order, []string{"caa"}) {
		// Without a configured policy a standalone client may lack Apple.
		return ctx, ErrCoverFrontStale
	}
	return context.WithValue(ctx, frontGuardKey{}, frontGuard{
		mbid: state.ReleaseMBID, version: state.frontVersion, checkpoint: state.frontCheckpoint, policy: state.policyVersion,
		replaceApple: refresh && len(covers) > 0 && covers[0] == "caa",
	}), nil
}

// An unchecked parent may be created by the original reservation itself.
const frontVersionSQL = "CASE WHEN r.front_status IN ('present','absent') OR r.front_error IS NOT NULL THEN r.xmin::text ELSE 'unchecked' END"

// Gallery turns update the same row between deliveries. Compare only front
// evidence across turns, but keep xmin for every individual guarded write.
// The stored SHA-256 is constrained to match the inline bytes.
const frontCheckpointSQL = `encode(sha256(convert_to(jsonb_build_array(
	COALESCE(r.front_status,'unchecked'),r.front_image_id,r.front_image_mime,
	encode(r.front_sha256,'hex'),r.front_mime,r.front_size_bytes,r.front_apple_music_url,
	extract(epoch FROM r.front_checked_at),r.front_error,r.front_absence_providers
)::text,'UTF8')),'hex')`

const frontCASSQL = "(? = '' OR " + frontVersionSQL + " = ?)"

func currentFrontGuard(ctx context.Context) frontGuard {
	guard, _ := ctx.Value(frontGuardKey{}).(frontGuard)
	return guard
}

func guardedFront(ctx context.Context) bool {
	return currentFrontGuard(ctx).version != ""
}

// Settings writers take the exclusive gate, including on the first insert.
// The release read is optimistic. Each front mutation repeats the comparison.
func guardFrontWrite(ctx context.Context, tx bun.Tx, mbid string) error {
	if err := guardMediaWrite(ctx, tx); err != nil {
		return err
	}
	guard := currentFrontGuard(ctx)
	if guard.version == "" {
		return nil
	}
	if guard.mbid != mbid {
		return ErrCoverFrontStale
	}
	if err := lockToolsMoveGateShared(ctx, tx); err != nil {
		return err
	}
	return guard.checkSnapshot(ctx, tx)
}

func (guard frontGuard) checkSnapshot(ctx context.Context, tx bun.Tx) error {
	var policy, version string
	err := tx.NewRaw(`SELECT COALESCE((SELECT xmin::text FROM app_setting WHERE setting_name=?), ''),
		COALESCE((SELECT `+frontVersionSQL+` FROM cover_art_archive_release r WHERE release_mbid=?), 'unchecked')`,
		settings.MediaPolicyKey, guard.mbid).Scan(ctx, &policy, &version)
	if err != nil {
		return err
	}
	if policy != guard.policy || version != guard.version {
		return ErrCoverFrontStale
	}
	return nil
}

func ensureFrontParent(ctx context.Context, db bun.IDB, mbid string) error {
	if version := currentFrontGuard(ctx).version; version != "" && version != "unchecked" {
		return nil
	}
	_, err := db.NewRaw(`INSERT INTO cover_art_archive_release (release_mbid) VALUES (?)
		ON CONFLICT (release_mbid) DO NOTHING`, mbid).Exec(ctx)
	return err
}
