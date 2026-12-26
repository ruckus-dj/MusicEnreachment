//go:build integration

package persistence_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCreateMatchingLocalReleaseAtomicReplayPostgreSQL(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	f := newIncomingMatchFixture(t, ctx, db)
	namesake := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Duo')`,
		namesake, catalogdb.LocalProviderID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	requestID := uuid.New()
	draft := persistence.MatchingLocalCreateIntent{
		ExpectedGroupRevision: f.group.Revision,
		Title:                 "Night",
		Artist:                "Duo",
		Tracks: []persistence.MatchingLocalCreateTrack{
			{FileMemberID: f.memberB, Title: "Dawn", Artists: []string{"Solo, Jr."}},
			{FileMemberID: f.memberA, Title: "Dusk", Artists: []string{"Guest", "Duo"}},
		},
	}

	other := uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`WITH added AS (INSERT INTO incoming_group(id,revision) VALUES (?,?) RETURNING id)
		INSERT INTO incoming_group_member(group_id,variant_id) SELECT id,uuid_send(id) FROM added`, other, other.String())
	exec(`INSERT INTO incoming_matching_generation(group_id,requested_generation,reconciled_generation)
		VALUES (?,1,1),(?,1,1) ON CONFLICT (group_id) DO UPDATE
		SET requested_generation=GREATEST(incoming_matching_generation.requested_generation,1)`, f.group.ID, other)

	state := func() string {
		t.Helper()
		var counts string
		err := db.NewRaw(`SELECT ROW(
			(SELECT count(*) FROM provider_artist), (SELECT count(*) FROM provider_recording),
			(SELECT count(*) FROM provider_release), (SELECT count(*) FROM provider_release_track),
			(SELECT count(*) FROM local_artist), (SELECT count(*) FROM local_recording),
			(SELECT count(*) FROM local_release), (SELECT count(*) FROM local_track),
			(SELECT count(*) FROM release_track), (SELECT count(*) FROM track_source),
			(SELECT count(*) FROM metadata_edition), (SELECT count(*) FROM local_matching_receipt),
			(SELECT count(*) FROM river_job),
			(SELECT jsonb_object_agg(group_id,pending_local_editions) FROM incoming_matching_generation
				WHERE group_id IN (?,?)),
			(SELECT ROW(mode,revision)::text FROM incoming_group_matching_authority WHERE group_id=?)
		)::text`, f.group.ID, other, f.group.ID).Scan(ctx, &counts)
		if err != nil {
			t.Fatal(err)
		}
		return counts
	}
	manualRelease := func(edition uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		err := db.NewRaw(`SELECT e.release_id FROM metadata_edition e
			JOIN provider p ON p.id=e.provider_id AND p.code='local'
			JOIN provider_local_release b ON b.local_release_id=e.release_id AND b.provider_release_id=e.provider_release_id
			JOIN incoming_group_matching_authority a ON a.group_id=? AND a.mode='manual' AND a.revision=1
			JOIN release_track r ON r.release_id=e.release_id
			JOIN track_source s ON s.track_id=r.track_id AND s.decision_method='manual'
			WHERE e.provider_release_id=? AND e.position_id IS NULL AND e.pinned
			GROUP BY e.release_id HAVING array_agg(s.media_variant_id ORDER BY r.position)=ARRAY[?,?]::bytea[]`,
			f.group.ID, edition, f.memberB, f.memberA).Scan(ctx, &id)
		if err != nil {
			t.Fatalf("read manually pinned Local release and ordered sources: %v", err)
		}
		return id
	}
	creator := persistence.MatchingLocalCreator{
		Matching: persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(openScanEnqueueRiver(t, db)),
		Catalog:  persistence.NewLocalProviderRepository(db, local.NewRepository(db)),
	}
	create := func() (persistence.MatchingLocalPreview, error) {
		return creator.CreateMatchingLocalRelease(ctx, f.group.ID, draft, requestID)
	}
	// The receipt is written after M19 registration in the same transaction.
	before := state()
	exec(`ALTER TABLE local_matching_receipt ADD CONSTRAINT fail_m22_receipt CHECK (request_id <> ?)`, requestID)
	var constraint *pgconn.PgError
	if _, err := create(); !errors.As(err, &constraint) || constraint.ConstraintName != "fail_m22_receipt" {
		t.Fatalf("receipt failure = %v", err)
	}
	exec(`ALTER TABLE local_matching_receipt DROP CONSTRAINT fail_m22_receipt`)
	if got := state(); got != before {
		t.Fatalf("failed creation changed state from %s to %s", before, got)
	}
	created, err := create()
	if err != nil || created.LocalReleaseID == nil {
		t.Fatalf("creation = %+v, %v", created, err)
	}
	edition, release := created.ProviderReleaseID, *created.LocalReleaseID
	if got := manualRelease(edition); got != release {
		t.Fatalf("manual release = %s, want %s", got, release)
	}
	var raw string
	if err := db.NewRaw(`SELECT target.pending_local_editions::text
		FROM incoming_matching_generation source, incoming_matching_generation target
		WHERE source.group_id=? AND source.pending_local_editions='{}'::jsonb AND target.group_id=?`,
		f.group.ID, other).Scan(ctx, &raw); err != nil {
		t.Fatalf("read registration with source excluded: %v", err)
	}
	var pending map[string]uuid.UUID
	if err := json.Unmarshal([]byte(raw), &pending); err != nil || len(pending) != 1 || pending[edition.String()] == uuid.Nil {
		t.Fatalf("pending editions for other group = %s, want only %s with revision: %v", raw, edition, err)
	}
	if len(created.ReleaseArtists) != 1 || created.ReleaseArtists[0].ProviderArtistID == namesake || len(created.Tracks) != 2 {
		t.Fatalf("unexpected release artists or tracks: %+v", created)
	}
	credits := created.Tracks[1].RecordingCredits
	if len(credits) != 2 || credits[0].Name != "Guest" || credits[0].JoinPhrase != ", " ||
		credits[1].Name != "Duo" || credits[1].JoinPhrase != "" || credits[1].ProviderArtistID == namesake {
		t.Fatalf("recording credits = %+v", credits)
	}
	committed := state()
	replay, err := create()
	if err != nil || replay.LocalReleaseID == nil || *replay.LocalReleaseID != release || replay.ProviderReleaseID != edition {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	draft.Title = "Changed"
	if _, err := create(); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("changed draft under the same request ID = %v", err)
	}
	if got := state(); got != committed {
		t.Fatalf("retries changed state from %s to %s", committed, got)
	}
}
