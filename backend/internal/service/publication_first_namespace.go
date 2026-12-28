package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// planFirstPublicationNamespace plans against the caller's complete snapshot of
// namespace claims without creating publication directories in the output root.
func planFirstPublicationNamespace(ctx context.Context, outputRoot string, positionID uuid.UUID, candidates []publication.NamespaceCandidate, claims []persistence.PublicationNamespaceClaim) (_ []persistence.PublicationNamespaceNode, resultErr error) {
	return planPublicationNamespace(ctx, outputRoot, positionID, candidates, claims, false)
}

func planPublicationNamespace(ctx context.Context, outputRoot string, positionID uuid.UUID, candidates []publication.NamespaceCandidate, claims []persistence.PublicationNamespaceClaim, exactTarget bool) (_ []persistence.PublicationNamespaceNode, resultErr error) {
	return planPublicationNamespaceWithCurrentExemption(ctx, outputRoot, positionID, candidates, claims, exactTarget, false, "", nil, nil)
}

func planCurrentComparisonNamespace(ctx context.Context, outputRoot string, positionID uuid.UUID, candidates []publication.NamespaceCandidate, claims []persistence.PublicationNamespaceClaim, currentPath string, currentClaimID *uuid.UUID) (_ []persistence.PublicationNamespaceNode, resultErr error) {
	return planPublicationNamespaceWithCurrentExemption(ctx, outputRoot, positionID, candidates, claims, true, true, currentPath, currentClaimID, nil)
}

// planFirstPublicationNamespaceWithPredecessor plans one cross-position move
// onto the exact predecessor leaf. The predecessor file claim is treated as
// owned by the destination only for native planning; persistence keeps the
// original owner until the publication succeeds.
func planFirstPublicationNamespaceWithPredecessor(ctx context.Context, outputRoot string, positionID uuid.UUID, candidates []publication.NamespaceCandidate, claims []persistence.PublicationNamespaceClaim, predecessor persistence.PublicationNamespaceClaim) (_ []persistence.PublicationNamespaceNode, resultErr error) {
	if predecessor.ID == uuid.Nil {
		return nil, fmt.Errorf("plan moved publication namespace: predecessor claim is required")
	}
	return planPublicationNamespaceWithCurrentExemption(ctx, outputRoot, positionID, candidates, claims, false, false, "", nil, &predecessor)
}

// comparison mode never falls back to the legacy same-position exemption: only
// an exact CURRENT claim identity may be exempted. Without that authority the
// rendered target is checked against collisions like any other exact target.
func planPublicationNamespaceWithCurrentExemption(ctx context.Context, outputRoot string, positionID uuid.UUID, candidates []publication.NamespaceCandidate, claims []persistence.PublicationNamespaceClaim, exactTarget, comparison bool, currentPath string, currentClaimID *uuid.UUID, predecessor *persistence.PublicationNamespaceClaim) (_ []persistence.PublicationNamespaceNode, resultErr error) {
	return planNativePublicationPath(ctx, outputRoot, positionID, candidates, claims, exactTarget, comparison, currentPath, currentClaimID, predecessor, nil)
}

