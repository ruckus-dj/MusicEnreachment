//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

func TestMatchingRecheckNoOpProofCurrentAndProjection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	fixture := prepareBoundPublicationProvider(t, f)
	// A manual binding alone does not protect tags. Explicit local authority
	// must survive even when the accepted provider projection differs.
	if _, err := f.db.ExecContext(ctx, `UPDATE local_track SET metadata=jsonb_set(metadata, '{local_metadata}',
		'{"version":1,"scope":"track","desired":{"title":{"state":"value","value":"Manual title","authority":"manual","provenance":{"kind":"manual"}}}}'::jsonb,true)
		WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, fixture.position); err != nil {
		t.Fatal(err)
	}
	result := publicationResultForFixture(f)
	if committed, err := fixture.repo.CommitPublicationResult(ctx, f.guard, result); err != nil || !committed {
		t.Fatalf("seed CURRENT: committed=%v err=%v", committed, err)
	}
	library, err := fixture.repo.ReadLibraryPublicationContext(ctx, fixture.release, fixture.position)
	if err != nil || library == nil || library.Current == nil {
		t.Fatalf("read CURRENT: %+v, %v", library, err)
	}
	current := library.Current
	snapshot, err := fixture.repo.ReadPublicationProviderTagContextForPosition(ctx, fixture.release, fixture.position,
		fixture.source.Endpoint, fixture.source.ConfigurationIdentity)
	if err != nil || snapshot == nil {
		t.Fatalf("read provider context: %+v, %v", snapshot, err)
	}
	snapshot.OutputContainer = current.Audio.Facts.Container
	protection, err := BuildPublicationProviderTagProtection(snapshot)
	if err != nil || !slices.Contains(protection.Keys, "TITLE") {
		t.Fatalf("manual title protection = %+v, %v", protection, err)
	}
	local := map[string][]string{"TITLE": {"Manual title"}, "X-USER": {"keep"}}
	accepted, err := BuildMusicBrainzReconciliationProjection(*snapshot, local, true)
	if err != nil {
		t.Fatal(err)
	}
	tags, err := publication.ApplyProviderTagPatch(local, accepted.Tags, protection.Keys)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tags["TITLE"], []string{"Manual title"}) {
		t.Fatalf("manual title was not protected: %v", tags)
	}
	projection, err := BuildMusicBrainzReconciliationProjection(*snapshot, tags, true)
	if err != nil {
		t.Fatal(err)
	}
	metadata := PublicationCommitMetadata{Version: 1, Tags: tags}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication SET actual_metadata=?::jsonb WHERE position_id=?`,
		string(mustPublicationJSON(metadata)), fixture.position); err != nil {
		t.Fatal(err)
	}
	var row TrackPublication
	if err := f.db.NewSelect().Model(&row).Where("position_id=?", fixture.position).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	proof := MatchingRecheckNoOpProof{
		PositionID: fixture.position, ExpectedReleaseID: fixture.release, ExpectedEpoch: f.guard.Epoch,
		Current: PublicationCurrentWitness{Generation: current.Record.Generation, RelativePath: current.Record.RelativePath,
			Ownership: current.Ownership.Identity, AudioFacts: current.Audio.Facts, Assets: current.Assets, Tags: tags},
		ProviderSourceID: fixture.source.ID, Endpoint: fixture.source.Endpoint,
		ConfigurationIdentity: fixture.source.ConfigurationIdentity, AuthorityRevision: snapshot.Digest,
		Patch: projection.Tags, Notices: projection.Notices, ProtectedKeys: protection.Keys,
	}
	validate := func(p MatchingRecheckNoOpProof, c TrackPublication) error {
		return f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validateMatchingRecheckNoOpProofTx(ctx, tx, p, c, fixture.release, f.guard.Epoch)
		})
	}
	if err := validate(proof, row); err != nil {
		t.Fatalf("unchanged protected projection rejected: %v", err)
	}
	member := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	incumbent := matchingLocalRecheckSnapshot{Sources: []matchingLocalRecheckSnapshotSource{{
		ReleaseTrackID: fixture.position, Capture: IncomingGroupingCapture{VariantID: &member},
	}}}
	destinations := map[domain.MediaVariantID]uuid.UUID{member: fixture.position}
	plan := MatchingRecheckPublicationPlan{NoOps: []MatchingRecheckNoOpProof{proof}}
	// No-op validation needs neither row locks nor a write to the publication
	// slot. PostgreSQL rejects both in this read-only transaction.
	if err := f.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		return validateMatchingRecheckPublicationPlanTx(ctx, tx, incumbent, destinations, f.guard.Epoch, plan)
	}); err != nil {
		t.Fatalf("same-position plan rejected unchanged no-op: %v", err)
	}
	drifted := row
	drifted.Generation = uuid.New()
	if err := validate(proof, drifted); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("drifted generation accepted: %v", err)
	}
	drifted = row
	drifted.ActualMetadata = mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: map[string][]string{"TITLE": {"changed"}}})
	if err := validate(proof, drifted); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("drifted CURRENT tags accepted: %v", err)
	}
	changedProof := proof
	changedProof.Patch = map[string][]string{"TITLE": {"drifted projection"}}
	if err := validate(changedProof, row); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("drifted provider projection accepted: %v", err)
	}
	// Even an exact CURRENT witness and exact accepted projection are not a
	// proof when applying that projection would change an unprotected tag.
	var unprotected string
	for key, values := range accepted.Tags {
		if !slices.Contains(protection.Keys, key) && len(values) > 0 {
			unprotected = key
			break
		}
	}
	if unprotected == "" {
		t.Fatal("fixture has no unprotected projected tag")
	}
	changedTags := make(map[string][]string, len(tags))
	for key, values := range tags {
		changedTags[key] = values
	}
	changedTags[unprotected] = []string{"not the provider value"}
	changedProof = proof
	changedProof.Current.Tags = changedTags
	changed, err := BuildMusicBrainzReconciliationProjection(*snapshot, changedTags, true)
	if err != nil {
		t.Fatal(err)
	}
	changedProof.Patch = changed.Tags
	drifted = row
	drifted.ActualMetadata = mustPublicationJSON(PublicationCommitMetadata{Version: 1, Tags: changedTags})
	if err := validate(changedProof, drifted); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("tag-changing projection accepted as a no-op: %v", err)
	}
	updated, err := f.db.ExecContext(ctx, `UPDATE provider_source_entity
		SET fields=jsonb_set(fields,'{disambiguation}','"Deluxe Edition"'::jsonb,true),
		    field_evidence=field_evidence || '{"disambiguation":{"authority":4,"fetch_order":2}}'::jsonb
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source.ID, fixture.releaseKey)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := updated.RowsAffected(); err != nil || count != 1 {
		t.Fatalf("update accepted release evidence: rows=%d err=%v", count, err)
	}
	refreshed, err := fixture.repo.ReadPublicationProviderTagContextForPosition(ctx, fixture.release, fixture.position,
		fixture.source.Endpoint, fixture.source.ConfigurationIdentity)
	if err != nil || refreshed == nil || refreshed.Digest == snapshot.Digest {
		t.Fatalf("accepted authority did not change: %+v, %v", refreshed, err)
	}
	refreshed.OutputContainer = current.Audio.Facts.Container
	refreshedProjection, err := BuildMusicBrainzReconciliationProjection(*refreshed, tags, true)
	if err != nil || reflect.DeepEqual(refreshedProjection.Tags, projection.Tags) {
		t.Fatalf("accepted projection did not change: %+v, %v", refreshedProjection, err)
	}
	if err := validate(proof, row); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("drifted accepted provider authority accepted: %v", err)
	}
}
