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
	var payload dataChangePayload
	if err := json.Unmarshal([]byte(notification.Payload), &payload); err != nil {
		t.Fatalf("decode data change %q: %v", notification.Payload, err)
	}
	return payload, true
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
	sortDataChanges(got)
	sortDataChanges(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("data changes = %#v; want %#v", got, want)
	}
}

func (listener *dataChangeListener) expectNone(t *testing.T) {
	t.Helper()
	if got := listener.read(t, 1024, 250*time.Millisecond); len(got) != 0 {
		t.Fatalf("unexpected data changes: %#v", got)
	}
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
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,?)`, artistID, "Artist").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?,?)`, releaseID, "Release").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,?)`, releaseID, artistID, "Artist").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_medium(id,release_id,medium) VALUES (?,?,0)`, uuid.New(), releaseID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_track(id,release_id,position,track_id,medium) VALUES (?,?,0,?,0)`, positionID, releaseID, trackID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO track_artist(track_id,position,artist_id,name) VALUES (?,0,?,?)`, trackID, artistID, "Artist").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO track_publication(position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
			VALUES (?,?,?,'track.flac','{}'::jsonb,'{}'::jsonb,'{}'::jsonb,'{}'::jsonb,1,now())`, positionID, uuid.New(), uuid.New()).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_publication_cover(release_id) VALUES (?)`, releaseID).Exec(ctx); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("insert library fixture: %v", err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID), releaseChange(releaseID))

	// A rolled-back mutation must not notify.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.NewRaw(`UPDATE local_artist SET name='Rolled back' WHERE id=?`, artistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	listener.expectNone(t)

	// A timestamp-only update is not a visible data change.
	if _, err := db.NewRaw(`UPDATE local_artist SET updated_at=now() WHERE id=?`, artistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE release_publication_cover SET updated_at=now() WHERE release_id=?`, releaseID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expectNone(t)

	// Two identical row changes in one transaction collapse to one wake-up.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`UPDATE local_artist SET name='First' WHERE id=?`, artistID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`UPDATE local_artist SET name='Second' WHERE id=?`, artistID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))
}

func TestDataChangeIncomingGroupingRebuildAvoidsNoOp(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	repository := NewIncomingGroupingRepository(db)
	ctx := t.Context()
	mtime := time.Date(2026, time.December, 2, 12, 0, 0, 123456000, time.UTC)
	memberID := uuid.New()
	group := IncomingGroupingGroup{
		ID: uuid.New(), Manual: true, Revision: "r1",
		Members: []uuid.UUID{memberID},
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
	listener.expect(t, incomingGroupChange(group.ID), incomingListChange(), incomingCountChange())

	// The grouping epoch advances on every pass. An unchanged projection wakes
	// only the list so draft fences are refreshed; groups and count are not
	// rescanned.
	if err := repository.Refresh(ctx, compute); err != nil {
		t.Fatalf("no-op grouping refresh: %v", err)
	}
	listener.expect(t, incomingListChange())

	changed := group
	changed.Revision = "r2"
	if err := repository.Refresh(ctx, func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return []IncomingGroupingGroup{changed}, nil
	}); err != nil {
		t.Fatalf("changed grouping refresh: %v", err)
	}
	listener.expect(t, incomingGroupChange(group.ID), incomingListChange(), incomingCountChange())

	if err := repository.Refresh(ctx, func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error) {
		return []IncomingGroupingGroup{}, nil
	}); err != nil {
		t.Fatalf("removed grouping refresh: %v", err)
	}
	listener.expect(t, incomingGroupChange(group.ID), incomingListChange(), incomingCountChange())
}

func TestDataChangeIncomingFirstAndLastTrackSourceLink(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	rootID, locationID, variantID, workID, groupID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO media_variant(id,size_bytes) VALUES (?,1)`, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			VALUES (?,?,?,?,now(),1,'audio',?)`, locationID, rootID, "track.flac", 1, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,sha256_enabled,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,now(),false,?,?)`, workID, locationID, rootID, "/music", "/music", "track.flac", 1, uuid.New(), locationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, workID, variantID).Exec(ctx); err != nil {
			return err
		}
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []uuid.UUID{variantID},
			Locations: []IncomingGroupingMemberLocation{{
				VariantID: variantID, RootID: rootID, WorkID: workID, LocationID: locationID,
				ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
				SizeBytes: 1, Mtime: time.Now().UTC().Truncate(time.Microsecond),
			}},
		})
	}); err != nil {
		t.Fatalf("insert incoming fixture: %v", err)
	}
	listener.expect(t, incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	trackOne, trackTwo := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, trackID := range []uuid.UUID{trackOne, trackTwo} {
			if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track").Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("insert local tracks: %v", err)
	}
	listener.expect(t, libraryListChange())

	insertLink := func(trackID uuid.UUID) {
		t.Helper()
		if _, err := db.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
			VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), trackID, variantID).Exec(ctx); err != nil {
			t.Fatalf("insert track source: %v", err)
		}
	}
	insertLink(trackOne)
	listener.expect(t, libraryListChange(), incomingGroupChange(groupID), incomingListChange(), incomingCountChange())
	// A second link to the same media variant does not change dormancy.
	insertLink(trackTwo)
	listener.expect(t, libraryListChange())
	// Removing one of two links keeps the member dormant.
	if _, err := db.NewRaw(`DELETE FROM track_source WHERE track_id=? AND media_variant_id=?`, trackOne, variantID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange())
	// Removing the last link makes the member visible again.
	if _, err := db.NewRaw(`DELETE FROM track_source WHERE track_id=? AND media_variant_id=?`, trackTwo, variantID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), incomingGroupChange(groupID), incomingListChange(), incomingCountChange())
}

