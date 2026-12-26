//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type dataChangePayload struct {
	Scope string `json:"scope"`
	ID    string `json:"id,omitempty"`
}

type dataChangeListener struct {
	ctx  context.Context
	conn *pgx.Conn
}

func newDataChangeListener(t *testing.T, db *bun.DB) *dataChangeListener {
	t.Helper()
	ctx := t.Context()
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatalf("parse data change listener config: %v", err)
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect data change listener: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{DataChangeChannel}.Sanitize()); err != nil {
		t.Fatalf("listen for data changes: %v", err)
	}
	return &dataChangeListener{ctx: ctx, conn: conn}
}

func (listener *dataChangeListener) next(t *testing.T, timeout time.Duration) (dataChangePayload, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(listener.ctx, timeout)
	defer cancel()
	notification, err := listener.conn.WaitForNotification(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return dataChangePayload{}, false
		}
		t.Fatalf("wait for data change: %v", err)
	}
	return decodeDataChange(t, notification.Payload), true
}

func decodeDataChange(t *testing.T, raw string) dataChangePayload {
	t.Helper()
	var payload dataChangePayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode data change %q: %v", raw, err)
	}
	return payload
}

func (listener *dataChangeListener) read(t *testing.T, count int, timeout time.Duration) []dataChangePayload {
	t.Helper()
	deadline := time.Now().Add(timeout)
	payloads := make([]dataChangePayload, 0, count)
	for len(payloads) < count {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		payload, ok := listener.next(t, remaining)
		if !ok {
			break
		}
		payloads = append(payloads, payload)
	}
	return payloads
}

func (listener *dataChangeListener) expect(t *testing.T, want ...dataChangePayload) {
	t.Helper()
	got := listener.read(t, len(want), 3*time.Second)
	got = append(got, listener.read(t, 1024, 200*time.Millisecond)...)
	if !sameDataChanges(got, want) {
		t.Fatalf("data changes = %#v; want %#v", got, want)
	}
}

func (listener *dataChangeListener) expectNone(t *testing.T) {
	t.Helper()
	if got := listener.read(t, 1024, 250*time.Millisecond); len(got) != 0 {
		t.Fatalf("unexpected data changes: %#v", got)
	}
}

// Only use after synchronous writes finish. PostgreSQL delivers notifications
// in commit order, so a separate autocommit bounds the batch on the listener.
func (listener *dataChangeListener) expectCommitted(t *testing.T, db *bun.DB, want ...dataChangePayload) {
	t.Helper()
	marker := "data-change-end:" + uuid.NewString()
	ctx, cancel := context.WithTimeout(listener.ctx, 3*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "SELECT pg_notify(?, ?)", DataChangeChannel, marker); err != nil {
		t.Fatalf("commit data change marker: %v", err)
	}
	got := listener.readThrough(t, marker)
	if !sameDataChanges(got, want) {
		t.Fatalf("data changes before marker = %#v; want %#v", got, want)
	}
}

func (listener *dataChangeListener) readThrough(t *testing.T, marker string) []dataChangePayload {
	t.Helper()
	ctx, cancel := context.WithTimeout(listener.ctx, 3*time.Second)
	defer cancel()
	var got []dataChangePayload
	for {
		n, err := listener.conn.WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("wait for data change marker: %v", err)
		}
		if n.Channel != DataChangeChannel {
			t.Fatalf("unexpected notification channel %q", n.Channel)
		}
		if n.Payload == marker {
			return got
		}
		got = append(got, decodeDataChange(t, n.Payload))
		if len(got) > 1024 {
			t.Fatal("data change marker not seen within 1024 notifications")
		}
	}
}

func sameDataChanges(got, want []dataChangePayload) bool {
	sortDataChanges(got)
	sortDataChanges(want)
	return reflect.DeepEqual(got, want)
}

func sortDataChanges(payloads []dataChangePayload) {
	sort.Slice(payloads, func(left, right int) bool {
		if payloads[left].Scope != payloads[right].Scope {
			return payloads[left].Scope < payloads[right].Scope
		}
		return payloads[left].ID < payloads[right].ID
	})
}

