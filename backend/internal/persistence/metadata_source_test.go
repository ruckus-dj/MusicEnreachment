package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

func TestMetadataSourceTokenTracksDecisionInputs(t *testing.T) {
	// A wrapped lock failure proves rollback, not a change to the preview.
	for _, code := range []string{"55P03", "40001", "40P01"} {
		err := errors.Join(ErrPublicationAdmissionConflict, &pgconn.PgError{Code: code})
		if !catalogConfirmationBusy(err) {
			t.Errorf("missed confirmation contention %s", code)
		}
	}
	if !catalogConfirmationBusy(ErrMatchingLocalCatalogLocked) || catalogConfirmationBusy(ErrPublicationAdmissionConflict) ||
		catalogConfirmationBusy(context.DeadlineExceeded) || catalogConfirmationBusy(&pgconn.PgError{Code: "08006"}) {
		t.Fatal("confirmation contention confused with stale input or an uncertain outcome")
	}

	release, edition, recording, providerTrack := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	album := metadataEditionSnapshot{MetadataEditionSettings: MetadataEditionSettings{
		Editions: []BoundMetadataEdition{{Code: "local", ProviderReleaseID: edition}},
		Selected: &edition, AlbumPin: &edition,
	}}
	policy := CatalogPolicy{Code: "local", Priority: 20, Enabled: true}
	row := metadataSourceRow{
		ID: uuid.New(), TrackID: uuid.New(), RecordingID: &recording,
		CoveredID: &edition, ProviderTrackID: &providerTrack, AlbumTrackID: providerTrack,
	}
	token := func(a metadataEditionSnapshot, p CatalogPolicy, r metadataSourceRow) string {
		t.Helper()
		value, err := metadataSourceToken(release, a, []CatalogPolicy{p}, []metadataSourceRow{r})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	want := token(album, policy, row)
	if want == "" || token(album, policy, row) != want {
		t.Fatal("unchanged metadata source did not produce a stable token")
	}
	// Keep the selected edition and coverage identical in every case.
	type inputs struct {
		album  metadataEditionSnapshot
		policy CatalogPolicy
		row    metadataSourceRow
	}
	for name, change := range map[string]func(*inputs){
		"decision":       func(i *inputs) { i.album.DecisionID = uuid.New() },
		"edge version":   func(i *inputs) { i.album.EdgeVersion = "changed" },
		"pin pair":       func(i *inputs) { i.row.PinTrackID = uuid.New() },
		"album gap":      func(i *inputs) { i.row.AlbumTrackID = uuid.Nil },
		"priority":       func(i *inputs) { i.policy.Priority++ },
		"enabled":        func(i *inputs) { i.policy.Enabled = false },
		"admitted":       func(i *inputs) { i.album.Admitted = true },
		"track owner":    func(i *inputs) { i.row.TrackID = uuid.New() },
		"recording":      func(i *inputs) { i.row.RecordingID = new(uuid.New()) },
		"provider track": func(i *inputs) { i.row.ProviderTrackID = new(uuid.New()) },
	} {
		changed := inputs{album, policy, row}
		change(&changed)
		if token(changed.album, changed.policy, changed.row) == want {
			t.Errorf("token ignored changed %s", name)
		}
	}

	identity := RecordingIdentityIntent{
		ReleaseID: release, RecordingID: recording, Provider: "local", CurrentID: uuid.New(), TargetID: uuid.New(),
	}
	scope := recordingIdentityScope{
		RecordingIdentityIntent: identity, ProviderID: localProviderID,
		OldEntityID: identity.CurrentID, TargetEntityID: identity.TargetID,
		OldKey: "previous", TargetKey: "next", MethodBefore: "automatic", OriginBefore: "matching",
	}
	if !identity.valid() || scope.bindingView(false) != nil {
		t.Fatal("Local preview must read its actual old owner")
	}
	view := scope.bindingView(true)
	if id := view.entity(localProviderID, recording); id == nil || *id != identity.TargetID ||
		view.method != "manual" || view.origin != nil || view.key != scope.TargetKey ||
		view.entity(uuid.New(), recording) != nil || view.entity(localProviderID, uuid.New()) != nil {
		t.Fatalf("Local substitution escaped its owner: %+v", view)
	}
	scope.AfterMove = true
	view = scope.bindingView(false)
	if scope.bindingView(true) != nil || view.entityID != identity.CurrentID || view.key != scope.OldKey ||
		view.method != scope.MethodBefore || view.origin == nil || *view.origin != scope.OriginBefore {
		t.Fatalf("post-move comparison lost original binding: %+v", view)
	}
	scope.AfterMove = false
	wrong := scope
	wrong.TargetEntityID = recording
	if cards, err := localIdentityCards(t.Context(), bun.Tx{}, wrong); err != nil || cards.Blocker != "target_unverified" {
		t.Fatalf("Local target confused with local owner: %+v %v", cards, err)
	}

	published := RecordingIdentityPosition{ReleaseID: release, PositionID: row.ID, RecordingID: recording, TrackID: row.TrackID}
	pub := TrackPublication{
		Epoch: uuid.New(), Generation: uuid.New(), RelativePath: "installed.flac",
		ActualMetadata: mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: map[string][]string{"TITLE": {"Installed"}}}),
		Ownership: mustPublicationJSON(PublicationCurrentOwnership{Version: 1, Identity: PublicationFileIdentity{
			SizeBytes: new(int64(10)), MTime: new(int64(20)), SHA256: want,
		}}),
	}
	if !published.installed(pub, "") || !published.Published || !published.OriginUnknown || published.Current == nil ||
		published.Current.Source != nil || published.Current.Generation != pub.Generation || published.Current.OutputEpoch != pub.Epoch ||
		published.Current.RelativePath != pub.RelativePath || !slices.Equal(published.Current.Tags["TITLE"], []string{"Installed"}) {
		t.Fatalf("unknown origin lost CURRENT: %+v", published)
	}
	unpublished := RecordingIdentityPosition{
		ReleaseID: uuid.New(), PositionID: uuid.New(), RecordingID: recording, TrackID: row.TrackID,
		Pending: true, PendingSource: &RecordingIdentityKey{"local", edition, providerTrack},
	}
	// Empty album evidence must fail before reading any SQL, including for
	// an unpublished neighbour sharing the very same local track.
	blocked := recordingIdentityPlan{scope: scope, preview: RecordingIdentityPreview{
		Positions: []RecordingIdentityPosition{published, unpublished},
	}}
	if err := blocked.project(t.Context(), bun.Tx{}, &LibraryRepository{}); err != nil {
		t.Fatal(err)
	}
	blocked.at(unpublished, "pending_unverified")
	expected := []RecordingIdentityBlocker{
		{Code: "projection_unverified"},
		{"projection_unverified", release, row.ID},
		{"pending_unverified", unpublished.ReleaseID, unpublished.PositionID},
		{"projection_unverified", unpublished.ReleaseID, unpublished.PositionID},
	}
	if !slices.Equal(blocked.preview.Blockers, expected) || blocked.preview.Positions[1].PendingProven ||
		blocked.preview.Positions[1].Current != nil || blocked.preview.Positions[1].Published {
		t.Fatalf("incomplete proof: %+v", blocked.preview)
	}
	for reason, code := range map[string]string{
		"protected_tags": "manual_conflict", "namespace_unconfirmed": "path_conflict",
		"current_unconfirmed": "missing_snapshot", "source_unavailable": "source_unavailable", "unknown": "projection_unverified",
	} {
		if got := identityProjectionBlocker(reason); got != code {
			t.Errorf("projection %q: got %q, want %q", reason, got, code)
		}
	}

	mb, mbTrack, exception := uuid.New(), uuid.New(), uuid.New()
	// A Local track can propose an MB recording independently of the accepted pair.
	for key, comparison := range map[string]string{mb.String(): "different", recording.String(): "same", "": "unknown"} {
		match := catalogMatchPlan{
			rows: []catalogMatchRow{{PositionID: row.ID, Proven: true, BoundLocalID: recording, BoundMBKey: key}},
			preview: CatalogMatchPreview{
				Positions: []CatalogMatchPosition{{PositionID: row.ID, Comparison: "unknown"}},
				Targets: []CatalogMatchTarget{{
					ProviderTrackID: providerTrack, Recording: catalogRecording("musicbrainz", mbTrack, recording.String(), ""),
				}},
			},
		}
		draft := CatalogMatchIntent{release, "local", edition, []CatalogMatchPair{{row.ID, providerTrack, true}}}
		if err := match.assign(draft, nil, false); err != nil {
			t.Fatal(err)
		}
		p := match.preview.Positions[0]
		if p.Comparison != comparison || (p.CurrentRecording == nil) != (key == "") || len(match.preview.Blockers) != 0 {
			t.Fatalf("Local target with MB binding %q: %+v", key, match.preview)
		}
	}
	current := &MetadataSourceKey{"local", edition, providerTrack}
	otherEdition := &MetadataSourceKey{"local", mb, providerTrack}
	removed := catalogMatchPlan{
		rows: []catalogMatchRow{{PositionID: row.ID, Proven: true, Manual: true}},
		preview: CatalogMatchPreview{
			Positions: []CatalogMatchPosition{{PositionID: row.ID, Before: current}},
		},
	}
	if err := removed.assign(CatalogMatchIntent{ReleaseID: release, Provider: "local", EditionID: edition}, nil, false); err != nil {
		t.Fatal(err)
	}
	gap := removed.preview.Positions[0]
	if gap.AssignmentBefore == nil || *gap.AssignmentBefore != "manual" || gap.AssignmentAfter != nil || gap.After != nil ||
		len(removed.preview.Blockers) != 1 || removed.preview.Blockers[0] != (CatalogMatchBlocker{row.ID, "incomplete_coverage"}) {
		t.Fatalf("removed draft pair: %+v", removed.preview)
	}
	for _, tc := range []struct {
		before             *MetadataSourceKey
		method, after      string
		explicit, approval bool
		changed, newManual int
	}{
		{nil, "", "manual", false, false, 1, 1},
		{otherEdition, "automatic", "manual", false, false, 1, 1},
		{otherEdition, "manual", "manual", false, true, 1, 0},
		{current, "automatic", "automatic", false, false, 0, 0},
		{current, "automatic", "manual", true, false, 0, 1},
		{current, "manual", "manual", true, false, 0, 0},
		{current, "manual", "manual", false, false, 0, 0},
	} {
		match := catalogMatchPlan{
			rows: []catalogMatchRow{{PositionID: row.ID, Proven: true, Manual: tc.method == "manual"}},
			preview: CatalogMatchPreview{
				Positions: []CatalogMatchPosition{{PositionID: row.ID, Before: tc.before}},
				Targets:   []CatalogMatchTarget{{ProviderTrackID: providerTrack}},
				Threshold: 0.9,
			},
		}
		draft := CatalogMatchIntent{release, "local", edition, []CatalogMatchPair{{row.ID, providerTrack, tc.explicit}}}
		if err := match.assign(draft, []CatalogMatchScore{{row.ID, providerTrack, 0.9, true}}, false); err != nil {
			t.Fatal(err)
		}
		p := match.preview.Positions[0]
		if len(match.preview.Blockers) != 0 || p.NeedsApproval != tc.approval || match.preview.NeedsApproval != tc.approval ||
			(p.AssignmentBefore == nil) != (tc.before == nil) || p.AssignmentBefore != nil && *p.AssignmentBefore != tc.method ||
			p.AssignmentAfter == nil || *p.AssignmentAfter != tc.after || match.changed != tc.changed || match.newManual != tc.newManual {
			t.Fatalf("assignment %+v: %+v, changed=%d new_manual=%d", tc, p, match.changed, match.newManual)
		}
	}
	album.AlbumVersion = "1"
	album.Current = &album.Editions[0]
	album.Editions = append(album.Editions, BoundMetadataEdition{Code: "musicbrainz", ProviderReleaseID: mb})
	snapshot := metadataSourceSnapshot{
		album:    album,
		policies: []CatalogPolicy{{Code: "musicbrainz", Priority: 20, Enabled: true}, policy},
		rows: []metadataSourceRow{
			row, {ID: row.ID, CoveredID: &mb, ProviderTrackID: &mbTrack},
			{ID: exception, Pinned: &edition, PinCode: "local", PinTrackID: uuid.New(), CoveredID: &edition, ProviderTrackID: new(uuid.New())},
		},
	}
	tracks := buildMetadataSource(album, snapshot.policies, snapshot.rows).Tracks
	intent := MetadataSourceIntent{ReleaseID: release}
	early := snapshot.simulate(intent, tracks).Selection
	if !early.Before.Pinned || early.After.Pinned || early.After.Saved != nil ||
		early.After.Effective == nil || early.After.Effective.ProviderReleaseID != mb {
		t.Fatalf("unpin before admission should delete the row and rank editions: %+v", early)
	}
	snapshot.album.AlbumPin = nil
	unchanged := snapshot.simulate(intent, tracks)
	selection := unchanged.Selection
	if selection.Before.Pinned || selection.After.Pinned || selection.Before.Saved == nil ||
		selection.Before.Saved.ProviderReleaseID != edition || !sameMetadataKey(selection.Before.Saved, selection.After.Saved) ||
		!sameMetadataKey(selection.Before.Effective, selection.After.Effective) || len(unchanged.Affected) != 0 {
		t.Fatalf("unpin changed an automatic row before admission: %+v", unchanged)
	}
	snapshot.album.AlbumPin, snapshot.album.Admitted = &edition, true
	preview := snapshot.simulate(intent, tracks)
	if len(preview.Affected) != 1 || preview.Affected[0].PositionID != row.ID ||
		preview.Affected[0].Before.Effective.ProviderTrackID != providerTrack ||
		preview.Affected[0].After.Effective.ProviderTrackID != mbTrack ||
		preview.Selection.After.Pinned || preview.Selection.After.Saved.ProviderReleaseID != mb {
		t.Fatalf("album unpin lost ranking, exact bindings or exception: %+v", preview)
	}
	snapshot.policies[0].Enabled, snapshot.policies[1].Enabled = false, false
	offline := snapshot.simulate(intent, tracks)
	if offline.Selection.After.Pinned || offline.Selection.After.Saved.ProviderReleaseID != edition ||
		len(offline.Affected) != 0 || offline.FileDiff == nil || len(offline.FileDiff) != 0 {
		t.Fatalf("offline unpin changed admitted output: %+v", offline)
	}
	intent.PositionID, intent.ProviderReleaseID = row.ID, edition
	fixed := snapshot.simulate(intent, tracks)
	if !fixed.Selection.After.Pinned || fixed.Selection.Before.Saved != nil || len(fixed.Affected) != 0 {
		t.Fatalf("pinning inherited edition should only change the decision: %+v", fixed)
	}
	intent.PositionID, intent.ProviderReleaseID = exception, mb
	if got := snapshot.simulate(intent, tracks); len(got.Blockers) == 0 {
		t.Fatal("position pin accepted a missing track binding")
	}
	intent.ProviderReleaseID = uuid.Nil
	snapshot.album.Selected, snapshot.album.Current = &mb, &album.Editions[1]
	hidden := uuid.New()
	snapshot.rows[2].AlbumTrackID = hidden
	inherited := snapshot.simulate(intent, tracks)
	if inherited.Selection.After.Saved != nil || inherited.Selection.After.Effective.ProviderReleaseID != mb ||
		inherited.Selection.After.Effective.ProviderTrackID != hidden || inherited.Selection.Before.Effective.ProviderTrackID != snapshot.rows[2].PinTrackID ||
		len(inherited.Affected) != 1 || inherited.Affected[0].PositionID != exception {
		t.Fatalf("position unpin did not restore the album decision: %+v", inherited)
	}

	// The live MB pair under the Local pin must not repair a saved gap.
	snapshot.rows[2].AlbumTrackID = uuid.Nil
	snapshot.rows = append(snapshot.rows, metadataSourceRow{ID: exception, CoveredID: &mb, ProviderTrackID: &hidden})
	if got := snapshot.simulate(intent, tracks); got.Selection.After.Effective.ProviderTrackID != uuid.Nil {
		t.Fatalf("unpin filled an accepted gap: %+v", got)
	}
	snapshot.album.AlbumPin = &mb
	snapshot.rows[0].AlbumTrackID = mbTrack
	intent.PositionID, intent.ProviderReleaseID = uuid.Nil, mb
	if got := snapshot.simulate(intent, tracks); !got.changesDecision() || len(got.Affected) != 0 || len(got.FileDiff) != 0 ||
		len(got.HiddenAlbumChanges) != 1 || got.HiddenAlbumChanges[0].PositionID != exception ||
		got.HiddenAlbumChanges[0].Before.Effective.ProviderTrackID != uuid.Nil ||
		got.HiddenAlbumChanges[0].After.Effective.ProviderTrackID != hidden {
		t.Fatalf("hidden pair must change only the album decision: %+v", got)
	}
	snapshot.rows[0].AlbumTrackID, snapshot.rows[2].AlbumTrackID = hidden, mbTrack
	swap := snapshot.simulate(intent, tracks)
	if !swap.changesDecision() || len(swap.Affected) != 1 || swap.Affected[0].PositionID != row.ID ||
		swap.Affected[0].Before.Effective.ProviderTrackID != hidden || swap.Affected[0].After.Effective.ProviderTrackID != mbTrack {
		t.Fatalf("same-edition swap lost the accepted pair or changed the pin: %+v", swap)
	}
	snapshot.album.Editions = album.Editions[:1]
	detached := buildMetadataSource(snapshot.album, snapshot.policies, snapshot.rows)
	if detached.Album.Current == nil || detached.Album.Current.ProviderReleaseID != mb || len(detached.Album.Choices) != 1 ||
		detached.Tracks[1].Current.ProviderReleaseID != edition {
		t.Fatalf("detached decision lost its independent selection: %+v", detached)
	}

	base := map[string]string{
		"ALBUM_ID": release.String(), "ALBUM_NAME": "Album", "ALBUM_ARTIST": "Artist",
		"ALBUM_ARTIST_ID": "artist", "DISC_NUMBER": "1", "TRACK_NUMBER": "1", "TRACK_NAME": "Track",
	}
	setReleaseMBIDTemplateTokens(base, &mb)
	local := metadataSourceCurrentTokens(base, nil, nil)
	components, err := publication.RenderPathFromTokens(publication.DefaultTemplate, "flac", local)
	if err != nil || !strings.Contains(strings.Join(components, "/"), "Album ["+release.String()+"]/") {
		t.Fatalf("CURRENT without MBID lost ALBUM_ID fallback: %v, %v", components, err)
	}
	for _, key := range []string{"ALBUM_MBID", "ALBUM_MBID_PART"} {
		if _, ok := local[key]; ok || base[key] == "" {
			t.Fatalf("unexpected CURRENT or target token %s: %v, %v", key, local, base)
		}
	}
	previous := metadataSourceCurrentTokens(base, map[string][]string{"MUSICBRAINZ_ALBUMID": {edition.String()}}, nil)
	if previous["ALBUM_MBID"] != edition.String() || previous["ALBUM_MBID_PART"] != edition.String()[:8] {
		t.Fatalf("lost CURRENT release identity: %v", previous)
	}
	delta := &PublicationMusicBrainzDelta{
		BeforePathTokens: map[string]string{"ALBUM_MBID_PART": local["ALBUM_MBID_PART"], "ALBUM_YEAR": "2020"},
		AfterPathTokens:  map[string]string{"ALBUM_MBID_PART": base["ALBUM_MBID_PART"], "ALBUM_YEAR": ""},
	}
	omitEmptyPathTokens(delta)
	if len(delta.BeforePathTokens) != 1 || delta.BeforePathTokens["ALBUM_YEAR"] != "2020" ||
		len(delta.AfterPathTokens) != 1 || delta.AfterPathTokens["ALBUM_MBID_PART"] != mb.String()[:8] {
		t.Fatalf("invalid path delta: %+v", delta)
	}

	first := &LibraryFirstPublicationContext{}
	fields := map[string]librarymetadata.FieldValue{}
	first.Metadata.Position.Envelope = librarymetadata.Envelope{Scope: librarymetadata.ScopePosition, Desired: fields}
	const text = "[00:01.00]keep"
	withLyrics := map[string][]string{"LYRICS": {text}}
	fields["synced_lyrics"] = librarymetadata.ManualFieldValue(librarymetadata.StateValue, text, true)
	if !metadataSourceManualFieldsPreserved(first, false, withLyrics, withLyrics) ||
		metadataSourceManualFieldsPreserved(first, false, withLyrics, nil) ||
		metadataSourceManualFieldsPreserved(first, false, nil, nil) {
		t.Fatal("manual lyrics require unchanged, exact CURRENT text")
	}
	fields["synced_lyrics"] = librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
	if !metadataSourceManualFieldsPreserved(first, false, nil, nil) ||
		metadataSourceManualFieldsPreserved(first, false, withLyrics, withLyrics) {
		t.Fatal("manual lyrics clear requires absent lyrics")
	}
	fields["title"] = librarymetadata.ManualFieldValue(librarymetadata.StateValue, "keep", true)
	if metadataSourceManualFieldsPreserved(first, false, nil, nil) || len(fields) != 2 {
		t.Fatal("lyrics handling lost manual field protection")
	}

	before := map[string][]string{"TITLE": {"old"}, "LABEL": {"old"}, "LYRICS": {"keep"}, "CUSTOM": {"keep"}}
	after := map[string][]string{"TITLE": {"new"}, "GENRE": {"new"}, "LYRICS": {"keep"}, "CUSTOM": {"keep"}}
	diff := metadataTagChanges(before, after)
	if len(diff) != 3 || diff["LABEL"].After == nil || len(diff["LABEL"].After) != 0 ||
		diff["TITLE"].Before[0] != "old" || diff["TITLE"].After[0] != "new" || diff["GENRE"].Before == nil ||
		len(metadataTagChanges(before, before)) != 0 {
		t.Fatalf("unexpected file changes: %+v", diff)
	}
	if !metadataManagedChanges(before, after, diff) {
		t.Fatal("managed replacement rejected")
	}
	for _, key := range []string{"LYRICS", "CUSTOM"} {
		delete(after, key)
		if metadataManagedChanges(before, after, metadataTagChanges(before, after)) {
			t.Fatalf("accepted removal of %s", key)
		}
		after[key] = before[key]
	}
	request, epoch, generation := uuid.New(), uuid.New(), uuid.New()
	move := MetadataSourceFileDiff{PositionID: row.ID, BeforePath: "A.flac", AfterPath: "B [deadbeef].flac"}
	other := MetadataSourceFileDiff{PositionID: exception, BeforePath: "B.flac", AfterPath: "C.flac"}
	for _, order := range [][]MetadataSourceFileDiff{{move, other}, {other, move}} {
		batch := MetadataSourcePreview{FileDiff: order}
		batch.blockReleasedPaths(map[string]bool{"B.flac": true})
		if len(batch.Blockers) != 1 || batch.Blockers[0].PositionID != exception {
			t.Fatalf("order-dependent suffix accepted: %+v", batch)
		}
	}
	provider := PublicationProviderTagInput{
		MetadataSource:    PublicationMetadataSource{localProviderID, edition, providerTrack},
		CheckLyrics:       true,
		Current:           PublicationCurrentWitness{Generation: generation, Tags: before},
		Refresh:           &PublicationProviderTagRefresh{MetadataRequestID: request, LocalEditionID: edition, TargetRelativePath: "New.flac"},
		AuthorityRevision: want,
	}
	keep := PublicationPreparedLyrics{Source: "none", KeepCurrent: true, InputDigest: want}
	digest, err := metadataDigest(want, "", diff, keep)
	if err != nil {
		t.Fatal(err)
	}
	approval := MetadataSourceGuard{
		PositionID: row.ID, OutputEpoch: epoch, Generation: generation,
		ProviderID: localProviderID, EditionID: edition, ProviderTrackID: providerTrack,
		RequestID: request, Scope: localReviewScope, PlanDigest: digest, TargetPath: "New.flac", Lyrics: keep,
	}
	if !approval.Matches(epoch, row.ID, &provider, after) || approval.Matches(epoch, row.ID, &provider, before) {
		t.Fatal("guard must match the complete reviewed tag diff")
	}
	for name, modify := range map[string]func(*MetadataSourceGuard){
		"lyrics":     func(g *MetadataSourceGuard) { g.Lyrics.WarningCode = "lyrics_lookup_failed" },
		"request":    func(g *MetadataSourceGuard) { g.RequestID = uuid.New() },
		"generation": func(g *MetadataSourceGuard) { g.Generation = uuid.New() },
		"scope":      func(g *MetadataSourceGuard) { g.Scope = musicbrainzMetadataReconciliationScope },
		"provider":   func(g *MetadataSourceGuard) { g.ProviderID = uuid.New() },
		"track":      func(g *MetadataSourceGuard) { g.ProviderTrackID = uuid.New() },
		"incomplete": func(g *MetadataSourceGuard) { g.ProviderTrackID = uuid.Nil },
		"edition":    func(g *MetadataSourceGuard) { g.EditionID = uuid.New() },
		"path":       func(g *MetadataSourceGuard) { g.TargetPath = "New [deadbeef].flac" },
	} {
		changed := approval
		modify(&changed)
		if changed.Matches(epoch, row.ID, &provider, after) {
			t.Fatalf("accepted changed %s", name)
		}
	}
	// A known MB file can need only a move. Omitted label-info cannot
	// authorize a removal, even with a field evidence entry.
	card := publicationTagProjectionFixture()
	card.Position.ID = mbTrack
	card.Release.FieldEvidence["label-info"] = catalogdb.FieldEvidence{}
	origin := PublicationMetadataSource{uuid.New(), mb, mbTrack}
	choice := metadataEdition{ProviderID: origin.ProviderID, ProviderReleaseID: mb, ProviderTrackID: mbTrack}
	mbTags := map[string][]string{"CATALOGNUMBER": {"MB-1"}}
	project := func(source PublicationMetadataSource) *PublicationMusicBrainzDelta {
		t.Helper()
		d, err := metadataProjectionDelta(&card, base, mbTags, nil, `album/{ALBUM_MBID_PART | "track"}.{EXT}`,
			"album/track.flac", source.requiresFullProjection(choice))
		if err != nil || d == nil || d.AfterPathTokens["ALBUM_MBID_PART"] != mb.String()[:8] {
			t.Fatalf("MB move from %+v: %+v, %v", source, d, err)
		}
		return d
	}
	refresh := project(origin)
	if refresh.CatalogSwitch || len(refresh.AfterTags) != 0 {
		t.Fatalf("omitted label-info changed tags: %+v", refresh)
	}
	for _, source := range []PublicationMetadataSource{
		{origin.ProviderID, mb, uuid.Nil},
		{origin.ProviderID, mb, uuid.New()},
		{origin.ProviderID, uuid.New(), mbTrack},
	} {
		full := project(source)
		if !full.CatalogSwitch || full.AfterTags["CATALOGNUMBER"] == nil || len(full.AfterTags["CATALOGNUMBER"]) != 0 {
			t.Fatalf("expected full projection from %+v: %+v", source, full)
		}
	}
	card.Release.Fields = json.RawMessage(`{"label-info":[]}`)
	refresh = project(origin)
	if refresh.CatalogSwitch || len(refresh.AfterTags) != 1 || refresh.AfterTags["CATALOGNUMBER"] == nil ||
		len(refresh.AfterTags["CATALOGNUMBER"]) != 0 || !slices.Equal(refresh.BeforeTags["CATALOGNUMBER"], mbTags["CATALOGNUMBER"]) {
		t.Fatalf("explicit clear must remove only the installed catalog number: %+v", refresh)
	}
	raw, err := json.Marshal(refresh)
	if err != nil {
		t.Fatal(err)
	}
	var restored PublicationMusicBrainzDelta
	if err := json.Unmarshal(raw, &restored); err != nil || restored.CatalogSwitch || restored.Digest() != project(origin).Digest() {
		t.Fatalf("restored MB delta differs from recomputed refresh: %+v, %v", restored, err)
	}
	guarded := approval
	guarded.Scope = musicbrainzMetadataReconciliationScope
	guarded.ProviderID, guarded.EditionID, guarded.ProviderTrackID = origin.ProviderID, mb, mbTrack
	guarded.TargetPath = "album/" + mb.String()[:8] + ".flac"
	bounded := provider
	bounded.MetadataSource, bounded.Current.Tags = origin, mbTags
	bounded.Refresh = &PublicationProviderTagRefresh{
		MetadataRequestID: request, TargetRelativePath: guarded.TargetPath, TrackKey: restored.TrackKey, DeltaDigest: restored.Digest(),
	}
	guarded.PlanDigest, err = guarded.planDigest(want, refresh.Digest(), metadataTagChanges(mbTags, refresh.AfterTags), false)
	if err != nil || !guarded.Matches(epoch, row.ID, &bounded, restored.AfterTags) {
		t.Fatalf("bounded MB guard rejected its reviewed delta: %v", err)
	}
	bounded.Refresh.CatalogSwitch = true
	if guarded.Matches(epoch, row.ID, &bounded, refresh.AfterTags) {
		t.Fatal("same digest authorized a different projection mode")
	}
	preview.Token = want
	if !preview.accepts(want, false) || preview.accepts("stale", true) {
		t.Fatal("empty file plan should require only a fresh token")
	}
	preview.FileDiff = []MetadataSourceFileDiff{{Lyrics: MetadataSourceLyrics{State: "preparing", Effect: "pending"}}}
	if preview.accepts(want, true) || len(preview.Blockers) != 0 {
		t.Fatal("pending preparation must independently prevent confirmation")
	}
	witness := provider.Current
	witness.Assets.Lyrics = PublicationLyricsOutcome{State: PublicationAssetEmbedded, Format: "plain", SHA256: testAssetDigest("keep")}
	for _, mode := range []string{"synced", "any"} {
		current := PublicationAssetCurrentInput{LyricsMode: mode, KeepLyrics: true, LyricsLookupKey: want}
		plan := metadataLyricsPlan{current: current, input: PublicationInputs{ProviderTags: &PublicationProviderTagInput{Current: witness, CheckLyrics: true}, DesiredTags: after}}
		item := &preview.FileDiff[0]
		receipt, err := plan.resolve(t.Context(), bun.Tx{}, false, item)
		if err != nil || !receipt.KeepCurrent || receipt.LookupKey != "" || item.Lyrics != (MetadataSourceLyrics{State: "disabled", Effect: "keep"}) {
			t.Fatalf("disabled provider changed CURRENT in %s: %+v %+v", mode, receipt, item)
		}
		current.KeepLyrics, current.LRCLIBEnabled = false, true
		failed := metadataLyricsFailure(current, witness, "lyrics_lookup_failed")
		output, _, err := plan.input.ProviderOutput(&failed)
		if err != nil || failed.LookupKey != "" || failed.SHA256 != "" || failed.Lyrics != "" ||
			failed.KeepCurrent != (mode == "any") || (len(output["LYRICS"]) == 0) != (mode == "synced") {
			t.Fatalf("failure in %s: %+v %v", mode, failed, err)
		}
	}
	plan := metadataLyricsPlan{input: PublicationInputs{ProviderTags: &provider, DesiredTags: after}}
	plan.current.LyricsMode, plan.current.LRCLIBEnabled = "any", true
	plan.current.LyricsMatch = LyricsMatchForTags(map[string][]string{"TITLE": {"Final"}, "ARTIST": {"Artist"}}, 123.25, plan.current.LyricsMatch)
	lookup := metadataLyricsLookupDigest(plan.current)
	revised := plan.current
	revised.LyricsRevision++
	if metadataLyricsLookupDigest(revised) != lookup || PublicationFirstLyricsInputDigest(revised) == PublicationFirstLyricsInputDigest(plan.current) {
		t.Fatal("genre revision must invalidate approval without invalidating preparation")
	}
	for name, modify := range map[string]func(*PublicationAssetCurrentInput){
		"manual": func(c *PublicationAssetCurrentInput) { c.KeepLyrics = true },
		"mode":   func(c *PublicationAssetCurrentInput) { c.LyricsMode = "plain" },
		"credit": func(c *PublicationAssetCurrentInput) { c.LyricsMatch.FallbackArtist = "Other" },
		"key":    func(c *PublicationAssetCurrentInput) { c.LyricsLookupKey = want },
	} {
		changed := revised
		modify(&changed)
		if metadataLyricsLookupDigest(changed) == lookup {
			t.Fatalf("reused preparation after changing %s", name)
		}
	}
	absent := PublicationLyricsOutcome{State: PublicationAssetAbsent}
	empty := provider
	empty.Current.Tags = map[string][]string{"TITLE": {"Final"}, "ARTIST": {"Artist"}}
	empty.Current.Assets = PublicationAssetOutcomes{
		Version: PublicationAssetOutcomesVersion,
		Cover:   PublicationCoverOutcome{State: PublicationAssetAbsent},
		Lyrics:  absent,
	}
	input := PublicationInputs{ProviderTags: &empty}
	failure := metadataLyricsFailure(revised, empty.Current, "lyrics_lookup_failed")
	failure.InputDigest = PublicationFirstLyricsInputDigest(revised)
	guard := MetadataSourceGuard{Lyrics: failure}
	if !guard.acceptsLyrics(revised, empty.Current) || guard.acceptsLyrics(plan.current, empty.Current) {
		t.Fatal("guard must bind the full revision")
	}
	attempt := &TrackPublicationAttempt{CandidateGeneration: uuid.New(), PreparedLyrics: &failure}
	legacy := &TrackPublication{Generation: generation}
	summary := guardedAbsentLyricsWarning(input, legacy, attempt, absent)
	installed := LibraryPublicationCurrent{
		Record:        TrackPublication{Generation: attempt.CandidateGeneration},
		Metadata:      PublicationCommitMetadata{Version: 1, Tags: empty.Current.Tags},
		Assets:        empty.Current.Assets,
		InitialLyrics: summary,
	}
	if key, ok := installed.LyricsRetryKey(); !ok || key != "" || summary == nil ||
		summary.AuthorityState != string(librarymetadata.StateAbsent) || summary.ResolutionWarningCode != failure.WarningCode ||
		summary.LookupKey != "" || summary.AuthorityProvenance != "" {
		t.Fatalf("failed lookup must remain retryable without claiming a prior answer: %+v", summary)
	}
	if guardedAbsentLyricsWarning(plan.input, legacy, attempt, absent) != nil ||
		guardedAbsentLyricsWarning(input, legacy, attempt, witness.Assets.Lyrics) != nil {
		t.Fatal("assumed absence despite CURRENT text or installed lyrics")
	}
	empty.Refresh = nil
	if guardedAbsentLyricsWarning(input, legacy, attempt, absent) != nil {
		t.Fatal("unguarded rewrite acquired a lyrics warning")
	}
	answer := PublicationPreparedLyrics{Source: "none", Mode: "any", LookupKey: PublicationLyricsKey(plan.current.LyricsMatch, "any")}
	for _, warning := range []string{"", "lyrics_instrumental"} {
		answer.WarningCode = warning
		output, _, err := plan.input.ProviderOutput(&answer)
		removed, changed := metadataTagChanges(before, output)["LYRICS"]
		if err != nil || !plan.validReply(answer) || !changed || len(removed.After) != 0 || removed.After == nil {
			t.Fatalf("confirmed removal %q: %+v %v", warning, removed, err)
		}
	}
	plan.current.LyricsMatch.Duration = 0
	if plan.validReply(answer) {
		t.Fatal("accepted a reply without a measured duration")
	}
	answer.MeasuredDuration = 123.25
	if !plan.validReply(answer) {
		t.Fatal("lost the exact measured lookup key")
	}
	plan.current.LyricsMatch.Title = "Changed"
	if plan.validReply(answer) {
		t.Fatal("accepted an obsolete response")
	}
	preview.RequiresFullProjection = true
	if preview.accepts(want, false) || !preview.accepts(want, true) {
		t.Fatal("full projection requires explicit consent")
	}
	preview.block(row.ID, "manual_fields")
	if preview.accepts(want, true) {
		t.Fatal("consent bypassed a manual-field blocker")
	}
	withConsent, err := metadataDigest(intent, want, true)
	if err != nil {
		t.Fatal(err)
	}
	withoutConsent, err := metadataDigest(intent, want, false)
	if err != nil || withConsent == withoutConsent {
		t.Fatal("receipt did not distinguish consent")
	}
}
