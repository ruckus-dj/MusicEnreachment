//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// TestReadReleaseDetailUsesFreshProbeObservationOnlyPostgreSQL pins the
// source-audio and availability read model: stored selected source facts come
// from the fresh work item's successful probe result, never from the canonical
// identity variant, and they survive an offline root. Availability candidates
// additionally require the root's current inventory binding.
func TestReadReleaseDetailUsesFreshProbeObservationOnlyPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	now := time.Date(2025, time.January, 2, 3, 4, 5, 123456000, time.UTC)
	releaseID, trackID, positionID, artistID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	staleTrackID, stalePositionID := uuid.New(), uuid.New()
	selectedVariantID, unselectedVariantID, staleVariantID := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	selectedProbeA, selectedProbeB, staleProbe := uuid.New(), uuid.New(), uuid.New()
	selectedLocationA, selectedLocationB, unselectedLocation, staleLocation := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	selectedWorkA, selectedWorkB, unselectedWork, staleWork := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	availableRootID, offlineRootID := uuid.New(), uuid.New()
	rootAvailable, rootOffline := t.TempDir(), t.TempDir()
	probeJSON := json.RawMessage(`{"format":{"format_name":"flac"},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac","sample_rate":"44100","bits_per_raw_sample":"16"}]}`)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		statements := []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_artist(id,name) VALUES (?,'Release Artist')`, []any{artistID}},
			{`INSERT INTO local_release(id,title) VALUES (?,?)`, []any{releaseID, "Album"}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Release Artist','')`, []any{releaseID, artistID}},
			{`INSERT INTO release_medium(id,release_id,medium,title,format) VALUES (?,?,1,'Disc 1','FLAC')`, []any{uuid.New(), releaseID}},
			{`INSERT INTO local_track(id,title) VALUES (?,?)`, []any{trackID, "Song"}},
			{`INSERT INTO local_track(id,title) VALUES (?,?)`, []any{staleTrackID, "Stale Song"}},
			{`INSERT INTO release_track(id,release_id,track_id,position,medium,displayed_number) VALUES (?,?,?,0,1,'1')`, []any{positionID, releaseID, trackID}},
			{`INSERT INTO release_track(id,release_id,track_id,position,medium,displayed_number) VALUES (?,?,?,1,1,'2')`, []any{stalePositionID, releaseID, staleTrackID}},
			{`INSERT INTO source_root(id,configured_path,display_name,scan_generation,inventory_path,processing_mode,status) VALUES (?,?,'Available',1,?,'in_place','available')`, []any{availableRootID, rootAvailable, rootAvailable}},
			{`INSERT INTO source_root(id,configured_path,display_name,scan_generation,inventory_path,processing_mode,status,safe_error) VALUES (?,?,'Offline',1,?,'in_place','unavailable','offline')`, []any{offlineRootID, rootOffline, rootOffline}},
			{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,42,now(),'SHA-256')`, []any{selectedVariantID}},
			{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,43,now(),'SHA-256')`, []any{unselectedVariantID}},
			{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,44,now(),'SHA-256')`, []any{staleVariantID}},
			{`INSERT INTO media_probe_result(source_sha256,id,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count) VALUES (?,?,42,1,'ffprobe 1',?,'{}'::jsonb,?,?,1)`, []any{selectedVariantID, selectedProbeA, probeJSON, now, uuid.New()}},
			{`INSERT INTO media_probe_result(source_sha256,id,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count) VALUES (?,?,42,1,'ffprobe 1',?,'{}'::jsonb,?,?,1)`, []any{selectedVariantID, selectedProbeB, probeJSON, now, uuid.New()}},
			{`INSERT INTO media_probe_result(source_sha256,id,size_bytes,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,inspected_at,applied_operation_id,audio_stream_count) VALUES (?,?,44,1,'ffprobe 1',?,'{}'::jsonb,?,?,1)`, []any{staleVariantID, staleProbe, probeJSON, now, uuid.New()}},
			{`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id) VALUES (?,?,'a/song.flac',42,?,1,'audio',?)`, []any{selectedLocationA, availableRootID, now, selectedVariantID}},
			{`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id) VALUES (?,?,'b/song.flac',42,?,1,'audio',?)`, []any{selectedLocationB, offlineRootID, now, selectedVariantID}},
			{`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id) VALUES (?,?,'c/other.flac',43,?,1,'not_analyzed',?)`, []any{unselectedLocation, availableRootID, now, unselectedVariantID}},
			{`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id) VALUES (?,?,'d/stale.flac',44,?,1,'audio',?)`, []any{staleLocation, availableRootID, now, staleVariantID}},
			{`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id) VALUES (?,?,?,?,?,'a/song.flac',42,?,?,?)`, []any{selectedWorkA, selectedLocationA, availableRootID, rootAvailable, rootAvailable, now, uuid.New(), selectedLocationA}},
			{`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id) VALUES (?,?,?,?,?,'b/song.flac',42,?,?,?)`, []any{selectedWorkB, selectedLocationB, offlineRootID, rootOffline, rootOffline, now, uuid.New(), selectedLocationB}},
			{`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id) VALUES (?,?,?,?,?,'c/other.flac',43,?,?,?)`, []any{unselectedWork, unselectedLocation, availableRootID, rootAvailable, rootAvailable, now, uuid.New(), unselectedLocation}},
			{`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id) VALUES (?,?,?,?,?,'d/stale.flac',44,?,?,?)`, []any{staleWork, staleLocation, availableRootID, rootAvailable, rootAvailable, now.Add(time.Second), uuid.New(), staleLocation}},
			{`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, []any{selectedWorkA, selectedVariantID}},
			{`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, []any{selectedWorkB, selectedVariantID}},
			{`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, []any{unselectedWork, unselectedVariantID}},
			{`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, []any{staleWork, staleVariantID}},
			{`INSERT INTO source_analysis_step(work_id,step,state,success_probe_result_id,success_reuse_origin) VALUES (?,'probe','succeeded',?,'executed')`, []any{selectedWorkA, selectedProbeA}},
			{`INSERT INTO source_analysis_step(work_id,step,state,success_probe_result_id,success_reuse_origin) VALUES (?,'probe','succeeded',?,'executed')`, []any{selectedWorkB, selectedProbeB}},
			{`INSERT INTO source_analysis_step(work_id,step,state,success_probe_result_id,success_reuse_origin) VALUES (?,'probe','succeeded',?,'executed')`, []any{staleWork, staleProbe}},
			{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,decision_origin,metadata) VALUES (?,?,?,false,true,'manual',NULL,'{}'::jsonb)`, []any{uuid.New(), trackID, unselectedVariantID}},
			{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,decision_origin,metadata) VALUES (?,?,?,true,true,'manual',NULL,'{}'::jsonb)`, []any{uuid.New(), trackID, selectedVariantID}},
			{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,decision_origin,metadata) VALUES (?,?,?,true,true,'manual',NULL,'{}'::jsonb)`, []any{uuid.New(), staleTrackID, staleVariantID}},
		}
		for _, statement := range statements {
			if _, err := tx.NewRaw(statement.query, statement.args...).Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	detail, err := NewLibraryRepository(db).ReadReleaseDetail(ctx, releaseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Tracks) != 2 {
		t.Fatalf("release detail positions = %d, want 2", len(detail.Tracks))
	}
	tracks := make(map[uuid.UUID]*LibraryReleaseTrackDetail, len(detail.Tracks))
	for i := range detail.Tracks {
		tracks[detail.Tracks[i].ID] = &detail.Tracks[i]
	}
	track, staleTrack := tracks[positionID], tracks[stalePositionID]
	if track == nil || staleTrack == nil {
		t.Fatalf("release detail positions = %+v", tracks)
	}
	if len(track.Sources) != 2 {
		t.Fatalf("track sources = %d, want 2", len(track.Sources))
	}
	selected := selectedSource(track)
	if selected == nil || selected.MediaVariantID != selectedVariantID {
		t.Fatalf("selected source = %+v", selected)
	}
	if len(selected.Locations) != 2 {
		t.Fatalf("selected source locations = %d, want 2", len(selected.Locations))
	}
	for _, location := range selected.Locations {
		if len(location.Observation) == 0 {
			t.Fatalf("selected location %s has no fresh probe observation", location.LocationID)
		}
		assertJSONEqual(t, location.Observation, string(probeJSON))
		if !location.Mtime.Valid || !location.Mtime.Time.Equal(now) {
			t.Fatalf("selected location mtime = %v, want %v", location.Mtime, now)
		}
	}
	for _, source := range track.Sources {
		if source.Selected {
			continue
		}
		for _, location := range source.Locations {
			if len(location.Observation) != 0 {
				t.Fatalf("unselected source exposed an observation: %+v", location)
			}
		}
	}
	staleSelected := selectedSource(staleTrack)
	if staleSelected == nil || staleSelected.MediaVariantID != staleVariantID {
		t.Fatalf("stale selected source = %+v", staleSelected)
	}
	for _, location := range staleSelected.Locations {
		if len(location.Observation) != 0 {
			t.Fatalf("work with mismatched inventory mtime exposed an observation: %+v", location)
		}
	}
	// Catalog positions load the same selected-source snapshot facts through the
	// shared batch loader. Reading the release-scoped pages one row at a time
	// verifies that every page boundary keeps the distinct fresh and stale
	// selected observations. The selected variant's copies keep their fresh
	// probe observations (including the offline root), and the stale work item
	// still has no observation, so source audio parity holds without a per-row
	// query.
	catalogPositions := make([]LibraryCatalogPosition, 0, 2)
	for offset := 0; offset < 2; offset++ {
		page, err := NewLibraryRepository(db).ReadLibraryPositions(ctx, LibraryCatalogRequest{Limit: 1, Offset: offset, Publication: "all", ReleaseID: &releaseID})
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != 2 || len(page.Items) != 1 {
			t.Fatalf("catalog position page %d = %#v", offset, page)
		}
		catalogPositions = append(catalogPositions, page.Items[0])
	}
	if catalogPositions[0].ID != positionID || catalogPositions[1].ID != stalePositionID {
		t.Fatalf("catalog position page order = %s, %s", catalogPositions[0].ID, catalogPositions[1].ID)
	}
	catalogPosition, catalogStale := catalogPositions[0], catalogPositions[1]
	if catalogPosition.SelectedMediaVariantID == nil || *catalogPosition.SelectedMediaVariantID != selectedVariantID {
		t.Fatalf("catalog position selected source = %+v", catalogPosition)
	}
	if !reflect.DeepEqual(catalogPosition.SelectedSourceLocations, selected.Locations) {
		t.Fatalf("catalog position source locations = %+v, release detail = %+v", catalogPosition.SelectedSourceLocations, selected.Locations)
	}
	if catalogStale.SelectedMediaVariantID == nil || *catalogStale.SelectedMediaVariantID != staleVariantID {
		t.Fatalf("catalog stale position selected source = %+v", catalogStale)
	}
	if len(catalogStale.SelectedSourceLocations) == 0 {
		t.Fatal("catalog stale position lost its stored location")
	}
	for _, location := range catalogStale.SelectedSourceLocations {
		if len(location.Observation) != 0 {
			t.Fatalf("catalog position work with mismatched inventory mtime exposed an observation: %+v", location)
		}
	}
	if len(detail.AudioCandidates) != 2 {
		t.Fatalf("availability candidates = %+v, want every available-root audio location", detail.AudioCandidates)
	}
	candidates := make(map[string]LibraryCatalogAudioCandidate, len(detail.AudioCandidates))
	for _, candidate := range detail.AudioCandidates {
		candidates[candidate.RelativePath] = candidate
	}
	candidate, ok := candidates["a/song.flac"]
	if !ok || candidate.PositionID != positionID || !candidate.VariantID.Equal(&selectedVariantID) || candidate.RootPath != rootAvailable ||
		candidate.SizeBytes != 42 || !candidate.MTime.Equal(now) || candidate.Kind != "source" {
		t.Fatalf("availability candidate = %+v", candidate)
	}
	if staleCandidate, ok := candidates["d/stale.flac"]; !ok || staleCandidate.PositionID != stalePositionID || !staleCandidate.VariantID.Equal(&staleVariantID) {
		t.Fatalf("stale availability candidate = %+v", staleCandidate)
	}
}

func selectedSource(track *LibraryReleaseTrackDetail) *LibraryTrackSourceDetail {
	for i := range track.Sources {
		if track.Sources[i].Selected {
			return &track.Sources[i]
		}
	}
	return nil
}