func libraryListChange() dataChangePayload   { return dataChangePayload{Scope: "library-list"} }
func incomingListChange() dataChangePayload  { return dataChangePayload{Scope: "incoming-list"} }
func incomingCountChange() dataChangePayload { return dataChangePayload{Scope: "incoming-count"} }
func artistChange(id uuid.UUID) dataChangePayload {
	return dataChangePayload{Scope: "library-artist", ID: id.String()}
}
func releaseChange(id uuid.UUID) dataChangePayload {
	return dataChangePayload{Scope: "library-release", ID: id.String()}
}
func incomingGroupChange(id uuid.UUID) dataChangePayload {
	return dataChangePayload{Scope: "incoming-group", ID: id.String()}
}

func TestDataChangeLibraryScopesCommitDedupeAndRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()

	artistID, releaseID, trackID, positionID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := writeLocalLibraryOwner(ctx, tx, "artist", `INSERT INTO local_artist(id,name) VALUES (?,?)`, artistID, "Artist"); err != nil {
			return err
		}
		if err := insertLocalCatalogOwner(ctx, tx, "local_release", releaseID, `INSERT INTO local_release(id,title) VALUES (?,?)`, releaseID, "Release"); err != nil {
			return err
		}
		if err := writeLocalLibraryCredit(ctx, tx, "release_id", `INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,?)`, releaseID, artistID, "Artist"); err != nil {
			return err
		}
		if err := writeLocalLibraryMedium(ctx, tx, `INSERT INTO release_medium(id,release_id,medium) VALUES (?,?,0)`, uuid.New(), releaseID); err != nil {
			return err
		}
		if err := insertLocalCatalogOwner(ctx, tx, "local_track", trackID, `INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track"); err != nil {
			return err
		}
		if _, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `INSERT INTO release_track(id,release_id,position,track_id,medium) VALUES (?,?,0,?,0)`, positionID, releaseID, trackID); err != nil {
			return err
		}
		if err := writeLocalLibraryCredit(ctx, tx, "track_id", `INSERT INTO track_artist(track_id,position,artist_id,name) VALUES (?,0,?,?)`, trackID, artistID, "Artist"); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("insert library fixture: %v", err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID), releaseChange(releaseID))

	// Verify CURRENT and cover changes independently of catalog creation.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
			VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'track.flac','{}'::jsonb,'{}'::jsonb,'{}'::jsonb,'{}'::jsonb,1,now())`, positionID, uuid.New(), uuid.New()).Exec(ctx); err != nil {
			return err
		}
		return advancePublicationCurrent(ctx, tx, positionID)
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID), releaseChange(releaseID))
	if err := ensureReleaseCoverRow(ctx, db, releaseID); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID), releaseChange(releaseID))

	// A rolled-back mutation must not notify.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLocalLibraryOwner(ctx, tx, "artist", `UPDATE local_artist SET name='Rolled back' WHERE id=?`, artistID); err != nil {
		t.Fatal(err)
	}
	listener.expectNone(t)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)

	// A timestamp-only update is not a visible data change.
	if err := writeLocalLibraryOwner(ctx, db, "artist", `UPDATE local_artist SET updated_at=clock_timestamp() WHERE id=?`, artistID); err != nil {
		t.Fatal(err)
	}
	if err := ensureReleaseCoverRow(ctx, db, releaseID); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)

	// Two identical row changes in one transaction collapse to one wake-up.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := writeLocalLibraryOwner(ctx, tx, "artist", `UPDATE local_artist SET name='First' WHERE id=?`, artistID); err != nil {
			return err
		}
		return writeLocalLibraryOwner(ctx, tx, "artist", `UPDATE local_artist SET name='Second' WHERE id=?`, artistID)
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID))

	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return upsertMatchingReleaseMedium(ctx, tx, releaseID, 0, "Disc", "CD")
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, artistChange(artistID), releaseChange(releaseID))
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return upsertMatchingReleaseMedium(ctx, tx, releaseID, 0, "Ignored", "Ignored")
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)

	// Removing a release credit still wakes the removed artist.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return writeLocalLibraryCredit(ctx, tx, "release_id", `DELETE FROM release_artist WHERE release_id=?`, releaseID)
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID), releaseChange(releaseID))
}

