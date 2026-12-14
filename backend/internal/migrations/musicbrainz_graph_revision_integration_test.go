//go:build integration

package migrations_test

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzGraphRevisionSparseUpgradeAndWriters(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, providerLayoutRevisionMigration)

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	type graphKey struct {
		EntityKind  string
		ProviderKey string
	}
	type guard struct {
		EntityKind   string
		ProviderKey  string
		Revision     int64
		BaseRevision int64
	}
	read := func() map[graphKey]guard {
		t.Helper()
		var rows []guard
		if err := db.NewRaw(`SELECT entity_kind, provider_key, revision, base_revision
			FROM musicbrainz_graph_revision`).Scan(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		result := make(map[graphKey]guard, len(rows))
		for _, row := range rows {
			result[graphKey{row.EntityKind, row.ProviderKey}] = row
		}
		return result
	}
	key := func(kind string) graphKey { return graphKey{kind, uuid.NewString()} }
	provider, source, artistID, otherArtistID, owner, otherOwner :=
		uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	artist, otherArtist, rekeyedArtist := key("artist"), key("artist"), key("artist")
	old, firstTarget, secondTarget := key("artist"), key("artist"), key("artist")
	release, recording := key("release"), key("recording")
	recordingID := uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'main','','config')`, source, provider)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'artist'),(?,?,?,'other')`,
		artistID, provider, artist.ProviderKey, otherArtistID, provider, otherArtist.ProviderKey)
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'local'),(?,'other')`, owner, otherOwner)

	applyMigrationsThrough(t, db, musicBrainzGraphRevisionMigration)
	before := read()
	if len(before) != 0 {
		t.Fatalf("migration backfilled graph guards: %+v", before)
	}
	assertChanged := func(keys ...graphKey) {
		t.Helper()
		after := read()
		unaffected := maps.Clone(after)
		for _, key := range keys {
			if after[key].Revision <= before[key].Revision || after[key].BaseRevision != before[key].Revision {
				t.Errorf("guard %v: before %+v, after %+v", key, before[key], after[key])
			}
			delete(unaffected, key)
			delete(before, key)
		}
		if !maps.Equal(before, unaffected) {
			t.Errorf("unaffected guards changed: before %+v, after %+v", before, unaffected)
		}
		before = after
	}

	exec(`UPDATE provider_artist SET name='updated',metadata='{"updated":true}',provider_key=provider_key`)
	assertChanged()
	exec(`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method) VALUES (?,?,?,'manual')`, provider, artistID, owner)
	assertChanged(artist)
	exec(`UPDATE provider_local_artist SET local_artist_id=? WHERE provider_artist_id=?`, otherOwner, artistID)
	assertChanged(artist)
	exec(`UPDATE provider_local_artist SET provider_artist_id=? WHERE provider_artist_id=?`, otherArtistID, artistID)
	assertChanged(artist, otherArtist)
	// The witness cascades from the registry rekey, but is not a second owner edit.
	last := max(before[artist].Revision, before[otherArtist].Revision)
	exec(`UPDATE provider_artist SET provider_key=? WHERE id=?`, rekeyedArtist.ProviderKey, otherArtistID)
	assertChanged(otherArtist, rekeyedArtist)
	if got := max(before[otherArtist].Revision, before[rekeyedArtist].Revision); got != last+2 {
		t.Fatalf("registry rekey used %d revisions, want 2", got-last)
	}
	exec(`UPDATE provider_local_artist SET method='automatic',policy_version='1' WHERE provider_artist_id=?`, otherArtistID)
	assertChanged()
	exec(`DELETE FROM provider_local_artist WHERE provider_artist_id=?`, otherArtistID)
	assertChanged(rekeyedArtist)

	exec(`INSERT INTO musicbrainz_accepted_alias(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,
		provider_source_id,configuration_identity,issue_fetch_order) VALUES (?,'artist',?,?,?,?,'config',1)`,
		provider, old.ProviderKey, firstTarget.ProviderKey, firstTarget.ProviderKey, source)
	assertChanged(old, firstTarget)
	exec(`UPDATE musicbrainz_accepted_alias SET target_mbid=target_mbid,issue_fetch_order=2`)
	assertChanged()
	last = max(before[old].Revision, before[firstTarget].Revision)
	exec(`UPDATE musicbrainz_accepted_alias SET target_mbid=?`, secondTarget.ProviderKey)
	assertChanged(old, firstTarget, secondTarget)
	if got := max(before[old].Revision, before[firstTarget].Revision, before[secondTarget].Revision); got != last+3 {
		t.Fatalf("alias retarget used %d revisions, want 3", got-last)
	}
	exec(`DELETE FROM musicbrainz_accepted_alias WHERE old_mbid=?`, old.ProviderKey)
	assertChanged(old, secondTarget)

	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'recording')`,
		recordingID, provider, recording.ProviderKey)
	assertChanged(recording)
	exec(`INSERT INTO musicbrainz_manual_entity_receipt(preview_digest,provider_id,entity_kind,old_provider_entity_id,intent)
		VALUES (repeat('a',64),?,'artist',?,'{}')`, provider, artistID)
	assertChanged(artist)
	exec(`UPDATE musicbrainz_manual_entity_receipt SET entity_kind='recording',old_provider_entity_id=?`, recordingID)
	assertChanged(artist, recording)
	exec(`DELETE FROM musicbrainz_manual_entity_receipt`)
	assertChanged(recording)
	exec(`INSERT INTO musicbrainz_manual_release_receipt(request_id,provider_id,source_id,configuration_identity,
		local_release_id,retired_mbid,target_mbid,preview_digest,intent)
		VALUES (?,?,?,'config',?,?,?,repeat('b',64),'{}')`,
		uuid.New(), provider, source, uuid.New(), release.ProviderKey, uuid.New())
	assertChanged(release)
	exec(`DELETE FROM provider_source WHERE id=?`, source)
	assertChanged(release)
	releaseID := uuid.New()
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'release')`,
		releaseID, provider, release.ProviderKey)
	assertChanged(release)
	exec(`UPDATE provider_release SET id=? WHERE id=?`, uuid.New(), releaseID)
	assertChanged(release)
	exec(`DELETE FROM provider_release`)
	assertChanged(release)

	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{musicBrainzGraphRevisionMigration}, "rolled back")
	exec(`UPDATE provider_artist SET provider_key=? WHERE id=?`, uuid.NewString(), artistID)
	applyMigrationsThrough(t, db, musicBrainzGraphRevisionMigration)
	if rows := read(); len(rows) != 0 {
		t.Fatalf("reapply backfilled graph guards: %+v", rows)
	}
}

func TestMusicBrainzGraphRevisionConcurrentWriter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{name: "absent guard"},
		{name: "existing guard", existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testpostgres.Open(t)
			applyMigrationsThrough(t, db, musicBrainzGraphRevisionMigration)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			provider, source, retired := uuid.New(), uuid.New(), uuid.NewString()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			read := func() (revision, base int64) {
				t.Helper()
				err := db.NewRaw(`SELECT revision,base_revision FROM musicbrainz_graph_revision
					WHERE provider_id=? AND entity_kind='release' AND provider_key=?`, provider, retired).Scan(ctx, &revision, &base)
				if err != nil {
					t.Fatal(err)
				}
				return revision, base
			}
			exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
			exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,'main','','config')`, source, provider)
			const register = `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?, ?, ?, 'release')`
			var observed int64
			if tc.existing {
				exec(register, uuid.New(), provider, retired)
				exec(`DELETE FROM provider_release`)
				observed, _ = read()
			}

			writer, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			var pid int
			if err := writer.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
				t.Fatal(err)
			}
			// Two rows in one statement touch the same guard. The second call
			// may observe the old revision, but must preserve the original base.
			if _, err := writer.ExecContext(ctx, `INSERT INTO musicbrainz_manual_release_receipt(request_id,provider_id,source_id,
				configuration_identity,local_release_id,retired_mbid,target_mbid,preview_digest,intent)
				VALUES (?,?,?,'config',?,?,?,repeat('a',64),'{}'),(?,?,?,'config',?,?,?,repeat('b',64),'{}')`,
				uuid.New(), provider, source, uuid.New(), retired, uuid.New(),
				uuid.New(), provider, source, uuid.New(), retired, uuid.New()); err != nil {
				t.Fatal(err)
			}
			id := uuid.New()
			result := make(chan error, 1)
			go func() {
				_, err := db.ExecContext(ctx, register, id, provider, retired)
				result <- err
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waiting bool
				if err := db.NewRaw(`SELECT EXISTS (
					SELECT FROM pg_stat_activity WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))
				)`, pid).Scan(ctx, &waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case err := <-result:
					t.Fatalf("expected registry write to wait, got %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-ticker.C:
				}
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				assertTrackEditionSQLState(t, err, "40001")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var registries int
			if err := db.NewRaw(`SELECT count(*) FROM provider_release WHERE id=?`, id).Scan(ctx, &registries); err != nil || registries != 0 {
				t.Fatalf("losing registry write persisted: count %d, error %v", registries, err)
			}
			winner, base := read()
			if winner <= observed || base != observed {
				t.Fatalf("winner revision/base = %d/%d; want advancement from %d", winner, base, observed)
			}
			exec(register, id, provider, retired)
			if revision, base := read(); revision <= winner || base != winner {
				t.Fatalf("retry revision/base = %d/%d; want advancement from %d", revision, base, winner)
			}
		})
	}
}