func planNativePublicationPath(ctx context.Context, outputRoot string, positionID uuid.UUID, candidates []publication.NamespaceCandidate,
	claims []persistence.PublicationNamespaceClaim, exactTarget, comparison bool, currentPath string, currentClaimID *uuid.UUID,
	predecessor *persistence.PublicationNamespaceClaim, preview *persistence.MetadataSourceOutput,
) (_ []persistence.PublicationNamespaceNode, resultErr error) {
	candidates = append([]publication.NamespaceCandidate(nil), candidates...)
	if predecessor != nil {
		if err := validatePredecessorNamespaceClaim(*predecessor, claims, positionID); err != nil {
			return nil, err
		}
		files := 0
		for _, candidate := range candidates {
			if candidate.NodeKind == "file" {
				files++
			}
		}
		if files != 1 {
			return nil, fmt.Errorf("plan moved publication namespace: expected one destination file")
		}
	}
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, outputRoot)
	if err != nil {
		return nil, fmt.Errorf("open publication output root: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	if err := root.Verify(ctx); err != nil {
		return nil, fmt.Errorf("verify publication output root: %w", err)
	}
	// Keep every opened parent pinned until all comparisons and final verification
	// complete. Missing path components are intentionally not created.
	directories := map[string]sourcefs.OutputDirectory{"": root}
	defer func() {
		for relative, directory := range directories {
			if relative != "" {
				resultErr = errors.Join(resultErr, directory.Close())
			}
		}
	}()

	var openParent func(string) (sourcefs.OutputDirectory, error)
	openParent = func(relative string) (sourcefs.OutputDirectory, error) {
		if directory := directories[relative]; directory != nil {
			return directory, nil
		}
		parent := path.Dir(relative)
		if parent == "." {
			parent = ""
		}
		base := path.Base(relative)
		parentDir, err := openParent(parent)
		if err != nil {
			return nil, err
		}
		traversal, ok := parentDir.(sourcefs.OutputDirectoryTraversal)
		if !ok {
			return nil, sourcefs.ErrUnsupported
		}
		child, err := traversal.OpenExistingDir(ctx, base)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err != nil {
			return nil, err
		}
		directories[relative] = child
		return child, nil
	}

	compare := newPublicationNamespaceComparator(openParent)
	if preview != nil {
		compare = readOnlyNamespaceComparator(openParent)
	}

	nativeClaims := make([]publication.NamespaceClaim, 0, len(claims))
	abandonedClaims := make(map[string]bool, len(claims))
	currentCanonicalKey := ""
	for _, claim := range claims {
		if currentClaimID != nil && claim.ID == *currentClaimID && claim.RelativePath == currentPath && claim.NodeKind == "file" && claim.OwnerPositionID != nil && *claim.OwnerPositionID == positionID && !claim.Abandoned {
			currentCanonicalKey = claim.CanonicalKey
		}
		kind := claim.NodeKind
		if kind == "dir" {
			kind = "directory"
		}
		scope := ""
		if claim.DirectoryScopeKey != nil {
			scope = *claim.DirectoryScopeKey
		}
		nativeClaims = append(nativeClaims, publication.NamespaceClaim{CanonicalKey: claim.CanonicalKey, RelativePath: claim.RelativePath, NodeKind: kind, DirectoryScope: scope, OwnerPositionID: claim.OwnerPositionID})
		if claim.Abandoned {
			abandonedClaims[claim.CanonicalKey] = true
		}
	}

	if preview != nil && currentCanonicalKey == "" {
		return nil, persistence.ErrPublicationAdmissionConflict
	}

	// Resolve the directory portion first so sibling discovery runs under the
	// actual, scope-pinned directory representative (not merely rendered text).
	directoryCandidates := make([]publication.NamespaceCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.NodeKind == "directory" {
			directoryCandidates = append(directoryCandidates, candidate)
		}
	}
	directoryNodes, err := publication.PlanNativeNamespace(ctx, directoryCandidates, nativeClaims, compare)
	if err != nil {
		return nil, err
	}
	directoryByCandidate := make(map[string]publication.NamespaceNode, len(directoryNodes))
	for i, candidate := range directoryCandidates {
		directoryByCandidate[candidate.RelativePath] = directoryNodes[i]
	}

	// A position suffix is stable across retries and durable because the selected
	// path is recorded in the admission manifest/namespace claim. Increase the
	// UUID prefix only when the shorter spelling is occupied.
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.NodeKind != "file" {
			continue
		}
		parentCandidate := path.Dir(candidate.RelativePath)
		if parentCandidate == "." {
			parentCandidate = ""
		}
		parentPath, parentKey := parentCandidate, ""
		if parentCandidate != "" {
			node, ok := directoryByCandidate[parentCandidate]
			if !ok {
				return nil, fmt.Errorf("plan first publication namespace: missing planned parent %q", parentCandidate)
			}
			parentPath, parentKey = node.RelativePath, node.CanonicalKey
		}
		parent, openErr := openParent(parentPath)
		if openErr != nil && !errors.Is(openErr, fs.ErrNotExist) {
			return nil, openErr
		}
		base := path.Base(candidate.RelativePath)
		predecessorExempted := false
		if predecessor != nil {
			predecessorParent := path.Dir(predecessor.RelativePath)
			if predecessorParent == "." {
				predecessorParent = ""
			}
			if parentPath == predecessorParent {
				equal, compareErr := compare(ctx, parentPath, base, path.Base(predecessor.RelativePath))
				if compareErr != nil {
					return nil, compareErr
				}
				predecessorExempted = equal
			}
		}
		// First publication keeps a durable selected component across retries.
		// Audio upgrades instead retain their explicitly requested (possibly new
		// extension) name.
		if !exactTarget && !predecessorExempted {
			for _, claim := range nativeClaims {
				if claim.NodeKind == "file" && claim.OwnerPositionID != nil && *claim.OwnerPositionID == positionID && !abandonedClaims[claim.CanonicalKey] && canonicalNamespaceParent(claim.CanonicalKey) == parentKey {
					if comparison {
						// A reviewed edition may change the filename. Only retain the
						// exact CURRENT or its stable suffix in the resolved parent.
						if claim.CanonicalKey != currentCanonicalKey || path.Join(parentPath, path.Base(claim.RelativePath)) != currentPath || !reviewedFilename(base, path.Base(claim.RelativePath), positionID) {
							continue
						}
					}
					candidate.RelativePath = path.Join(parentCandidate, path.Base(claim.RelativePath))
					base = path.Base(candidate.RelativePath)
					break
				}
			}
		}
		ownClaim := predecessorExempted
		for _, claim := range nativeClaims {
			if claim.NodeKind == "file" && claim.OwnerPositionID != nil && *claim.OwnerPositionID == positionID && !abandonedClaims[claim.CanonicalKey] && canonicalNamespaceParent(claim.CanonicalKey) == parentKey {
				if currentClaimID != nil {
					if currentCanonicalKey != "" && claim.CanonicalKey == currentCanonicalKey && claim.RelativePath == currentPath && (candidate.RelativePath == currentPath || !exactTarget && path.Join(parentPath, base) == currentPath) {
						ownClaim = true
						break
					}
				} else if !comparison && (!exactTarget || path.Base(claim.RelativePath) == base) {
					ownClaim = true
					break
				}
			}
		}
		if predecessorExempted {
			// Only for the normalizer's exact single leaf, use the existing
			// representative. The database still sees the original claim owner.
			for i := range nativeClaims {
				if nativeClaims[i].CanonicalKey == predecessor.CanonicalKey {
					owner := positionID
					nativeClaims[i].OwnerPositionID = &owner
				}
			}
		}
		if ownClaim && !exactTarget {
			continue
		}
		occupied := func(name string) (bool, error) {
			if parent != nil {
				exemptExactName := exactTarget && ownClaim && name == base &&
					(currentClaimID == nil || path.Join(parentPath, name) == currentPath)
				onDisk, lookupErr := publicationNamespaceDiskOccupied(ctx, parent, name, exemptExactName)
				if preview != nil && onDisk {
					// A disk hit precedes claim lookup. Include possible native
					// aliases so moving a sibling cannot silently shorten a suffix.
					directory := path.Dir(path.Join(parentPath, name))
					for old, blocked := range preview.Collisions {
						if blocked || old == currentPath || path.Dir(old) != directory {
							continue
						}
						if equal, err := compare(ctx, parentPath, path.Base(old), name); equal || err != nil {
							preview.Collisions[old] = true
						}
					}
				}
				if lookupErr != nil || onDisk {
					return onDisk, lookupErr
				}
			}
			for _, claim := range nativeClaims {
				if canonicalNamespaceParent(claim.CanonicalKey) != parentKey {
					continue
				}
				if currentCanonicalKey != "" && claim.CanonicalKey == currentCanonicalKey && claim.RelativePath == currentPath && candidate.RelativePath == currentPath && name == path.Base(currentPath) {
					continue
				}
				if currentClaimID == nil && !comparison && claim.NodeKind == "file" && claim.OwnerPositionID != nil && *claim.OwnerPositionID == positionID && !abandonedClaims[claim.CanonicalKey] && (!exactTarget || path.Base(claim.RelativePath) == name) {
					continue
				}
				claimName := path.Base(claim.RelativePath)
				if !safeNamespaceProbeComponent(claimName) {
					continue
				}
				equal, compareErr := compare(ctx, parentPath, claimName, name)
				if compareErr != nil {
					return false, compareErr
				}
				if equal {
					if preview != nil && claim.RelativePath != currentPath {
						if _, affected := preview.Collisions[claim.RelativePath]; affected {
							preview.Collisions[claim.RelativePath] = true
						}
					}
					return true, nil
				}
			}
			return false, nil
		}
		collision, err := occupied(base)
		if err != nil {
			return nil, err
		}
		if !collision {
			continue
		}
		if exactTarget {
			return nil, fmt.Errorf("plan exact publication namespace: requested target %q is occupied", candidate.RelativePath)
		}
		ext := path.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		id := strings.ReplaceAll(positionID.String(), "-", "")
		selected := ""
		for width := 8; width <= len(id); width += 4 {
			if width > len(id) {
				width = len(id)
			}
			name := stem + " [" + id[:width] + "]" + ext
			if !validFirstPublicationNamespaceComponent(name) {
				return nil, fmt.Errorf("plan first publication namespace: suffixed filename is not portable")
			}
			collision, err = occupied(name)
			if err != nil {
				return nil, err
			}
			if !collision {
				selected = name
				break
			}
		}
		if selected == "" {
			return nil, fmt.Errorf("plan first publication namespace: exhausted stable position suffixes")
		}
		candidate.RelativePath = path.Join(parentCandidate, selected)
	}

	// Probe every supplied candidate component against itself so unrepresentable
	// native names are rejected even when there are no conflicting siblings.
	for _, candidate := range candidates {
		if candidate.PositionID != positionID {
			return nil, errors.New("plan first publication namespace: candidate position mismatch")
		}
		parts := strings.Split(candidate.RelativePath, "/")
		for i, component := range parts {
			parent := strings.Join(parts[:i], "/")
			if node, ok := directoryByCandidate[parent]; ok {
				parent = node.RelativePath
			}
			if _, err := compare(ctx, parent, component, component); err != nil {
				return nil, fmt.Errorf("probe publication namespace component %q: %w", component, err)
			}
		}
	}

	planned, err := publication.PlanNativeNamespace(ctx, candidates, nativeClaims, compare)
	if err != nil {
		return nil, err
	}
	if predecessor != nil {
		files := 0
		for _, node := range planned {
			if node.NodeKind != "file" {
				continue
			}
			files++
			if node.CanonicalKey == predecessor.CanonicalKey && node.RelativePath != predecessor.RelativePath {
				return nil, fmt.Errorf("plan moved publication namespace: destination aliases the predecessor leaf")
			}
		}
		if files != 1 {
			return nil, fmt.Errorf("plan moved publication namespace: expected one destination file")
		}
	}
	for relative := range directories {
		if relative == "" {
			continue
		}
		parent := path.Dir(relative)
		if parent == "." {
			parent = ""
		}
		if err := directories[parent].VerifyChild(ctx, path.Base(relative)); err != nil {
			return nil, fmt.Errorf("verify publication namespace parent %q: %w", relative, err)
		}
	}
	if err := root.Verify(ctx); err != nil {
		return nil, fmt.Errorf("verify publication output root: %w", err)
	}
	result := make([]persistence.PublicationNamespaceNode, len(planned))
	for i, node := range planned {
		kind := node.NodeKind
		if kind == "directory" {
			kind = "dir"
		}
		result[i] = persistence.PublicationNamespaceNode{CanonicalKey: node.CanonicalKey, RelativePath: node.RelativePath, NodeKind: kind, DirectoryScope: node.DirectoryScope}
	}
	return result, nil
}