func TestDataChangeIncomingEvaluationAndAuthorityAreDetailOnly(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	groupID := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []uuid.UUID{uuid.New()},
		})
	}); err != nil {
		t.Fatalf("insert incoming group: %v", err)
	}
	listener.expect(t, incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	providerID, sourceID := uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, providerID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'musicbrainz','https://example.test','identity')`, sourceID, providerID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO incoming_match_evaluation
		(group_id,group_revision,groups_revision,grouping_epoch,policy_version,provider_source_id,provider_id,
		 provider_configuration_identity,provider_snapshot_revision,provider_fences,evaluation_evidence,
		 evaluation_revision,matching_authority_mode,matching_authority_revision,fence_version)
		VALUES (?,?,?,0,'policy',?,?,?, 'snapshot','{}'::jsonb,'{}'::jsonb,'eval-1','automatic',0,1)`,
		groupID, "group-1", "groups-1", sourceID, providerID, "identity").Exec(ctx); err != nil {
		t.Fatalf("insert evaluation: %v", err)
	}
	listener.expect(t, incomingGroupChange(groupID))

	if _, err := db.NewRaw(`UPDATE incoming_match_evaluation SET evaluation_revision='eval-2' WHERE group_id=?`, groupID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, incomingGroupChange(groupID))

	if _, err := db.NewRaw(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, groupID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, incomingGroupChange(groupID))

	if _, err := db.NewRaw(`UPDATE incoming_group_matching_authority SET revision=2 WHERE group_id=?`, groupID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, incomingGroupChange(groupID))
}

func TestDataChangeProviderDiscographyAndNoOpRescan(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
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
		if _, err := tx.NewRaw(`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method)
			VALUES (?,?,?,'manual')`, providerID, providerArtistID, artistID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
			VALUES (?,?,'musicbrainz','https://example.test','identity')`, sourceID, providerID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))

	if _, err := db.NewRaw(`INSERT INTO provider_artist_discography(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,'identity',?,0,now(),'[]','[]',1,now())`, sourceID, providerID, artistMBID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))

	// A completion timestamp refresh does not change visible discography data.
	if _, err := db.NewRaw(`UPDATE provider_artist_discography SET completed_at=now() WHERE provider_source_id=?`, sourceID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expectNone(t)

	if _, err := db.NewRaw(`UPDATE provider_artist_discography SET release_count=1,
		release_mbids='["00000000-0000-0000-0000-000000000001"]',
		release_hints='[{"release_id":"00000000-0000-0000-0000-000000000001"}]' WHERE provider_source_id=?`, sourceID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))

	if _, err := db.NewRaw(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,complete,fetch_order)
		VALUES (?,?,'artist',?,?, '{}'::jsonb,'{}'::jsonb,1,true,1)`, sourceID, providerID, artistMBID.String(), "Artist").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))

	// A provider rescan that only advances fetch_order is not a visible change.
	if _, err := db.NewRaw(`UPDATE provider_source_entity SET fetch_order=2 WHERE provider_source_id=? AND provider_id=? AND entity_kind='artist' AND provider_key=?`,
		sourceID, providerID, artistMBID.String()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expectNone(t)

	if _, err := db.NewRaw(`UPDATE provider_source_entity SET fields='{"name":"Renamed"}'::jsonb WHERE provider_source_id=? AND provider_id=? AND entity_kind='artist' AND provider_key=?`,
		sourceID, providerID, artistMBID.String()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))
}