func TestDataChangeLibraryPositionWakesSharedRecordingReleases(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	recordingID, releaseID, otherReleaseID, positionID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := insertLocalCatalogOwner(ctx, tx, "local_recording", recordingID, `INSERT INTO local_recording(id,title) VALUES (?,'Recording')`, recordingID); err != nil {
			return err
		}
		for i, id := range []uuid.UUID{releaseID, otherReleaseID} {
			trackID, posID := uuid.New(), positionID
			if i != 0 {
				posID = uuid.New()
			}
			if err := insertLocalCatalogOwner(ctx, tx, "local_release", id, `INSERT INTO local_release(id,title) VALUES (?,'Release')`, id); err != nil {
				return err
			}
			if err := upsertMatchingReleaseMedium(ctx, tx, id, 0, "", ""); err != nil {
				return err
			}
			if err := insertLocalCatalogOwner(ctx, tx, "local_track", trackID, `INSERT INTO local_track(id,title) VALUES (?,'Track')`, trackID); err != nil {
				return err
			}
			if _, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `INSERT INTO release_track(id,release_id,track_id,recording_id,position) VALUES (?,?,?,?,0)`, posID, id, trackID, recordingID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	listener := newDataChangeListener(t, db)
	envelope := librarymetadata.Envelope{
		Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition,
		Desired: map[string]librarymetadata.FieldValue{},
	}
	if _, err := NewLibraryRepository(db).UpdateMetadata(ctx, librarymetadata.ScopePosition, releaseID, positionID, 1, envelope, nil); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), releaseChange(releaseID), releaseChange(otherReleaseID))

	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `UPDATE release_track SET recording_id=NULL WHERE id=?`, positionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), releaseChange(releaseID), releaseChange(otherReleaseID))

	// Repeating the same position write produces no notification.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `UPDATE release_track SET recording_id=NULL WHERE id=?`, positionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)
}

func TestDataChangeVisibleSettings(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	for _, name := range []string{"output_directory", "musicbrainz_mode", "musicbrainz_base_url", "musicbrainz_config_identity"} {
		write := func(ctx context.Context, tx bun.Tx) error {
			return writeMusicBrainzAwareSetting(ctx, tx, name, "first")
		}
		if err := db.RunInTx(ctx, nil, write); err != nil {
			t.Fatal(err)
		}
		listener.expectCommitted(t, db, libraryListChange())
		if err := db.RunInTx(ctx, nil, write); err != nil {
			t.Fatal(err)
		}
		listener.expectCommitted(t, db)
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return setRuntimeValuesSQL(ctx, tx.Tx, map[string]string{name: "second"})
		}); err != nil {
			t.Fatal(err)
		}
		listener.expectCommitted(t, db, libraryListChange())
	}
	settings := NewSettingsRepository(db)
	if err := settings.Delete(ctx, "output_directory"); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange())
	if err := settings.Delete(ctx, "output_directory"); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)
}