// newPublicationNamespaceComparator is scoped to one plan. openParent must pin
// each successful relative path to the same open directory for the whole plan.
func newPublicationNamespaceComparator(openParent func(string) (sourcefs.OutputDirectory, error)) publication.NativeComponentComparator {
	type comparison struct{ parent, a, b string }
	probed := make(map[comparison]bool)
	return func(ctx context.Context, parentRelative, a, b string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		for p := parentRelative; ; {
			parent, err := openParent(p)
			if err == nil {
				if p == parentRelative && a == b {
					// An existing name is already representable in this
					// directory; no scratch is needed to validate it.
					if occupied, lookupErr := sourcefs.NativeComponentOccupied(ctx, parent, a); lookupErr == nil && occupied {
						return true, ctx.Err()
					}
				}
				// Key by the actual pinned probe parent, not the requested
				// path: a previously missing directory may now exist.
				key := comparison{p, a, b}
				if eq, ok := probed[key]; ok {
					return eq, ctx.Err()
				}
				eq, err := sourcefs.NativeCompareComponentsIn(ctx, parent, a, b)
				if err != nil {
					return false, err
				}
				if err := ctx.Err(); err != nil {
					return false, err
				}
				probed[key] = eq
				return eq, nil
			}
			if p == "" || !errors.Is(err, fs.ErrNotExist) {
				return false, err
			}
			// Sample a new child's rules beneath the closest pinned ancestor
			// without creating any prospective publication directory.
			p = path.Dir(p)
			if p == "." {
				p = ""
			}
		}
	}
}