func TestDataChangeIncomingMetadataEncodingIsGroupDetail(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	rootID, locationID, workID, groupID, resultID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	memberID := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status)
			VALUES (?,?,?,?,now(),1,'not_analyzed')`, locationID, rootID, "track.flac", 1).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,sha256_enabled,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,now(),false,?,?)`, workID, locationID, rootID, "/music", "/music", "track.flac", 1, uuid.New(), locationID).Exec(ctx); err != nil {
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
			ID: groupID, Revision: "group-1", Members: []uuid.UUID{memberID},
			Locations: []IncomingGroupingMemberLocation{{
				VariantID: memberID, RootID: rootID, WorkID: workID, LocationID: locationID,
				ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
				SizeBytes: 1, Mtime: time.Now().UTC().Truncate(time.Microsecond),
			}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	if _, err := db.NewRaw(`UPDATE media_metadata_result SET tag_encoding='{"encoding":"cp1251"}'::jsonb WHERE id=?`, resultID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, incomingGroupChange(groupID), incomingListChange())

	if _, err := db.NewRaw(`UPDATE media_metadata_result SET observed_tags='{"title":["Renamed"]}'::jsonb WHERE id=?`, resultID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, incomingGroupChange(groupID), incomingListChange())
}

func TestDataChangeIncomingIdentityRemovalUsesOldWork(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	rootID, locationID, variantID, workID, groupID, trackID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO media_variant(id,size_bytes) VALUES (?,1)`, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			VALUES (?,?,?,?,now(),1,'audio',?)`, locationID, rootID, "track.flac", 1, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,sha256_enabled,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,now(),false,?,?)`, workID, locationID, rootID, "/music", "/music", "track.flac", 1, uuid.New(), locationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, workID, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
			VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), trackID, variantID).Exec(ctx); err != nil {
			return err
		}
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []uuid.UUID{variantID},
			Locations: []IncomingGroupingMemberLocation{{
				VariantID: variantID, RootID: rootID, WorkID: workID, LocationID: locationID,
				ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
				SizeBytes: 1, Mtime: time.Now().UTC().Truncate(time.Microsecond),
			}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	// The old identity is gone, so the trigger must resolve groups by the old
	// work_id rather than through the updated identity table.
	if _, err := db.NewRaw(`DELETE FROM source_work_variant_identity WHERE work_id=?`, workID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, incomingGroupChange(groupID), incomingListChange(), incomingCountChange())
}

func TestDataChangeIncomingDecisionMethodIsGroupDetail(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
	ctx := t.Context()
	rootID, locationID, variantID, workID, groupID, trackID, linkID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,inventory_path,scan_generation,status,processing_mode)
			VALUES (?,?,?,?,1,'available','in_place')`, rootID, "/music", "Music", "/music").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO media_variant(id,size_bytes) VALUES (?,1)`, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			VALUES (?,?,?,?,now(),1,'audio',?)`, locationID, rootID, "track.flac", 1, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,sha256_enabled,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,?,now(),false,?,?)`, workID, locationID, rootID, "/music", "/music", "track.flac", 1, uuid.New(), locationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, workID, variantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,policy_version,metadata)
			VALUES (?,?,?,false,true,'automatic','policy-1','{}'::jsonb)`, linkID, trackID, variantID).Exec(ctx); err != nil {
			return err
		}
		return insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
			ID: groupID, Revision: "group-1", Members: []uuid.UUID{variantID},
			Locations: []IncomingGroupingMemberLocation{{
				VariantID: variantID, RootID: rootID, WorkID: workID, LocationID: locationID,
				ConfiguredPath: "/music", InventoryPath: "/music", RelativePath: "track.flac",
				SizeBytes: 1, Mtime: time.Now().UTC().Truncate(time.Microsecond),
			}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), incomingGroupChange(groupID), incomingListChange(), incomingCountChange())

	if _, err := db.NewRaw(`UPDATE track_source SET decision_method='manual', policy_version=NULL WHERE id=?`, linkID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), incomingGroupChange(groupID))
}

func TestDataChangeProviderMissingReleaseCreditsWakeArtist(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	listener := newDataChangeListener(t, db)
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
		if _, err := tx.NewRaw(`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method)
			VALUES (?,?,?,'manual')`, providerID, providerArtistID, artistID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
			VALUES (?,?,'musicbrainz','https://example.test','identity')`, sourceID, providerID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))

	// No provider_local_release exists: the missing release group is attributed
	// to the artist only through the accepted artist-credit projection.
	fields := `{"artist-credit":[{"artist":{"id":"` + artistMBID.String() + `"}}]}`
	if _, err := db.NewRaw(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,complete,fetch_order)
		VALUES (?,?,'release',?,?, ?::jsonb,'{}'::jsonb,1,true,1)`, sourceID, providerID, releaseMBID.String(), "Missing release", fields).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))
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
	listener.expectNone(t)

	if _, err := db.NewRaw(`UPDATE source_location SET last_seen_scan_generation=2, updated_at=now() WHERE id=?`, locationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE source_root SET scan_generation=2, updated_at=now() WHERE id=?`, rootID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE source_location SET probe_status='audio' WHERE id=?`, locationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE source_root SET status='unavailable', safe_error='offline' WHERE id=?`, rootID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expectNone(t)

	// Once the location feeds a library position, its availability changes are
	// visible.
	mediaVariantID, trackID := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO media_variant(id,size_bytes) VALUES (?,1)`, mediaVariantID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`UPDATE source_location SET media_variant_id=? WHERE id=?`, mediaVariantID, locationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?,?)`, trackID, "Track").Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
			VALUES (?,?,?,false,true,'manual','{}'::jsonb)`, uuid.New(), trackID, mediaVariantID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange())

	if _, err := db.NewRaw(`UPDATE source_location SET probe_status='no_audio' WHERE id=?`, locationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange())

	if _, err := db.NewRaw(`UPDATE source_root SET status='available', safe_error=NULL WHERE id=?`, rootID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange())
}
