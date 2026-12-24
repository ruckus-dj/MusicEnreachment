//go:build integration

package persistence

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestRegisterSourceProbeCacheChecksAssociation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	digest := make([]byte, 32)
	digest[0] = 50
	insertFingerprintDigestVariant(t, ctx, db, digest)
	const banner = "ffprobe version 7.1"
	insertProbe := func(size uint, sha []byte) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO media_probe_result(id,source_sha256,size_bytes,analysis_policy_version,ffprobe_version,
			ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count)
			VALUES (?,?,?,1,?,'{}','{}',now(),?,1)`, id, sha, size, banner, uuid.New()); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// A mismatched result must be rejected even when the cache key already
	// exists. A conflict is not permission to skip association validation.
	validResult := insertProbe(1, digest)
	if err := registerSourceProbeCache(ctx, db, digest, validResult); err != nil {
		t.Fatal(err)
	}
	if err := registerSourceProbeCache(ctx, db, digest, insertProbe(2, digest)); err == nil || !strings.Contains(err.Error(), "does not match digest size") {
		t.Fatalf("register wrong-sized probe at the same cache key: %v", err)
	}
	other := make([]byte, 32)
	other[0] = 51
	insertFingerprintDigestVariant(t, ctx, db, other)
	foreign := insertProbe(1, other)
	if err := registerSourceProbeCache(ctx, db, digest, foreign); err == nil {
		t.Fatal("cache accepted probe from another digest")
	}
	if _, err := db.ExecContext(ctx, `UPDATE media_probe_cache SET result_id=? WHERE result_id=?`, foreign, validResult); err == nil || !strings.Contains(err.Error(), "media_probe_cache_result_id_fkey") {
		t.Fatalf("cross-digest cache association: %v", err)
	}
	selected, hit, err := NewSourceInventoryRepository(db).LookupSourceProbe(ctx, [32]byte(digest), banner, 1)
	if err != nil || !hit || selected == nil || selected.ID != validResult {
		t.Fatalf("look up probe after rejected association: %v, hit %t, %v", selected, hit, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE media_probe_cache SET ffprobe_version_sha256=? WHERE result_id=?`, digest, validResult); err == nil ||
		!strings.Contains(err.Error(), "media_probe_cache_ffprobe_version_hash_check") {
		t.Fatalf("rewrite banner hash: %v, want check constraint violation", err)
	}
}