func canonicalNamespaceParent(key string) string {
	if index := strings.LastIndexByte(key, '/'); index >= 0 {
		return key[:index]
	}
	return ""
}

// validatePredecessorNamespaceClaim requires the supplied claim to be the exact
// live file claim of another position. The cross-position exemption is never
// inferred from a path or owner alone.
func validatePredecessorNamespaceClaim(predecessor persistence.PublicationNamespaceClaim, claims []persistence.PublicationNamespaceClaim, positionID uuid.UUID) error {
	if predecessor.ID == uuid.Nil || predecessor.Epoch == uuid.Nil || predecessor.NodeKind != "file" ||
		predecessor.CanonicalKey == "" || predecessor.RelativePath == "" || predecessor.Abandoned ||
		predecessor.OwnerPositionID == nil || *predecessor.OwnerPositionID == uuid.Nil || *predecessor.OwnerPositionID == positionID {
		return fmt.Errorf("plan moved publication namespace: predecessor claim is not an active foreign file")
	}
	found := false
	for _, claim := range claims {
		if claim.ID != predecessor.ID {
			continue
		}
		if claim.Epoch != predecessor.Epoch || claim.CanonicalKey != predecessor.CanonicalKey ||
			claim.RelativePath != predecessor.RelativePath || claim.NodeKind != "file" || claim.Abandoned ||
			claim.OwnerPositionID == nil || *claim.OwnerPositionID != *predecessor.OwnerPositionID {
			return fmt.Errorf("plan moved publication namespace: predecessor claim changed")
		}
		found = true
	}
	if !found {
		return fmt.Errorf("plan moved publication namespace: predecessor claim is unavailable")
	}
	return nil
}