func TestDataChangeIncomingGroupingRebuildAvoidsNoOp(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	repository := NewIncomingGroupingRepository(db)
	ctx := t.Context()
	mtime := time.Date(2026, time.December, 2, 12, 0, 0, 123456000, time.UTC)
	memberID := domain.ProvisionalMember(uuid.New())
	group := IncomingGroupingGroup{
		ID: uuid.New(), Manual: true, Revision: "r1",
		Members: []domain.IncomingMemberID{memberID},
		Locations: []IncomingGroupingMemberLocation{{
			VariantID: memberID, RootID: uuid.New(), WorkID: uuid.New(), LocationID: uuid.New(),
			ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
			SizeBytes: 1, Mtime: mtime,
		}},
	}
	compute := func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return []IncomingGroupingGroup{group}, nil
	}
	if err := repository.Refresh(ctx, compute); err != nil {
		t.Fatalf("initial grouping refresh: %v", err)
	}
	listener.expectCommitted(t, db, incomingGroupChange(group.ID), incomingListChange(), incomingCountChange())

	// The grouping epoch advances on every pass. An unchanged projection wakes
	// only the list so draft fences are refreshed; groups and count are not
	// rescanned, even if a different work now handles the same file.
	group.Locations[0].WorkID = uuid.New()
	if err := repository.Refresh(ctx, compute); err != nil {
		t.Fatalf("no-op grouping refresh: %v", err)
	}
	listener.expectCommitted(t, db, incomingListChange())

	group.Locations[0].Mtime = mtime.Add(time.Microsecond)
	if err := repository.Refresh(ctx, compute); err != nil {
		t.Fatalf("changed file version refresh: %v", err)
	}
	listener.expectCommitted(t, db, incomingGroupChange(group.ID), incomingListChange(), incomingCountChange())

	changed := group
	changed.Revision = "r2"
	if err := repository.Refresh(ctx, func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return []IncomingGroupingGroup{changed}, nil
	}); err != nil {
		t.Fatalf("changed grouping refresh: %v", err)
	}
	listener.expectCommitted(t, db, incomingGroupChange(group.ID), incomingListChange(), incomingCountChange())

	if err := repository.Refresh(ctx, func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return []IncomingGroupingGroup{}, nil
	}); err != nil {
		t.Fatalf("removed grouping refresh: %v", err)
	}
	listener.expectCommitted(t, db, incomingGroupChange(group.ID), incomingListChange(), incomingCountChange())
}

func TestDataChangeIncomingFirstAndLastTrackSourceLink(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	mtime := time.Now().UTC().Truncate(time.Microsecond)
	rootID, locationID, variantID, workID, groupID := uuid.New(), uuid.New(), domain.MediaVariantID{1}, uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,1,now(),'sha256')`, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			VALUES (?,?,?,?,?,1,'audio',?)`, locationID, rootID, "track.flac", 1, mtime, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, workID, locationID, rootID, "/music", "/music", "track.flac", 1, mtime, uuid.New(), locationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, workID, variantID).Exec(ctx); err != nil {
			return err
		}
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []domain.IncomingMemberID{domain.MediaMember(variantID)},
			Locations: []IncomingGroupingMemberLocation{{
				VariantID: domain.MediaMember(variantID), RootID: rootID, WorkID: workID, LocationID: locationID,
				ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
				SizeBytes: 1, Mtime: mtime,
			}},
		})
	}); err != nil {
		t.Fatalf("insert incoming fixture: %v", err)
	}
	listener.expectCommitted(t, db, incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	trackOne, trackTwo := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, trackID := range []uuid.UUID{trackOne, trackTwo} {
			if err := insertLocalCatalogOwner(ctx, tx, "local_track", trackID, `INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("insert local tracks: %v", err)
	}
	listener.expectCommitted(t, db, libraryListChange())

	insertLink := func(trackID uuid.UUID) {
		t.Helper()
		if _, err := trackSourceWrite(db, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
			VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), trackID, variantID).Exec(ctx); err != nil {
			t.Fatalf("insert track source: %v", err)
		}
	}
	insertLink(trackOne)
	listener.expectCommitted(t, db, libraryListChange(), incomingGroupChange(groupID), incomingListChange(), incomingCountChange())
	// A second link to the same media variant does not change dormancy.
	insertLink(trackTwo)
	listener.expectCommitted(t, db, libraryListChange())
	// Both statements see two committed links. The second commit must
	// nevertheless report the transition back to a visible member.
	first, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	const unlink = `DELETE FROM track_source WHERE track_id=? AND media_variant_id=?`
	if _, err := trackSourceWrite(first, unlink, trackOne, variantID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := trackSourceWrite(db, unlink, trackTwo, variantID).Exec(ctx)
		done <- err
	}()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), libraryListChange(), incomingGroupChange(groupID), incomingListChange(), incomingCountChange())
}

func TestDataChangeIncomingEvaluationAndAuthorityAreDetailOnly(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	groupID := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []domain.IncomingMemberID{domain.ProvisionalMember(uuid.New())},
		})
	}); err != nil {
		t.Fatalf("insert incoming group: %v", err)
	}
	listener.expectCommitted(t, db, incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	providerID, sourceID := uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, providerID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'musicbrainz','https://example.test','identity')`, sourceID, providerID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	publication := currentMatchingPublication{
		kind: "artist_current_v1", order: 1, evidence: json.RawMessage(`{}`),
		artistWitness: json.RawMessage(`{"recovery":false,"release_ids":[],"active_group_revision":"group-1",
			"target_sha256":"0000000000000000000000000000000000000000000000000000000000000000",
			"effective_graph_sha256":"0000000000000000000000000000000000000000000000000000000000000000"}`),
		live: CurrentArtistCalculationInput{
			GroupID: groupID, GroupRevision: "group-1",
			Witness: CurrentArtistInputV1{ActiveGroupRevision: "group-1"},
			Projection: ProviderMatchingSnapshot{Source: ProviderSource{
				ID: sourceID, ProviderID: providerID, ConfigurationIdentity: "identity",
				Namespace: "musicbrainz", Endpoint: "https://example.test",
			}},
		},
	}
	runID := uuid.New()
	for _, revision := range []string{"eval-1", "eval-2"} {
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistCurrentMatchingResult(ctx, tx, runID, revision, publication)
		}); err != nil {
			t.Fatalf("publish evaluation: %v", err)
		}
		listener.expectCommitted(t, db, incomingGroupChange(groupID))
	}

	for i := range 2 {
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := promoteIncomingGroupMatchingManual(ctx, tx, groupID)
			return err
		}); err != nil {
			t.Fatalf("promote matching authority: %v", err)
		}
		if i == 0 {
			listener.expectCommitted(t, db, incomingGroupChange(groupID))
		} else {
			listener.expectCommitted(t, db)
		}
	}
}

