//go:build integration

package persistence

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReleaseDetailAndCatalogPositionsUseExactProviderBindingsPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	releaseID, artistID := uuid.New(), uuid.New()
	recordingA, recordingB, recordingC := uuid.New(), uuid.New(), uuid.New()
	trackA, trackB, trackC := uuid.New(), uuid.New(), uuid.New()
	positionA, positionB, positionC := uuid.New(), uuid.New(), uuid.New()

	alpha := uuid.New()
	musicbrainz := uuid.New()
	alphaRelease, musicbrainzRelease := uuid.New(), uuid.New()
	alphaRecording, musicbrainzRecordingA, musicbrainzRecordingB := uuid.New(), uuid.New(), uuid.New()
	trackOnlyRecording := uuid.New()
	providerTrackC := uuid.New()

	releaseLinks := []LibraryCatalogProviderLink{
		{ProviderCode: "alpha", ProviderKey: "release-alpha", Method: "automatic"},
		{ProviderCode: "musicbrainz", ProviderKey: "release-mb", Method: "manual"},
	}
	recordingLinksA := []LibraryCatalogProviderLink{
		{ProviderCode: "alpha", ProviderKey: "recording-alpha", Method: "automatic"},
		{ProviderCode: "musicbrainz", ProviderKey: "recording-a", Method: "manual"},
	}
	recordingLinksB := []LibraryCatalogProviderLink{
		{ProviderCode: "musicbrainz", ProviderKey: "recording-b", Method: "manual"},
	}

	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,'Release Artist')`, artistID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?,?)`, releaseID, "Album").Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Release Artist','')`, releaseID, artistID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO release_medium(id,release_id,medium,title,format) VALUES (?,?,0,'Disc 1','MKA')`, uuid.New(), releaseID).Exec(ctx); err != nil {
			return err
		}
		for _, track := range []struct {
			id    uuid.UUID
			title string
		}{{trackA, "Track A"}, {trackB, "Track B"}, {trackC, "Track C"}} {
			if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?,?)`, track.id, track.title).Exec(ctx); err != nil {
				return err
			}
		}
		for _, recording := range []struct {
			id    uuid.UUID
			title string
		}{{recordingA, "Recording A"}, {recordingB, "Recording B"}, {recordingC, "Recording C"}} {
			if _, err := tx.NewRaw(`INSERT INTO local_recording(id,title) VALUES (?,?)`, recording.id, recording.title).Exec(ctx); err != nil {
				return err
			}
		}
		for _, position := range []struct {
			id          uuid.UUID
			trackID     uuid.UUID
			recordingID *uuid.UUID
			number      int
			displayed   string
		}{
			{positionA, trackA, &recordingA, 0, "1"},
			{positionB, trackB, &recordingB, 1, "2"},
			{positionC, trackC, &recordingC, 2, "3"},
		} {
			if _, err := tx.NewRaw(`INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,0,?,?)`,
				position.id, releaseID, position.trackID, position.recordingID, position.number, position.displayed).Exec(ctx); err != nil {
				return err
			}
		}
		for _, provider := range []struct {
			id   uuid.UUID
			code string
		}{{alpha, "alpha"}, {musicbrainz, "musicbrainz"}} {
			if _, err := tx.NewRaw(`INSERT INTO provider(id,code) VALUES (?,?)`, provider.id, provider.code).Exec(ctx); err != nil {
				return err
			}
		}
		for _, release := range []struct {
			id         uuid.UUID
			providerID uuid.UUID
			key        string
		}{
			{alphaRelease, alpha, "release-alpha"},
			{musicbrainzRelease, musicbrainz, "release-mb"},
		} {
			if _, err := tx.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Album')`, release.id, release.providerID, release.key).Exec(ctx); err != nil {
				return err
			}
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_local_release(provider_id,provider_release_id,local_release_id,method,policy_version) VALUES (?,?,?,'manual',NULL),(?,?,?,'automatic','policy-v1')`,
			musicbrainz, musicbrainzRelease, releaseID, alpha, alphaRelease, releaseID).Exec(ctx); err != nil {
			return err
		}
		for _, recording := range []struct {
			id         uuid.UUID
			providerID uuid.UUID
			key        string
		}{
			{alphaRecording, alpha, "recording-alpha"},
			{musicbrainzRecordingA, musicbrainz, "recording-a"},
			{musicbrainzRecordingB, musicbrainz, "recording-b"},
			{trackOnlyRecording, alpha, "recording-track-only"},
		} {
			if _, err := tx.NewRaw(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Recording')`, recording.id, recording.providerID, recording.key).Exec(ctx); err != nil {
				return err
			}
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_local_recording(provider_id,provider_recording_id,local_recording_id,method,policy_version) VALUES
			(?,?,?,'manual',NULL),
			(?,?,?,'automatic','policy-v1'),
			(?,?,?,'manual',NULL)`,
			musicbrainz, musicbrainzRecordingA, recordingA,
			alpha, alphaRecording, recordingA,
			musicbrainz, musicbrainzRecordingB, recordingB).Exec(ctx); err != nil {
			return err
		}
		// A provider track binding must not become a recording link.
		if _, err := tx.NewRaw(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,0,2,'3')`,
			providerTrackC, alpha, alphaRelease, trackOnlyRecording).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO provider_local_track(provider_id,provider_track_id,local_track_id,method) VALUES (?,?,?,'manual')`,
			alpha, providerTrackC, trackC).Exec(ctx); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	detail, err := NewLibraryRepository(db).ReadReleaseDetail(ctx, releaseID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(detail.ProviderLinks, releaseLinks) {
		t.Fatalf("release provider links = %+v, want %+v", detail.ProviderLinks, releaseLinks)
	}
	byPosition := make(map[uuid.UUID]LibraryReleaseTrackDetail, len(detail.Tracks))
	for _, track := range detail.Tracks {
		byPosition[track.ID] = track
	}
	if !reflect.DeepEqual(byPosition[positionA].RecordingProviderLinks, recordingLinksA) {
		t.Fatalf("position A recording links = %+v, want %+v", byPosition[positionA].RecordingProviderLinks, recordingLinksA)
	}
	if !reflect.DeepEqual(byPosition[positionB].RecordingProviderLinks, recordingLinksB) {
		t.Fatalf("position B recording links = %+v, want %+v", byPosition[positionB].RecordingProviderLinks, recordingLinksB)
	}
	if track, ok := byPosition[positionC]; !ok || track.RecordingProviderLinks == nil || len(track.RecordingProviderLinks) != 0 {
		t.Fatalf("track-only position recording links = %+v (present %t), want an empty slice", track.RecordingProviderLinks, ok)
	}

	positions, err := NewLibraryRepository(db).ReadLibraryPositions(ctx, LibraryCatalogRequest{Limit: 50, Publication: "all"})
	if err != nil {
		t.Fatal(err)
	}
	linksByPosition := make(map[uuid.UUID][]LibraryCatalogProviderLink, len(positions.Items))
	for _, position := range positions.Items {
		linksByPosition[position.ID] = position.RecordingProviderLinks
	}
	if !reflect.DeepEqual(linksByPosition[positionA], recordingLinksA) {
		t.Fatalf("catalog position A recording links = %+v, want %+v", linksByPosition[positionA], recordingLinksA)
	}
	if !reflect.DeepEqual(linksByPosition[positionB], recordingLinksB) {
		t.Fatalf("catalog position B recording links = %+v, want %+v", linksByPosition[positionB], recordingLinksB)
	}
	if links, ok := linksByPosition[positionC]; !ok || links == nil || len(links) != 0 {
		t.Fatalf("catalog track-only position recording links = %+v (present %t), want an empty slice", links, ok)
	}
}