func publicationNamespaceDiskOccupied(ctx context.Context, parent sourcefs.OutputDirectory, name string, exemptExactName bool) (bool, error) {
	occupied, lookupErr := sourcefs.NativeComponentOccupied(ctx, parent, name)
	if lookupErr == nil && (!occupied || !exemptExactName) {
		return occupied, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// A native hit alone does not grant the exact-spelling owner exemption:
	// the lookup may have succeeded through an alias. An exact listing also
	// establishes occupancy if the entry itself could not be opened.
	reader, ok := parent.(sourcefs.OutputDirectoryReader)
	if !ok {
		return false, errors.Join(lookupErr, sourcefs.ErrUnsupported)
	}
	entries, err := reader.ReadDir(ctx)
	if err != nil {
		return false, fmt.Errorf("read publication namespace siblings: %w", errors.Join(lookupErr, err))
	}
	for _, entry := range entries {
		if entry.Name == name {
			return !exemptExactName || entry.Kind != sourcefs.KindRegular, nil
		}
	}
	return occupied, lookupErr
}

func safeNamespaceProbeComponent(name string) bool {
	return utf8.ValidString(name) && name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\:\x00")
}

func reviewedFilename(rendered, current string, position uuid.UUID) bool {
	if rendered == current {
		return true
	}
	ext := path.Ext(rendered)
	id := strings.ReplaceAll(position.String(), "-", "")
	for width := 8; width <= len(id); width += 4 {
		if current == strings.TrimSuffix(rendered, ext)+" ["+id[:width]+"]"+ext {
			return true
		}
	}
	return false
}