func TestDataChangeProviderDiscographyAndNoOpRescan(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	providerID, artistID, providerArtistID, sourceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	artistMBID := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,?)`, artistID, "Artist").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, providerID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,?)`,
			providerArtistID, providerID, artistMBID.String(), "Artist").Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
			VALUES (?,?,'musicbrainz','https://example.test','identity')`, sourceID, providerID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener := newDataChangeListener(t, db)
	bind := func(ctx context.Context, tx bun.Tx) error {
		return insertMatchingBinding(ctx, tx, "artist", providerID, providerArtistID, artistID, "manual", nil)
	}
	rollback := errors.New("roll back artist binding")
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := bind(ctx, tx); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("roll back binding: %v", err)
	}
	listener.expectCommitted(t, db)
	if err := db.RunInTx(ctx, nil, bind); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID))

	save := func(keys ...string) error {
		hints := make([]ArtistDiscographyReleaseHint, len(keys))
		for i, key := range keys {
			hints[i].ReleaseID = key
		}
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := saveDiscographyMembership(ctx, tx, ArtistDiscographyCompletion{ProviderSourceID: sourceID, ProviderID: providerID, ConfigurationIdentity: "identity", ReleaseCount: len(keys)}, artistMBID, append([]string{}, keys...), hints)
			return err
		})
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID))
	if err := save(); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)
	const first = "00000000-0000-0000-0000-000000000001"
	const second = "00000000-0000-0000-0000-000000000002"
	for _, keys := range [][]string{{second, first}, {first, first}, {"invalid"}} {
		if err := save(keys...); err == nil {
			t.Fatalf("accepted invalid membership %v", keys)
		}
	}
	listener.expectCommitted(t, db)
	if err := save(first); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID))

	ticket := ProviderRefreshTicket{ProviderSourceID: sourceID, ProviderID: providerID, FetchOrder: 1}
	entity := ProviderSourceEntity{Kind: "artist", ProviderKey: artistMBID.String(), Name: "Artist", Authority: 1, Complete: true}
	if err := applyDataChangeProviderEntity(t, db, ticket, entity); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID))

	// Recording successful-check metadata does not change library views.
	ticket.CacheKey = "artist-lookup:" + artistMBID.String()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return recordProviderContent(ctx, tx, ticket, entity, providerContentDecision{Changed: true}, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)

	// Replaying the same projection is not a visible change.
	if err := applyDataChangeProviderEntity(t, db, ticket, entity); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)

	ticket.FetchOrder++
	entity.Name = "Renamed"
	if err := applyDataChangeProviderEntity(t, db, ticket, entity); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID))
}

func applyDataChangeProviderEntity(t *testing.T, db *bun.DB, ticket ProviderRefreshTicket, entity ProviderSourceEntity) error {
	t.Helper()
	return db.RunInTx(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := applyProviderSourceGraph(ctx, tx, ticket, ProviderGraph{Entities: []ProviderSourceEntity{entity}}, &musicBrainzGraphCapture{})
		return err
	})
}

func TestDataChangeIncomingMetadataEncodingIsGroupDetail(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	mtime := time.Now().UTC().Truncate(time.Microsecond)
	rootID, locationID, workID, groupID, resultID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	memberID := domain.ProvisionalMember(uuid.New())
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status)
			VALUES (?,?,?,?,?,1,'not_analyzed')`, locationID, rootID, "track.flac", 1, mtime).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, workID, locationID, rootID, "/music", "/music", "track.flac", 1, mtime, uuid.New(), locationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO media_metadata_result(id,observed_tags,provenance,observed_at,winning_result_id,applied_operation_id)
			VALUES (?,'{}'::jsonb,'{}'::jsonb,now(),?,?)`, resultID, uuid.New(), uuid.New()).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_step(work_id,step,state,step_attempt,success_reuse_origin,success_metadata_result_id)
			VALUES (?,'metadata','succeeded',1,'executed',?)`, workID, resultID).Exec(ctx); err != nil {
			return err
		}
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []domain.IncomingMemberID{memberID},
			Locations: []IncomingGroupingMemberLocation{{
				VariantID: memberID, RootID: rootID, WorkID: workID, LocationID: locationID,
				ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
				SizeBytes: 1, Mtime: mtime,
			}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	for _, statement := range []string{
		`UPDATE media_metadata_result SET tag_encoding='{"encoding":"cp1251"}'::jsonb WHERE id=?`,
		`UPDATE media_metadata_result SET observed_tags='{"title":["Renamed"]}'::jsonb WHERE id=?`,
	} {
		for i := range 2 {
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return updateIncomingMetadataResult(ctx, tx, statement, resultID)
			}); err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				listener.expectCommitted(t, db, incomingGroupChange(groupID), incomingListChange())
			} else {
				listener.expectCommitted(t, db)
			}
		}
	}
}

