package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

const localReviewScope = "local_album_review"

func hasLocalReviewScope(ctx context.Context, tx bun.Tx, positionID, epoch uuid.UUID) (bool, error) {
	var pending bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_reconciliation_dirty_scope d
 JOIN publication_reconciliation_request req USING(output_epoch,position_id)
 JOIN release_track r ON r.id=d.position_id JOIN local_release album ON album.id=r.release_id
 WHERE d.position_id=? AND d.output_epoch=? AND d.scope=?
 AND d.generation>req.reconciled_generation AND d.generation<=req.requested_generation
 AND NOT (`+activeAlbumReviewSQL+`))`, positionID, epoch, localReviewScope).Scan(ctx, &pending)
	return pending, err
}

// LocalReviewTagInput projects the entire selected edition. Its path is only
// a candidate until the namespace planner has accounted for collisions.
func LocalReviewTagInput(first *LibraryFirstPublicationContext, template string) (PublicationProviderTagInput, map[string][]string, error) {
	var input PublicationProviderTagInput
	if first == nil || first.Library == nil || first.Library.Current == nil || first.MetadataEdition != "local" ||
		first.MetadataReleaseID == uuid.Nil || first.MetadataTrackID == uuid.Nil || first.FirstPositionTitle == nil || len(first.Blockers) != 0 ||
		first.providerFacts == nil || first.providerFacts.TrackNumber == nil {
		return input, nil, ErrLocalOutputUnconfirmed
	}
	current := first.Library.Current
	tags := WithFirstPublicationTitle(first).Tags
	tags.OutputContainer = current.Audio.Facts.Container
	if tags.OutputContainer == "" || current.Audio.Facts.Validate() != nil || current.Metadata.Tags == nil {
		return input, nil, ErrLocalOutputUnconfirmed
	}
	projection, err := publication.ProjectTags(tags)
	if err != nil {
		return input, nil, ErrLocalOutputUnconfirmed
	}
	tokens := first.PublicationPathTokens()
	components, err := publication.RenderPathFromTokens(template, strings.TrimPrefix(path.Ext(current.Record.RelativePath), "."), tokens)
	if err != nil {
		return input, nil, ErrLocalOutputUnconfirmed
	}
	patch := publication.EditionTagPatch(current.Metadata.Tags, projection.Tags)
	desired, err := publication.ApplyProviderTagPatch(current.Metadata.Tags, patch, nil)
	if err != nil {
		return input, nil, err
	}
	var revision uuid.UUID
	if current.SourceAuthority != nil {
		revision = current.SourceAuthority.Revision
	}
	facts := first.providerFacts
	var pair CatalogMatchRecording
	if facts.PairRecording != nil {
		pair = *facts.PairRecording
	}
	data, err := json.Marshal([]any{first.MetadataProviderID, first.MetadataReleaseID, first.MetadataTrackID,
		facts.LocalRecordingID, facts.BoundRecordingID, facts.RecordingBound, pair.Namespace, pair.ID,
		first.Metadata.Release.Revision, first.Metadata.Position.Revision,
		first.Metadata.Track.Revision, first.Metadata.Recording.Revision, first.ArtistMetadataRevisions, first.GenreArtistDigest,
		revision, template, tokens, desired, projection.Notices})
	if err != nil {
		return input, nil, err
	}
	digest := sha256.Sum256(data)
	input.MetadataSource = first.metadataSource()
	input.AuthorityRevision = hex.EncodeToString(digest[:])
	input.Refresh = &PublicationProviderTagRefresh{LocalEditionID: first.MetadataReleaseID, PathTemplate: template, AfterPathTokens: tokens, TargetRelativePath: strings.Join(components, "/")}
	input.Patch = patch
	input.ProtectedKeys = []string{}
	input.Notices = projection.Notices
	return input, desired, nil
}
