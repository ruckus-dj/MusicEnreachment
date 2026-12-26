//go:build integration

package persistence

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// PostgreSQL owns the link/evidence join, atomic River admission and the
// conditional write that fences a late traversal of the same group.
func TestMusicBrainzGroupAdmissionPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	cache, source := seedMusicBrainzMergeSource(t, ctx, db)
	exec := musicBrainzMergeTestExec(t, ctx, db)
	group, bound, added := uuid.NewString(), uuid.NewString(), uuid.NewString()
	release := uuid.New()
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Compilation')`, release, source.ProviderID, bound)
	exec(`INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at,fields,field_evidence)
		VALUES (?,?,'release',?,1,1,1,now(),?::jsonb,'{"release-group":{}}')`,
		source.ID, source.ProviderID, bound, `{"release-group":{"id":"`+group+`","secondary-types":["Compilation"]}}`)
	client := new(libraryProviderRefreshInserter)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	enqueue := func() error {
		return cache.EnqueueDueGroups(ctx, client, source.ID, source.ConfigurationIdentity, now, cutoff)
	}
	if err := enqueue(); err != nil || client.jobID != 0 {
		t.Fatalf("unbound group admitted: %d, %v", client.jobID, err)
	}
	exec(testpostgres.ManualBindingSQL("release", 1), source.ProviderID, release, seedReleaseCoverRelease(t, db, ctx))
	client.failAfterInsert = true
	if err := enqueue(); err == nil {
		t.Fatal("expected admission failure")
	}
	var clean bool
	if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM provider_release_group_list)
		AND NOT EXISTS (SELECT FROM river_job WHERE id=?)`, client.jobID).Scan(ctx, &clean); err != nil || !clean {
		t.Fatalf("admission rollback: %v, %v", clean, err)
	}
	client.failAfterInsert = false
	client.jobID = 0
	if err := enqueue(); err != nil || client.jobID == 0 {
		t.Fatalf("admission retry: %d, %v", client.jobID, err)
	}
	// A terminal failure must not cause another full walk every minute.
	failed := client.jobID
	exec(`UPDATE river_job SET state='discarded',finalized_at=? WHERE id=?`, now, failed)
	now = now.Add(musicBrainzTTLFailurePause - time.Microsecond)
	if err := enqueue(); err != nil || client.jobID != failed {
		t.Fatalf("admitted during cooldown: %d, %v", client.jobID, err)
	}
	now = now.Add(time.Microsecond)
	if err := enqueue(); err != nil || client.jobID == failed {
		t.Fatalf("retry after cooldown: %d, %v", client.jobID, err)
	}
	args := MusicBrainzGroupArgs{SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, GroupMBID: group}
	previous, due, err := cache.GroupDue(ctx, args, cutoff)
	if err != nil || !due || !previous.IsZero() {
		t.Fatalf("initial list: %v, %v, %v", previous, due, err)
	}
	keys := []string{bound, added}
	slices.Sort(keys)
	if err := cache.SaveGroupList(ctx, args, previous, now, keys); err != nil {
		t.Fatal(err)
	}
	if err := cache.SaveGroupList(ctx, args, previous, now.Add(time.Hour), []string{}); err != nil {
		t.Fatal(err)
	}
	verified := now.Add(24 * time.Hour)
	if err := cache.SaveGroupList(ctx, args, now, verified, keys); err != nil {
		t.Fatal(err)
	}
	var intact bool
	if err := db.NewRaw(`SELECT last_verified_at=? AND content_revision=1 AND jsonb_array_length(release_mbids)=2
		AND pending_release_mbids=jsonb_build_array(?::text) FROM provider_release_group_list WHERE group_mbid=?`,
		verified, added, group).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("stale or identical completion changed membership or pending candidates: %v, %v", intact, err)
	}
}