func TestDataChangeIncomingIdentityRemovalUsesOldWork(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	mtime := time.Now().UTC().Truncate(time.Microsecond)
	rootID, locationID, variantID, workID, groupID, trackID := uuid.New(), uuid.New(), domain.MediaVariantID{1}, uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,1,now(),'sha256')`, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			VALUES (?,?,?,?,?,1,'audio',?)`, locationID, rootID, "track.flac", 1, mtime, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, workID, locationID, rootID, "/music", "/music", "track.flac", 1, mtime, uuid.New(), locationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, workID, variantID).Exec(ctx); err != nil {
			return err
		}
		if err := insertLocalCatalogOwner(ctx, tx, "local_track", trackID, `INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track"); err != nil {
			return err
		}
		if _, err := trackSourceWrite(tx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
			VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), trackID, variantID).Exec(ctx); err != nil {
			return err
		}
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []domain.IncomingMemberID{domain.MediaMember(variantID)},
			Locations: []IncomingGroupingMemberLocation{{
				VariantID: domain.MediaMember(variantID), RootID: rootID, WorkID: workID, LocationID: locationID,
				ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
				SizeBytes: 1, Mtime: mtime,
			}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	// Compare only the business facts. The complete control also observes
	// work and execution, which must change in this scenario.
	controlFactFor := func(kind string) controlFact {
		t.Helper()
		control, err := ReadMatchingControl(ctx, db)
		if err != nil || control.Count(kind) != 1 {
			t.Fatalf("read %s control: count %d, error %v", kind, control.Count(kind), err)
		}
		for fact := range control.facts {
			if fact.kind == kind {
				return fact
			}
		}
		t.Fatal("missing matching control fact")
		return controlFact{}
	}
	locationFact, assignmentFact := controlFactFor("location"), controlFactFor("assignment")

	rollback := errors.New("roll back identity removal")
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := deleteSourceWorkVariantIdentities(ctx, tx, []uuid.UUID{workID}); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("roll back source identity removal: %v", err)
	}
	listener.expectCommitted(t, db)

	// After deletion the identity is gone, but the old work's saved group
	// still needs the transactional wake.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return deleteSourceWorkVariantIdentities(ctx, tx, []uuid.UUID{workID})
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, incomingGroupChange(groupID), incomingListChange(), incomingCountChange())
	// A replacement analysis has no work identity yet. The same file
	// version still has its manual association throughout this gap.
	if _, err := db.ExecContext(ctx, `DELETE FROM source_analysis_work WHERE id=?`, workID); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"detached", "replacement"} {
		if stage == "replacement" {
			if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_work
				(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
				VALUES (?,?,?,?,?,?,?,?,?,?)`, uuid.New(), locationID, rootID, "/music", "/music", "track.flac", 1, mtime, uuid.New(), locationID); err != nil {
				t.Fatal(err)
			}
		}
		activity, err := ReadIncomingMembershipActivity(ctx, db, groupID)
		if err != nil || len(activity.ActiveMembers) != 0 || !reflect.DeepEqual(activity.DormantMembers, []domain.IncomingMemberID{domain.MediaMember(variantID)}) {
			t.Fatalf("%s activity = %+v, %v", stage, activity, err)
		}
		review, err := NewIncomingMatchCandidateRepository(db).GetReviewSnapshot(ctx, groupID)
		if err != nil || !reflect.DeepEqual(review.CurrentLinkedManualMediaSourceIDs, []domain.MediaVariantID{variantID}) {
			t.Fatalf("%s manual review = %+v, %v", stage, review, err)
		}
		captures, err := NewIncomingGroupingRepository(db).CurrentCaptures(ctx)
		if err != nil || len(captures) != 1 || !captures[0].Linked || captures[0].MediaVariantID == nil || *captures[0].MediaVariantID != variantID {
			t.Fatalf("%s captures = %+v, %v", stage, captures, err)
		}
	}
	if locationFact != controlFactFor("location") || assignmentFact != controlFactFor("assignment") {
		t.Fatal("replacing work changed membership or the manual assignment")
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_group_member_location SET mtime=mtime+interval '1 microsecond' WHERE group_id=?`, groupID); err != nil {
		t.Fatal(err)
	}
	if locationFact == controlFactFor("location") || assignmentFact != controlFactFor("assignment") {
		t.Fatal("a different member file version must change only the location fact")
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_group_member_location SET mtime=? WHERE group_id=?`, mtime, groupID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_location SET mtime=mtime+interval '1 second' WHERE id=?`, locationID); err != nil {
		t.Fatal(err)
	}
	review, err := NewIncomingMatchCandidateRepository(db).GetReviewSnapshot(ctx, groupID)
	if err != nil || len(review.CurrentLinkedManualMediaSourceIDs) != 0 {
		t.Fatalf("stale member inherited manual link: %+v, %v", review, err)
	}
}

func TestDataChangeIncomingDecisionMethodIsGroupDetail(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	mtime := time.Now().UTC().Truncate(time.Microsecond)
	rootID, locationID, variantID, workID, groupID, trackID, linkID := uuid.New(), uuid.New(), domain.MediaVariantID{1}, uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,1,now(),'sha256')`, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			VALUES (?,?,?,?,?,1,'audio',?)`, locationID, rootID, "track.flac", 1, mtime, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, workID, locationID, rootID, "/music", "/music", "track.flac", 1, mtime, uuid.New(), locationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, workID, variantID).Exec(ctx); err != nil {
			return err
		}
		if err := insertLocalCatalogOwner(ctx, tx, "local_track", trackID, `INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track"); err != nil {
			return err
		}
		if _, err := trackSourceWrite(tx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,decision_origin,metadata)
			VALUES (?,?,?,false,true,'automatic','matching','{}'::jsonb)`, linkID, trackID, variantID).Exec(ctx); err != nil {
			return err
		}
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []domain.IncomingMemberID{domain.MediaMember(variantID)},
			Locations: []IncomingGroupingMemberLocation{{
				VariantID: domain.MediaMember(variantID), RootID: rootID, WorkID: workID, LocationID: locationID,
				ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
				SizeBytes: 1, Mtime: mtime,
			}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	if _, err := trackSourceWrite(db, `UPDATE track_source SET decision_method='manual', decision_origin=NULL WHERE id=?`, linkID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), incomingGroupChange(groupID))
}

func TestDataChangeProviderMissingReleaseCreditsWakeArtist(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	providerID, artistID, providerArtistID, sourceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	artistMBID, releaseMBID := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,?)`, artistID, "Artist").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, providerID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,?)`,
			providerArtistID, providerID, artistMBID.String(), "Artist").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(testpostgres.ManualBindingSQL("artist", 1), providerID, providerArtistID, artistID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
			VALUES (?,?,'musicbrainz','https://example.test','identity')`, sourceID, providerID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener := newDataChangeListener(t, db)

	// No provider_local_release exists: the missing release group is attributed
	// to the artist only through the accepted artist-credit projection.
	fields := `{"normalized_artist_credits":[],"artist-credit":[{"artist":{"id":"` + artistMBID.String() + `"}}]}`
	ticket := ProviderRefreshTicket{ProviderSourceID: sourceID, ProviderID: providerID, FetchOrder: 1}
	entity := ProviderSourceEntity{
		Kind: "release", ProviderKey: releaseMBID.String(), Name: "Missing release", Authority: 1,
		Complete: true, Fields: json.RawMessage(fields),
	}
	if err := applyDataChangeProviderEntity(t, db, ticket, entity); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID))

	ticket.FetchOrder++
	entity.Fields = json.RawMessage(`{"normalized_artist_credits":[],"artist-credit":[]}`)
	if err := applyDataChangeProviderEntity(t, db, ticket, entity); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange(), artistChange(artistID))
}

