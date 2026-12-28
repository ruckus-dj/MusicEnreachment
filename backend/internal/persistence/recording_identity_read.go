package persistence

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func recordingIdentityReleases(ctx context.Context, tx bun.Tx, i RecordingIdentityIntent) ([]uuid.UUID, error) {
	var releases []uuid.UUID
	if err := tx.NewRaw(`SELECT DISTINCT release_id FROM release_track WHERE recording_id=? ORDER BY release_id`,
		i.RecordingID).Scan(ctx, &releases); err != nil {
		return nil, err
	}
	if !slices.Contains(releases, i.ReleaseID) {
		return nil, sql.ErrNoRows
	}
	var published bool
	if err := tx.NewRaw(matchingAlbumCurrentSQL, i.ReleaseID).Scan(ctx, &published); err != nil {
		return nil, err
	}
	if !published {
		return nil, sql.ErrNoRows
	}
	return releases, nil
}

func identityKey(key *MetadataSourceKey) *RecordingIdentityKey {
	if key == nil || key.ProviderTrackID == uuid.Nil {
		return nil
	}
	return &RecordingIdentityKey{key.Provider, key.ProviderReleaseID, key.ProviderTrackID}
}

func (plan *recordingIdentityPlan) readAlbum(ctx context.Context, tx bun.Tx, id uuid.UUID) error {
	var snapshot metadataSourceSnapshot
	state, err := snapshot.read(ctx, tx, id)
	if err != nil {
		return err
	}
	s := plan.scope
	album := recordingIdentityAlbum{ReleaseID: id}
	inputs := &album.Inputs
	inputs.planner = plan.planner
	if err := inputs.read(ctx, tx, id, s.Source); err != nil {
		return err
	}
	if err := tx.NewRaw(catalogMatchRowsSQL, s.ProviderID, s.ProviderID, s.Source.ID, localProviderID, id).
		Scan(ctx, &album.Rows); err != nil {
		return err
	}
	if len(album.Rows) != len(state.Tracks) {
		return ErrRecordingIdentityStale
	}
	current := make(map[uuid.UUID]TrackPublication)
	for _, pub := range inputs.Current {
		current[pub.PositionID] = pub
	}
	guards := make(map[uuid.UUID]MetadataSourceGuard)
	for _, guard := range inputs.Guards {
		guards[guard.PositionID] = guard
	}
	start := len(plan.preview.Positions)
	for j, row := range album.Rows {
		track := state.Tracks[j]
		if track.ID != row.PositionID {
			return ErrRecordingIdentityStale
		}
		if row.RecordingID != s.RecordingID {
			continue
		}
		p := RecordingIdentityPosition{
			ReleaseID: id, PositionID: track.ID, TrackID: row.TrackID, RecordingID: row.RecordingID,
			Medium: track.Medium, Position: track.Position, Pending: row.Pending || row.Busy,
			Effective: identityKey(snapshot.accepted(track.ID, track.Pinned)),
			Effects:   RecordingIdentityEffects{File: "blocked"},
		}
		if row.OldTrack != uuid.Nil {
			p.Live = &RecordingIdentityKey{s.Provider, row.OldEdition, row.OldTrack}
		}
		if snapshot.album.DecisionID != uuid.Nil {
			p.Album = identityKey(snapshot.accepted(track.ID, nil))
		}
		if track.Pinned != nil {
			p.Pin = p.Effective
		}
		if guard, ok := guards[track.ID]; ok && row.GuardCode != "" {
			p.PendingSource = &RecordingIdentityKey{row.GuardCode, guard.EditionID, guard.ProviderTrackID}
		}
		if pub, ok := current[track.ID]; ok {
			if !p.installed(pub, row.Origin) {
				plan.at(p, "missing_snapshot")
			}
		}
		if !row.Proven || p.TrackID == uuid.Nil || p.PositionID == uuid.Nil || inputs.Epoch == uuid.Nil ||
			track.Pinned != nil && p.Pin == nil {
			plan.at(p, "missing_snapshot")
		}
		if p.Pending && (!row.GuardValid || p.PendingSource == nil || !p.Published) {
			plan.at(p, "pending_unverified")
		}
		if inputs.Active {
			plan.at(p, "review_pending")
		}
		if row.Busy {
			plan.at(p, "active_publication")
		}
		plan.preview.Positions = append(plan.preview.Positions, p)
	}
	if len(plan.preview.Positions) == start {
		return ErrRecordingIdentityStale
	}
	plan.albums = append(plan.albums, album)
	plan.maps = append(plan.maps, state.Token)
	return nil
}

func (p *RecordingIdentityPosition) installed(pub TrackPublication, provider string) bool {
	var tags PublicationCommitMetadata
	var ownership PublicationCurrentOwnership
	valid := strictMetadata(pub.ActualMetadata, &tags) == nil && tags.Version == 1 && tags.Tags != nil
	for _, values := range tags.Tags {
		if values == nil {
			valid = false
		}
	}
	if !valid {
		tags.Tags = map[string][]string{}
	}
	p.Published = true
	p.Current = &RecordingIdentityCurrent{
		OutputEpoch: pub.Epoch, Generation: pub.Generation, RelativePath: pub.RelativePath, Tags: tags.Tags,
	}
	origin := PublicationMetadataSource{pub.MetadataProviderID, pub.MetadataReleaseID, pub.MetadataTrackID}
	p.OriginUnknown = !origin.complete() || provider == ""
	if !p.OriginUnknown {
		p.Current.Source = &RecordingIdentityKey{provider, origin.EditionID, origin.ProviderTrackID}
	}
	return valid && pub.Generation != uuid.Nil && frozenPublicationRelativePath(pub.RelativePath) &&
		decodePublicationCurrentContract(pub.Ownership, &ownership) == nil && validInstalledPublicationOwnership(ownership)
}

func (plan *recordingIdentityPlan) readOwners(ctx context.Context, tx bun.Tx) error {
	s, v := &plan.scope, &plan.preview
	o, err := readRecordingIdentityOwners(ctx, tx, s.RecordingIdentityIntent)
	if errors.Is(err, sql.ErrNoRows) {
		plan.block("source_unavailable")
	} else if err != nil {
		return err
	}
	plan.owners = o
	s.ProviderID, s.OldEntityID, s.TargetEntityID = o.ProviderID, o.OldEntityID, o.TargetEntityID
	s.OldKey, s.TargetKey = o.OldKey, o.TargetKey
	s.MethodBefore, s.OriginBefore = o.Method, o.Origin
	v.Current = RecordingIdentityRecording{s.Provider, s.CurrentID, o.OldTitle}
	v.Target = RecordingIdentityRecording{s.Provider, s.TargetID, o.TargetTitle}
	v.MethodBefore, v.NeedsApproval = o.Method, o.Method == "manual"
	if err := CheckCatalogEnabled(ctx, tx, s.Provider); errors.Is(err, ErrCatalogDisabled) {
		plan.block("source_unavailable")
	} else if err != nil {
		return err
	}
	if s.Provider == "musicbrainz" && (s.Source.ID == uuid.Nil || s.Source.ProviderID != s.ProviderID) {
		plan.block("source_unavailable")
	}
	if o.OldOwner != s.RecordingID || o.OldEntityID == uuid.Nil || o.OldKey == "" ||
		o.Method != "automatic" && o.Method != "manual" {
		plan.block("binding_changed")
	}
	if o.TargetEntityID == uuid.Nil || o.TargetKey == "" || o.Aliased {
		plan.block("target_unverified")
	}
	if o.TargetOwner != uuid.Nil {
		plan.block("target_owned")
	}
	return nil
}
