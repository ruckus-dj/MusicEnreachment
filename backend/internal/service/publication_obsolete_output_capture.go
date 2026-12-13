package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// captureObsoletePublicationOutput freezes cleanup authority only when the
// existing output still matches its registered path, mtime and size.
func captureObsoletePublicationOutput(ctx context.Context, root sourcefs.OutputDirectory, outputRoot string, previous persistence.TrackPublication, namespaceClaimID uuid.UUID) (*persistence.ObsoletePublicationOutputCleanupAdmission, error) {
	return captureObsoletePublicationOutputAtParent(ctx, root, outputRoot, previous, namespaceClaimID, nil)
}

// expectedParent, when supplied, is a live handle held by the caller. It
// ensures the path still traverses that same directory during this operation.
func captureObsoletePublicationOutputAtParent(ctx context.Context, root sourcefs.OutputDirectory, outputRoot string, previous persistence.TrackPublication, namespaceClaimID uuid.UUID, expectedParent sourcefs.OutputDirectory) (_ *persistence.ObsoletePublicationOutputCleanupAdmission, resultErr error) {
	if ctx == nil || root == nil || namespaceClaimID == uuid.Nil || previous.Epoch == uuid.Nil || previous.PositionID == uuid.Nil || previous.Generation == uuid.Nil {
		return nil, errors.New("obsolete publication output identity is incomplete")
	}
	rootPath := filepath.Clean(outputRoot)
	if !filepath.IsAbs(rootPath) || !persistencePathPortable(previous.RelativePath) {
		return nil, errors.New("obsolete publication output path is invalid")
	}
	var ownership persistence.PublicationCurrentOwnership
	decoder := json.NewDecoder(strings.NewReader(string(previous.Ownership)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&ownership); err != nil {
		return nil, fmt.Errorf("decode current publication ownership: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("decode current publication ownership: trailing JSON")
	}
	if ownership.Version != persistence.PublicationCurrentOwnershipVersion || ownership.Identity.SizeBytes == nil || *ownership.Identity.SizeBytes < 0 || ownership.Identity.MTime == nil {
		return nil, errors.New("current publication ownership is incomplete")
	}
	relative := filepath.FromSlash(previous.RelativePath)
	cleanRelative := filepath.Clean(relative)
	if filepath.IsAbs(relative) || cleanRelative == "." || cleanRelative == ".." || strings.HasPrefix(cleanRelative, ".."+string(filepath.Separator)) {
		return nil, errors.New("obsolete publication output path is invalid")
	}
	nativePath := filepath.Join(rootPath, cleanRelative)
	relativeToRoot, err := filepath.Rel(rootPath, nativePath)
	if err != nil || relativeToRoot == ".." || strings.HasPrefix(relativeToRoot, ".."+string(filepath.Separator)) {
		return nil, errors.New("obsolete publication output is outside output root")
	}
	if err := root.Verify(ctx); err != nil {
		return nil, fmt.Errorf("verify output root: %w", err)
	}
	parent := root
	opened := make([]sourcefs.OutputDirectory, 0)
	type childIdentity struct {
		name     string
		identity sourcefs.DirectoryIdentity
	}
	chain := make([]childIdentity, 0)
	defer func() {
		for i := len(opened) - 1; i >= 0; i-- {
			resultErr = errors.Join(resultErr, opened[i].Close())
		}
	}()
	components := strings.Split(cleanRelative, string(filepath.Separator))
	traversal, ok := parent.(sourcefs.OutputDirectoryTraversal)
	if !ok {
		return nil, errors.New("output filesystem does not support safe traversal")
	}
	for _, component := range components[:len(components)-1] {
		child, openErr := traversal.OpenExistingDir(ctx, component)
		if openErr != nil {
			return nil, fmt.Errorf("open existing output parent: %w", openErr)
		}
		opened = append(opened, child)
		id, idErr := child.Identity(ctx)
		if idErr != nil {
			return nil, idErr
		}
		if verifyErr := parent.VerifyChild(ctx, component, id); verifyErr != nil {
			return nil, verifyErr
		}
		chain = append(chain, childIdentity{name: component, identity: id})
		parent = child
		traversal, ok = parent.(sourcefs.OutputDirectoryTraversal)
		if !ok {
			return nil, errors.New("output filesystem does not support safe traversal")
		}
	}
	if expectedParent != nil {
		actualID, err := parent.Identity(ctx)
		if err != nil {
			return nil, err
		}
		expectedID, err := expectedParent.Identity(ctx)
		if err != nil || actualID != expectedID {
			return nil, errors.Join(err, errors.New("obsolete output parent changed"))
		}
	}
	verifyChain := func() error {
		if err := root.Verify(ctx); err != nil {
			return err
		}
		ancestor := root
		for index, item := range chain {
			if err := ancestor.VerifyChild(ctx, item.name, item.identity); err != nil {
				return err
			}
			ancestor = opened[index]
		}
		return nil
	}
	if err := verifyChain(); err != nil {
		return nil, err
	}
	mutation, ok := parent.(sourcefs.OutputMutation)
	if !ok {
		return nil, errors.New("output filesystem does not support safe file access")
	}
	leaf := components[len(components)-1]
	file, err := mutation.OpenExistingRegular(ctx, leaf)
	if err != nil {
		return nil, fmt.Errorf("open existing obsolete output: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	before, err := file.Stat(ctx)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || !fileversion.Same(before.Size(), before.ModTime(), *ownership.Identity.SizeBytes, time.UnixMicro(*ownership.Identity.MTime)) {
		return nil, errors.New("obsolete output does not match current publication metadata")
	}
	// Reopen the leaf by name so an open descriptor alone cannot vouch for
	// a path that was replaced during this observation.
	current, err := mutation.OpenExistingRegular(ctx, leaf)
	if err != nil {
		return nil, fmt.Errorf("reopen existing obsolete output: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, current.Close()) }()
	after, err := current.Stat(ctx)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) || !fileversion.Same(before.Size(), before.ModTime(), after.Size(), after.ModTime()) {
		return nil, errors.New("obsolete output changed during observation")
	}
	if err := verifyChain(); err != nil {
		return nil, err
	}
	return &persistence.ObsoletePublicationOutputCleanupAdmission{
		Epoch: previous.Epoch, PositionID: previous.PositionID, Generation: previous.Generation,
		RelativePath: previous.RelativePath, NativePath: nativePath, NamespaceClaimID: namespaceClaimID,
		FileSize: after.Size(), ModifiedAt: fileversion.NormalizeMTime(after.ModTime()),
	}, nil
}

// captureSourceRepublishObsoleteOutput binds deletion to the registered old
// CURRENT witness without opening its leaf. Unlike automatic-upgrade cleanup,
// source republish must preserve the old output as cleanup authority even when
// it has drifted or disappeared since admission.
func captureSourceRepublishObsoleteOutput(
	ctx context.Context,
	root sourcefs.OutputDirectory,
	outputRoot string,
	previous persistence.TrackPublication,
	namespaceClaimID uuid.UUID,
) (_ *persistence.ObsoletePublicationOutputCleanupAdmission, _ *persistence.PublicationObsoleteOutputAbsent, resultErr error) {
	if ctx == nil || root == nil || namespaceClaimID == uuid.Nil || previous.Epoch == uuid.Nil || previous.PositionID == uuid.Nil || previous.Generation == uuid.Nil {
		return nil, nil, errors.New("obsolete source-republish output identity is incomplete")
	}
	rootPath := filepath.Clean(outputRoot)
	if !filepath.IsAbs(rootPath) || !persistencePathPortable(previous.RelativePath) {
		return nil, nil, errors.New("obsolete source-republish output path is invalid")
	}
	var ownership persistence.PublicationCurrentOwnership
	decoder := json.NewDecoder(strings.NewReader(string(previous.Ownership)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&ownership); err != nil {
		return nil, nil, fmt.Errorf("decode current publication ownership: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, nil, errors.New("decode current publication ownership: trailing JSON")
	}
	if ownership.Version != persistence.PublicationCurrentOwnershipVersion || ownership.Identity.SizeBytes == nil || *ownership.Identity.SizeBytes < 0 ||
		ownership.Identity.MTime == nil {
		return nil, nil, errors.New("current publication ownership is incomplete")
	}
	relative := filepath.FromSlash(previous.RelativePath)
	cleanRelative := filepath.Clean(relative)
	if filepath.IsAbs(relative) || cleanRelative == "." || cleanRelative == ".." || strings.HasPrefix(cleanRelative, ".."+string(filepath.Separator)) {
		return nil, nil, errors.New("obsolete source-republish output path is invalid")
	}
	nativePath := filepath.Join(rootPath, cleanRelative)
	relativeToRoot, err := filepath.Rel(rootPath, nativePath)
	if err != nil || relativeToRoot == ".." || strings.HasPrefix(relativeToRoot, ".."+string(filepath.Separator)) {
		return nil, nil, errors.New("obsolete source-republish output is outside output root")
	}
	if err := root.Verify(ctx); err != nil {
		return nil, nil, fmt.Errorf("verify output root: %w", err)
	}
	parent := root
	opened := make([]sourcefs.OutputDirectory, 0)
	type childIdentity struct {
		name     string
		identity sourcefs.DirectoryIdentity
	}
	chain := make([]childIdentity, 0)
	closeOpened := func() error {
		var closeErr error
		for i := len(opened) - 1; i >= 0; i-- {
			closeErr = errors.Join(closeErr, opened[i].Close())
		}
		opened = nil
		return closeErr
	}
	defer func() { resultErr = errors.Join(resultErr, closeOpened()) }()
	verifyChain := func() error {
		if err := root.Verify(ctx); err != nil {
			return err
		}
		ancestor := root
		for index, item := range chain {
			if err := ancestor.VerifyChild(ctx, item.name, item.identity); err != nil {
				return err
			}
			ancestor = opened[index]
		}
		return ctx.Err()
	}
	components := strings.Split(cleanRelative, string(filepath.Separator))
	for _, component := range components[:len(components)-1] {
		traversal, ok := parent.(sourcefs.OutputDirectoryTraversal)
		if !ok {
			return nil, nil, errors.New("output filesystem does not support safe traversal")
		}
		child, openErr := traversal.OpenExistingDir(ctx, component)
		if openErr != nil {
			if errors.Is(openErr, fs.ErrNotExist) {
				if verifyErr := verifyChain(); verifyErr != nil {
					return nil, nil, fmt.Errorf("verify absent obsolete source-republish parent: %w", verifyErr)
				}
				absence := &persistence.PublicationObsoleteOutputAbsent{
					Epoch: previous.Epoch, PositionID: previous.PositionID, Generation: previous.Generation,
					RelativePath: previous.RelativePath, NamespaceClaimID: namespaceClaimID,
				}
				if closeErr := closeOpened(); closeErr != nil {
					return nil, nil, fmt.Errorf("close absent obsolete source-republish parent chain: %w", closeErr)
				}
				return nil, absence, nil
			}
			return nil, nil, fmt.Errorf("open existing obsolete source-republish parent: %w", openErr)
		}
		opened = append(opened, child)
		id, idErr := child.Identity(ctx)
		if idErr != nil {
			return nil, nil, idErr
		}
		if verifyErr := parent.VerifyChild(ctx, component, id); verifyErr != nil {
			return nil, nil, verifyErr
		}
		chain = append(chain, childIdentity{name: component, identity: id})
		parent = child
	}
	if err := verifyChain(); err != nil {
		return nil, nil, err
	}
	if err := closeOpened(); err != nil {
		return nil, nil, fmt.Errorf("close obsolete source-republish parent chain: %w", err)
	}
	return &persistence.ObsoletePublicationOutputCleanupAdmission{
		Epoch: previous.Epoch, PositionID: previous.PositionID, Generation: previous.Generation,
		RelativePath: previous.RelativePath, NativePath: nativePath, NamespaceClaimID: namespaceClaimID,
		FileSize: *ownership.Identity.SizeBytes, ModifiedAt: time.UnixMicro(*ownership.Identity.MTime).UTC(),
	}, nil, nil
}

func persistencePathPortable(value string) bool {
	if value == "" || value == "." || !utf8.ValidString(value) || strings.ContainsAny(value, `\:`) || strings.ContainsRune(value, 0) || strings.HasPrefix(value, "/") {
		return false
	}
	path := filepath.FromSlash(value)
	return filepath.Clean(path) == path && path != ".." && !strings.HasPrefix(path, ".."+string(filepath.Separator))
}
