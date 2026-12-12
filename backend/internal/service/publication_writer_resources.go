package service

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// OutputResetResource excludes final output writers while the configured
// namespace is reset or reprobed. It sorts before any other writer resource.
const OutputResetResource = "publication-0-output-reset"

type publicationFileKeyReader interface {
	ReadPublicationFileCanonicalKey(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string) (string, error)
}

// Publication witnesses captured before admission may inspect CURRENT on
// disk; fence that position and exclude output reset, not other positions.
func acquirePublicationPosition(ctx context.Context, coordinator *publication.Coordinator, position uuid.UUID, mode publication.LockMode) (func(), error) {
	return coordinator.Acquire(ctx, []publication.ResourceLock{
		{Key: OutputResetResource, Mode: publication.Shared},
		{Key: publicationPositionResource(position), Mode: mode},
	})
}

func publicationPositionResource(position uuid.UUID) string {
	return "publication-position:" + position.String()
}

func publicationWriterResources(epoch, position uuid.UUID, canonicalKey string) []publication.ResourceLock {
	resources := []publication.ResourceLock{{Key: publicationPositionResource(position), Mode: publication.Exclusive}}
	mode := publication.Exclusive
	for canonicalKey != "" {
		resources = append(resources, publication.ResourceLock{
			Key: "publication-target:" + epoch.String() + ":" + canonicalKey, Mode: mode,
		})
		parent := strings.LastIndexByte(canonicalKey, '/')
		if parent < 0 {
			break
		}
		canonicalKey, mode = canonicalKey[:parent], publication.Shared
	}
	return resources
}

func registeredPublicationWriterResources(ctx context.Context, reader publicationFileKeyReader, epoch, position, generation uuid.UUID, relative string) ([]publication.ResourceLock, error) {
	key, err := reader.ReadPublicationFileCanonicalKey(ctx, epoch, position, generation, relative)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, persistence.ErrPublicationAdmissionConflict
	}
	return publicationWriterResources(epoch, position, key), nil
}

func (executor *PublicationExecutor) acquirePublicationWriter(ctx context.Context, attempt *persistence.TrackPublicationAttempt, input persistence.PublicationInputs, move *persistence.MatchingRecheckPublicationMoveInput) (func(), error) {
	target, _, err := publicationTarget(attempt.NamespaceManifest)
	if err != nil {
		return nil, err
	}
	resources := publicationWriterResources(attempt.Epoch, attempt.PositionID, target.CanonicalKey)
	position := attempt.PositionID
	var current persistence.PublicationCurrentWitness
	switch {
	case move != nil:
		position, current = move.PredecessorPositionID, move.Current
	case input.SourceRepublish != nil:
		current = input.SourceRepublish.Current
	case input.AudioUpgrade != nil:
		current = input.AudioUpgrade.Current
	case input.Rewrite != nil:
		current.RelativePath, current.Generation = input.Rewrite.RelativePath, input.Rewrite.CurrentGeneration
	}
	if current.RelativePath != "" && (current.RelativePath != target.RelativePath || position != attempt.PositionID) {
		reader, ok := executor.repository.(publicationFileKeyReader)
		if !ok {
			return nil, errors.New("publication predecessor namespace is unavailable")
		}
		predecessor, err := registeredPublicationWriterResources(ctx, reader, attempt.Epoch, position, current.Generation, current.RelativePath)
		if err != nil {
			return nil, err
		}
		resources = append(resources, predecessor...)
	}
	return executor.coordinator.Acquire(ctx, resources)
}
