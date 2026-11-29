package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// observedRequest takes a read-only presence snapshot before SQL filtering and
// pagination. It does not change source inventory or CURRENT publication state.
// Reads that only need position-level availability keep the historical early
// stop and do not collect source variant identities.
func (catalog *LibraryCatalog) observedRequest(ctx context.Context, filter LibraryCatalogFilter) (persistence.LibraryCatalogRequest, error) {
	return catalog.observedRequestWithSourceVariants(ctx, filter, false)
}

// observedPositionRequest collects source variants only for release-scoped
// position pages (artist expanded editions). The general all-tracks catalogue
// keeps the historical position-level early stop and omits the optional count.
func (catalog *LibraryCatalog) observedPositionRequest(ctx context.Context, filter LibraryCatalogFilter) (persistence.LibraryCatalogRequest, error) {
	return catalog.observedRequestWithSourceVariants(ctx, filter, filter.ReleaseID != nil)
}

func (catalog *LibraryCatalog) observedRequestWithSourceVariants(
	ctx context.Context,
	filter LibraryCatalogFilter,
	collectSourceVariants bool,
) (persistence.LibraryCatalogRequest, error) {
	request := catalogRequest(filter)
	candidates, err := catalog.repository.ReadLibraryAudioCandidates(ctx, request)
	if err != nil {
		return request, fmt.Errorf("read library audio candidates: %w", err)
	}
	ids, availableSourceVariants, err := observeCatalogAudioAvailability(ctx, sourcefs.NewOpener(), candidates, collectSourceVariants)
	if err != nil {
		return request, err
	}
	request.AvailablePositionIDs = ids
	if collectSourceVariants {
		request.AvailableSourceVariantIDs = availableSourceVariants
	}
	return request, nil
}

// observeCatalogAudio preserves the position-level observer used by callers
// that only need audio_available.
func observeCatalogAudio(
	ctx context.Context,
	opener sourcefs.Opener,
	candidates []persistence.LibraryCatalogAudioCandidate,
) ([]uuid.UUID, error) {
	ids, _, err := observeCatalogAudioAvailability(ctx, opener, candidates, false)
	return ids, err
}

// observeCatalogAudioAvailability returns the positions with at least one
// confirmed path. When collectSourceVariants is set, it also returns the unique
// source variant IDs confirmed present per position. Observation is read-only.
// Callers that only need audio_available keep the historical per-position early
// stop; collecting source variants must inspect every linked source candidate.
func observeCatalogAudioAvailability(
	ctx context.Context,
	opener sourcefs.Opener,
	candidates []persistence.LibraryCatalogAudioCandidate,
	collectSourceVariants bool,
) ([]uuid.UUID, map[uuid.UUID]map[uuid.UUID]bool, error) {
	roots := make(map[string]sourcefs.Directory)
	defer func() {
		for _, root := range roots {
			if root != nil {
				_ = root.Close()
			}
		}
	}()
	type observationKey struct {
		root, relative, kind string
		size, mtime          int64
	}
	observed := make(map[observationKey]bool)
	available := make(map[uuid.UUID]bool)
	ids := make([]uuid.UUID, 0)
	var availableSourceVariants map[uuid.UUID]map[uuid.UUID]bool
	if collectSourceVariants {
		availableSourceVariants = make(map[uuid.UUID]map[uuid.UUID]bool)
	}
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !collectSourceVariants {
			if available[candidate.PositionID] {
				continue
			}
		} else {
			// Publications do not contribute variants, so their check is
			// redundant once the position is already available.
			if candidate.Kind != "source" && available[candidate.PositionID] {
				continue
			}
			// A variant only needs one confirmed location.
			if candidate.Kind == "source" && candidate.VariantID != uuid.Nil && availableSourceVariants[candidate.PositionID][candidate.VariantID] {
				continue
			}
		}
		key := observationKey{
			root: candidate.RootPath, relative: candidate.RelativePath, kind: candidate.Kind,
			size: candidate.SizeBytes, mtime: candidate.MTimeNS,
		}
		present, known := observed[key]
		if !known {
			root, opened := roots[candidate.RootPath]
			if !opened {
				var err error
				root, err = opener.OpenRoot(ctx, candidate.RootPath)
				if err != nil {
					root = nil
				}
				roots[candidate.RootPath] = root
			}
			if root != nil {
				present = catalogAudioPresent(ctx, root, candidate)
			}
			observed[key] = present
		}
		if present {
			if !available[candidate.PositionID] {
				available[candidate.PositionID] = true
				ids = append(ids, candidate.PositionID)
			}
			if collectSourceVariants && candidate.Kind == "source" && candidate.VariantID != uuid.Nil {
				variants := availableSourceVariants[candidate.PositionID]
				if variants == nil {
					variants = make(map[uuid.UUID]bool)
					availableSourceVariants[candidate.PositionID] = variants
				}
				variants[candidate.VariantID] = true
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return ids, availableSourceVariants, nil
}

func catalogAudioPresent(
	ctx context.Context,
	root sourcefs.Directory,
	candidate persistence.LibraryCatalogAudioCandidate,
) bool {
	if candidate.Kind != "source" && candidate.Kind != "publication" {
		return false
	}
	file, err := sourcefs.OpenRegularAt(ctx, root, candidate.RelativePath)
	if err != nil {
		return false
	}
	info, statErr := file.Stat(ctx)
	closeErr := file.Close()
	if statErr != nil || closeErr != nil || !info.Mode().IsRegular() {
		return false
	}
	if candidate.Kind == "publication" {
		return true
	}
	return info.Size() == candidate.SizeBytes && sourceScanMtime(info.ModTime()).UnixNano() == candidate.MTimeNS
}