func TestDataChangeInventoryGenerationOnlyIsNoOp(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	rootID, locationID := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status)
			VALUES (?,?,?,?,now(),1,'not_analyzed')`, locationID, rootID, "track.flac", 1).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A source root and location without any library position are invisible to
	// the library.
	listener.expectCommitted(t, db)

	writeLocation := func(statement string) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := writeSourceLocationWithDataChange(ctx, tx, statement, locationID)
			return err
		})
	}
	repository := NewSourceInventoryRepository(db)
	markUnavailable := func(reason string) error {
		return repository.MarkSourceRootUnavailableForRoot(ctx, SourceRootUnavailable{
			RootID: rootID, SafeError: reason, ExpectedConfiguredPath: "/music",
		})
	}
	if err := writeLocation(`UPDATE source_location SET last_seen_scan_generation=2, updated_at=now() WHERE id=?`); err != nil {
		t.Fatal(err)
	}
	if err := writeLocation(`UPDATE source_location SET probe_status='audio' WHERE id=?`); err != nil {
		t.Fatal(err)
	}
	if err := markUnavailable("offline"); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)

	// Once the location feeds a library position, its availability changes are
	// visible.
	mediaVariantID, trackID := domain.MediaVariantID{1}, uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,1,now(),'sha256')`, mediaVariantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`UPDATE source_location SET media_variant_id=? WHERE id=?`, mediaVariantID, locationID).Exec(ctx); err != nil {
			return err
		}
		if err := insertLocalCatalogOwner(ctx, tx, "local_track", trackID, `INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track"); err != nil {
			return err
		}
		_, err := trackSourceWrite(tx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
			VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), trackID, mediaVariantID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange())

	if err := writeLocation(`UPDATE source_location SET last_seen_scan_generation=3, updated_at=now() WHERE id=?`); err != nil {
		t.Fatal(err)
	}
	if err := markUnavailable("offline"); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db)

	if err := writeLocation(`UPDATE source_location SET probe_status='no_audio' WHERE id=?`); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange())

	if err := markUnavailable("still offline"); err != nil {
		t.Fatal(err)
	}
	listener.expectCommitted(t, db, libraryListChange())
}

func insertIncomingGroupingGroup(ctx context.Context, tx bun.Tx, group IncomingGroupingGroup) error {
	rows, err := prepareIncomingGroupingRows([]IncomingGroupingGroup{group})
	if err != nil {
		return err
	}
	return rows.insert(ctx, tx)
}
