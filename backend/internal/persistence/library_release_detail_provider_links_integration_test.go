//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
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
		if _, err := tx.NewRaw(testpostgres.BindingSQL("release", `VALUES (?,?,?,'manual',NULL),(?,?,?,'automatic','matching')`),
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
		if _, err := tx.NewRaw(testpostgres.BindingSQL("recording", `VALUES
			(?,?,?,'manual',NULL),
			(?,?,?,'automatic','matching'),
			(?,?,?,'manual',NULL)`),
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
		if _, err := tx.NewRaw(testpostgres.ManualBindingSQL("track", 1),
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

	// Both catalogs cover A. Only MusicBrainz covers B, which must still
	// follow the album unless the user explicitly pins that position.
	localRelease, localRecording := uuid.New(), uuid.New()
	variant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	for _, row := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,'release-mb','Local')`, []any{localRelease, localProviderID}},
		{`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,'recording-a','Local A')`, []any{localRecording, localProviderID}},
		{testpostgres.ManualBindingSQL("release", 1), []any{localProviderID, localRelease, releaseID}},
		{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,123,now(),'SHA-256')`, []any{variant}},
		{`INSERT INTO track_source(id,track_id,media_variant_id,selected,decision_method) VALUES (?,?,?,true,'manual')`, []any{uuid.New(), trackA, variant}},
		{`INSERT INTO position_source_authority(position_id,mode,revision,publication_epoch,publication_generation,source_location_id,media_variant_id)
		 VALUES (?,'manual',?,?,?,?,?)`, []any{positionA, uuid.New(), uuid.New(), uuid.New(), uuid.New(), variant}},
	} {
		if _, err := db.ExecContext(ctx, row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, edge := range []struct {
		provider, release, recording, track uuid.UUID
		number                              int
	}{
		{localProviderID, localRelease, localRecording, trackA, 0},
		{musicbrainz, musicbrainzRelease, musicbrainzRecordingA, trackA, 0},
		{musicbrainz, musicbrainzRelease, musicbrainzRecordingB, trackB, 1},
	} {
		id := uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
			VALUES (?,?,?,?,0,?,?)`, id, edge.provider, edge.release, edge.recording, edge.number, []string{"1", "2"}[edge.number]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, testpostgres.ManualBindingSQL("track", 1), edge.provider, id, edge.track); err != nil {
			t.Fatal(err)
		}
	}

	const preserved = `SELECT jsonb_build_array(
		(SELECT jsonb_agg(r ORDER BY provider_id) FROM provider_local_release r),
		(SELECT jsonb_agg(t ORDER BY provider_id,provider_track_id) FROM provider_local_track t),
		(SELECT jsonb_agg(s ORDER BY id) FROM track_source s),
		(SELECT jsonb_agg(a ORDER BY position_id) FROM position_source_authority a),
		(SELECT count(*) FROM publication_reconciliation_request))::text`
	var before string
	if err := db.NewRaw(preserved).Scan(ctx, &before); err != nil {
		t.Fatal(err)
	}
	assertPreserved := func(name string) {
		t.Helper()
		var after string
		if err := db.NewRaw(preserved).Scan(ctx, &after); err != nil || after != before {
			t.Fatalf("%s changed bindings, audio or reconciliation: %v before=%s after=%s", name, err, before, after)
		}
	}
	repo := NewSetupManagerRepository(db)
	for index, step := range []struct {
		name, code        string
		priority          int
		enabled           bool
		position, edition uuid.UUID
		wantA, wantB      string
	}{
		{name: "default", wantA: "musicbrainz", wantB: "musicbrainz"},
		{name: "prefer Local", code: "local", priority: 5, enabled: true, wantA: "local", wantB: "local"},
		{name: "disable Local", code: "local", priority: 5, wantA: "musicbrainz", wantB: "musicbrainz"},
		{name: "disable both", code: "musicbrainz", priority: 10},
		{name: "restore MusicBrainz", code: "musicbrainz", priority: 10, enabled: true, wantA: "musicbrainz", wantB: "musicbrainz"},
		{name: "restore Local", code: "local", priority: 5, enabled: true, wantA: "local", wantB: "local"},
		{name: "pin album", edition: musicbrainzRelease, wantA: "musicbrainz", wantB: "musicbrainz"},
		{name: "pin A", position: positionA, edition: localRelease, wantA: "local", wantB: "musicbrainz"},
		{name: "reorder while pinned", code: "local", priority: 20, enabled: true, wantA: "local", wantB: "musicbrainz"},
		{name: "restore priority", code: "local", priority: 5, enabled: true, wantA: "local", wantB: "musicbrainz"},
		{name: "unpin A", position: positionA, wantA: "musicbrainz", wantB: "musicbrainz"},
		{name: "unpin album", wantA: "local", wantB: "local"},
	} {
		if step.code != "" {
			err = repo.SetCatalogPolicy(ctx, step.code, step.priority, step.enabled)
		} else if index != 0 {
			err = repo.SetMetadataEdition(ctx, releaseID, step.position, step.edition)
		}
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		for position, want := range map[uuid.UUID]string{positionA: step.wantA, positionB: step.wantB} {
			got, err := readMetadataEdition(ctx, db, releaseID, position)
			if err != nil || got.Code != want || got.Disabled != (want == "") {
				t.Fatalf("%s position %s: edition=%+v err=%v, want %q", step.name, position, got, err, want)
			}
		}
		// Check the batch join against the same bindings and policy transitions.
		if step.name == "pin A" || step.name == "disable both" {
			source, err := repo.ReadMetadataSource(ctx, releaseID)
			if err != nil || len(source.Tracks) != 3 || len(source.Album.Choices) != 2 {
				t.Fatalf("%s: metadata source=%+v err=%v", step.name, source, err)
			}
			a, b, c := source.Tracks[0], source.Tracks[1], source.Tracks[2]
			local, mb := source.Album.Choices[0], source.Album.Choices[1]
			if a.ID != positionA || b.ID != positionB || c.ID != positionC ||
				local.Edition.ProviderReleaseID != localRelease || local.Covered != 1 || local.Unavailable ||
				mb.Edition.ProviderReleaseID != musicbrainzRelease || mb.Covered != 2 || mb.Unavailable ||
				a.Choices[0].Unavailable || a.Choices[1].Unavailable || !b.Choices[0].Unavailable ||
				b.Choices[1].Unavailable || !c.Choices[0].Unavailable || !c.Choices[1].Unavailable {
				t.Fatalf("incorrect pin eligibility: %+v", source)
			}
			if step.name == "disable both" {
				if !source.Album.Disabled || source.Album.Current != nil || a.Current != nil || !local.Saved || !mb.Saved {
					t.Fatalf("disabled automatic choice: %+v", source)
				}
			} else if source.Album.Pinned == nil || *source.Album.Pinned != musicbrainzRelease ||
				a.Pinned == nil || *a.Pinned != localRelease || a.Current == nil || a.Current.ProviderReleaseID != localRelease ||
				c.Pinned != nil || c.Current == nil || c.Current.ProviderReleaseID != musicbrainzRelease {
				t.Fatalf("position override or inheritance: %+v", source)
			}
		}
		assertPreserved(step.name)
	}
	// Hold the unconditional writer's binding lock before changing the pin.
	// The contender starts with a current token, even on the first insert
	// when there is no metadata_edition row to lock.
	racePin := func(name string, position, winner, requested uuid.UUID) string {
		t.Helper()
		source, err := repo.ReadMetadataSource(ctx, releaseID)
		if err != nil {
			t.Fatal(err)
		}
		if requested == uuid.Nil {
			pin := source.Album.Pinned
			if position == positionA {
				pin = source.Tracks[0].Pinned
			}
			if pin == nil || *pin != winner {
				t.Fatalf("%s: expected existing pin on %s, got %v", name, winner, pin)
			}
		}
		writer, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback()
		if err := lockAlbumEditionBindings(ctx, writer, releaseID); err != nil {
			t.Fatal(err)
		}
		var pid int
		if err := writer.NewRaw("SELECT pg_backend_pid()").Scan(ctx, &pid); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- repo.SetMetadataEditionIfCurrent(ctx, releaseID, position, requested, source.Token)
		}()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		if err := pinMetadataEdition(ctx, writer, releaseID, position, winner); err != nil {
			t.Fatal(err)
		}
		want, err := readMetadataSource(ctx, writer, releaseID)
		if err != nil || want.Token == source.Token {
			t.Fatalf("%s: writer did not invalidate token: %v", name, err)
		}
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("%s: waiting write = %v, want conflict", name, err)
		}
		if err := repo.SetMetadataEditionIfCurrent(ctx, releaseID, position, requested, source.Token); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("%s: stale retry = %v, want conflict", name, err)
		}
		got, err := repo.ReadMetadataSource(ctx, releaseID)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: conflict changed winner: got %+v, want %+v, err=%v", name, got, want, err)
		}
		return got.Token
	}
	racePin("first album pin", uuid.Nil, musicbrainzRelease, localRelease)
	racePin("replace album pin", uuid.Nil, localRelease, musicbrainzRelease)
	token := racePin("delete renewed album pin", uuid.Nil, localRelease, uuid.Nil)
	if err := repo.SetMetadataEditionIfCurrent(ctx, releaseID, positionA, musicbrainzRelease, token); err != nil {
		t.Fatalf("pin position with fresh token: %v", err)
	}
	token = racePin("delete renewed position pin", positionA, musicbrainzRelease, uuid.Nil)
	if err := repo.SetMetadataEditionIfCurrent(ctx, releaseID, positionA, uuid.Nil, token); err != nil {
		t.Fatalf("unpin position with fresh token: %v", err)
	}
	if err := repo.SetMetadataEdition(ctx, releaseID, uuid.Nil, uuid.Nil); err != nil {
		t.Fatalf("unconditional album unpin: %v", err)
	}
	cleared, err := repo.ReadMetadataSource(ctx, releaseID)
	if err != nil || cleared.Album.Pinned != nil || len(cleared.Tracks) != 3 || cleared.Tracks[0].Pinned != nil {
		t.Fatalf("pins after conditional and unconditional deletes: %+v, %v", cleared, err)
	}
	assertPreserved("pin races")
	// A competing first admission owns the unique album key. Roll it
	// back after a policy change so the waiting insert uses its previous
	// statement snapshot. Its final optimistic check must reject that row.
	for _, enabled := range []bool{true, false} {
		blocker, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Rollback()
		if _, err := saveAutomaticEdition(ctx, blocker, releaseID); err != nil {
			t.Fatal(err)
		}
		var pid int
		if err := blocker.NewRaw("SELECT pg_backend_pid()").Scan(ctx, &pid); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return admitMetadataEdition(ctx, tx, releaseID, positionA, localRelease)
			})
		}()
		waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
		priority := 5
		if enabled {
			priority = 20
		}
		if err := repo.SetCatalogPolicy(ctx, "local", priority, enabled); err != nil {
			t.Fatal(err)
		}
		if err := blocker.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("stale policy enabled=%v: %v", enabled, err)
		}
		if err := repo.SetCatalogPolicy(ctx, "local", 5, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return admitMetadataEdition(ctx, tx, releaseID, positionA, musicbrainzRelease)
	}); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale planned edition: %v", err)
	}
	// The album pin happens to agree with the automatic choice. An unpin
	// racing the first admission must still retain an admitted album.
	if err := repo.SetMetadataEdition(ctx, releaseID, uuid.Nil, localRelease); err != nil {
		t.Fatal(err)
	}
	first, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback()
	if err := admitMetadataEdition(ctx, first, releaseID, positionA, localRelease); err != nil {
		t.Fatal(err)
	}
	var firstPID int
	if err := first.NewRaw("SELECT pg_backend_pid()").Scan(ctx, &firstPID); err != nil {
		t.Fatal(err)
	}
	unpinned := make(chan error, 1)
	go func() { unpinned <- repo.SetMetadataEdition(ctx, releaseID, uuid.Nil, uuid.Nil) }()
	waitForPublicationNamespaceBlocker(t, ctx, db, firstPID, unpinned)
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-unpinned; err != nil {
		t.Fatal(err)
	}
	const stored = `SELECT admitted AND NOT pinned FROM metadata_edition WHERE release_id=? AND position_id IS NULL`
	var automatic bool
	if err := db.NewRaw(stored, releaseID).Scan(ctx, &automatic); err != nil || !automatic {
		t.Fatalf("unpin lost admitted state: %v %v", automatic, err)
	}
	if err := repo.SetCatalogPolicy(ctx, "local", 20, false); err != nil {
		t.Fatal(err)
	}
	if got, err := readMetadataEdition(ctx, db, releaseID, positionB); err != nil || got.ProviderReleaseID != localRelease {
		t.Fatalf("admitted album lost its edition: %+v, %v", got, err)
	}
	if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 10, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{localRelease, uuid.Nil} {
		if err := repo.SetMetadataEdition(ctx, releaseID, uuid.Nil, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.NewRaw(stored, releaseID).Scan(ctx, &automatic); err != nil || !automatic {
		t.Fatalf("offline unpin lost admitted state: %v %v", automatic, err)
	}
	offline, err := repo.ReadMetadataSource(ctx, releaseID)
	if err != nil || offline.Album.Pinned != nil || offline.Album.Disabled || offline.Album.Current == nil ||
		offline.Album.Current.ProviderReleaseID != localRelease || len(offline.Tracks) != 3 ||
		offline.Tracks[1].Current == nil || offline.Tracks[1].Current.ProviderReleaseID != localRelease {
		t.Fatalf("offline admitted source: %+v err=%v", offline, err)
	}
	if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 10, true); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetMetadataEdition(ctx, releaseID, positionB, localRelease); err == nil {
		t.Fatal("pinned Local without an exact position binding")
	}
	if err := repo.SetMetadataEdition(ctx, releaseID, uuid.Nil, uuid.New()); err == nil {
		t.Fatal("pinned an unbound release")
	}
	// Two positions share the admitted edition. A concurrent position pin
	// invalidates only the affected plan and must not wait for readers.
	admission, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Rollback()
	if err := admitMetadataEdition(ctx, admission, releaseID, positionA, localRelease); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout='2s'"); err != nil {
			return err
		}
		return admitMetadataEdition(ctx, tx, releaseID, positionB, localRelease)
	}); err != nil {
		t.Fatal(err)
	}
	digest, err := readMatchingRecheckProtection(ctx, admission, releaseID, positionA)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetMetadataEdition(ctx, releaseID, positionA, musicbrainzRelease); err != nil {
		t.Fatal(err)
	}
	if err := admitMetadataEdition(ctx, admission, releaseID, positionA, localRelease); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("accepted stale position edition: %v", err)
	}
	if err := admission.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got, err := readMetadataEdition(ctx, db, releaseID, positionA); err != nil || got.ProviderReleaseID != musicbrainzRelease {
		t.Fatalf("concurrent position pin: %+v, %v", got, err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return validateMatchingRecheckMoveProtection(ctx, tx, releaseID, positionA, matchingRecheckPublicationPredecessorWitness{LocalProtectionDigest: digest})
	}); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("accepted stale move protection after concurrent pin: %v", err)
	}

}
