package service

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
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
	if canonicalKey != "" {
		resources = append(resources, publication.ResourceLock{Key: publicationTargetResource(epoch, canonicalKey), Mode: publication.Exclusive})
	}
	return append(resources, publicationAncestorResources(epoch, canonicalKey)...)
}

func publicationAncestorResources(epoch uuid.UUID, canonicalKey string) []publication.ResourceLock {
	var resources []publication.ResourceLock
	for parent := strings.LastIndexByte(canonicalKey, '/'); parent > 0; parent = strings.LastIndexByte(canonicalKey, '/') {
		canonicalKey = canonicalKey[:parent]
		resources = append(resources, publication.ResourceLock{Key: publicationTargetResource(epoch, canonicalKey), Mode: publication.Shared})
	}
	return resources
}

func publicationTargetResource(epoch uuid.UUID, canonicalKey string) string {
	return "publication-target:" + epoch.String() + ":" + canonicalKey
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
	position, current := publicationWriterPredecessor(attempt.PositionID, input, move)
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

func publicationWriterPredecessor(position uuid.UUID, input persistence.PublicationInputs, move *persistence.MatchingRecheckPublicationMoveInput) (uuid.UUID, persistence.PublicationCurrentWitness) {
	var current persistence.PublicationCurrentWitness
	switch {
	case move != nil:
		position, current = move.PredecessorPositionID, move.Current
	case input.SourceRepublish != nil:
		current = input.SourceRepublish.Current
	case input.AudioUpgrade != nil:
		current = input.AudioUpgrade.Current
	case input.ProviderTags != nil:
		current = input.ProviderTags.Current
	case input.Rewrite != nil:
		current.RelativePath, current.Generation = input.Rewrite.RelativePath, input.Rewrite.CurrentGeneration
	}
	return position, current
}

func sameMatchingMoveWriterWitness(left, right *persistence.MatchingRecheckPublicationMoveInput) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.SamePath == right.SamePath && left.PredecessorPositionID == right.PredecessorPositionID &&
		left.Current.Generation == right.Current.Generation && left.Current.RelativePath == right.Current.RelativePath &&
		samePublicationFileIdentity(left.Current.Ownership, right.Current.Ownership)
}

// Check the snapshot used to select the writer keys, after acquiring them.
// The durable install admission independently validates the active epoch,
// namespace reservations, delivery, and predecessor authority.
func (executor *PublicationExecutor) verifyPublicationWriterSnapshot(ctx context.Context, guard persistence.PublicationDeliveryGuard,
	attempt *persistence.TrackPublicationAttempt, root sourcefs.OutputDirectory, outputPath string,
) error {
	configuredPath, configured, err := executor.registry.GetOutputDirectory(ctx)
	if err != nil || !configured || filepath.Clean(configuredPath) != outputPath {
		return errors.Join(err, persistence.ErrPublicationAdmissionConflict)
	}
	if err := root.Verify(ctx); err != nil {
		return err
	}
	live, err := executor.repository.ReadPublicationAttempt(ctx, guard.OperationID)
	if err != nil || live == nil || live.PositionID != guard.ExpectedPositionID ||
		live.Epoch != guard.Epoch || live.CandidateGeneration != guard.CandidateGeneration ||
		!bytes.Equal(live.NamespaceManifest, attempt.NamespaceManifest) ||
		!samePublicationGeneration(live.ExpectedGeneration, attempt.ExpectedGeneration) {
		return errors.Join(err, persistence.ErrPublicationAdmissionConflict)
	}
	return nil
}

func samePublicationGeneration(left, right *uuid.UUID) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}
