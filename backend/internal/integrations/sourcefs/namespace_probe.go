package sourcefs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

type namespaceProbeParent interface {
	OutputCleanup
	OutputDirectoryTraversal
}

// NativeCompareComponentsIn compares names in the managed namespace parent's
// fresh private scratch. It samples a new child's rules and cannot detect
// parent-only rules that a new directory does not inherit.
func NativeCompareComponentsIn(ctx context.Context, parent OutputDirectory, a, b string) (bool, error) {
	if err := validateNamespaceProbeComponent(a); err != nil {
		return false, err
	}
	if err := validateNamespaceProbeComponent(b); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	probeParent, ok := parent.(namespaceProbeParent)
	if !ok {
		return false, ErrUnsupported
	}

	for attempts := 0; attempts < 8; attempts++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		// Keep the service component short even on filesystems with small name
		// limits. Ownership comes from exclusive creation, not the random name.
		scratchName := ".n" + uuid.NewString()[:12]
		// Once allocation starts, retain the returned handle even if the
		// caller cancels so the scratch can be cleaned.
		scratch, err := parent.CreateDirExclusive(context.WithoutCancel(ctx), scratchName)
		if err == nil {
			return compareInOwnedScratch(ctx, probeParent, scratchName, scratch, a, b)
		}
		if !errors.Is(err, fs.ErrExist) {
			return false, err
		}
	}
	return false, fmt.Errorf("sourcefs: unable to allocate private namespace probe directory")
}

// NativeComponentOccupied performs a native no-follow lookup under a pinned
// managed parent. A directory, wrong-type entry, or link all occupy the name;
// none is opened for file data or identified by a physical ID.
func NativeComponentOccupied(ctx context.Context, parent OutputDirectory, name string) (bool, error) {
	if err := validateNamespaceProbeComponent(name); err != nil {
		return false, err
	}
	if parent == nil {
		return false, ErrUnsupported
	}
	err := parent.VerifyChild(ctx, name)
	switch {
	case err == nil, errors.Is(err, ErrNotDirectory), errors.Is(err, ErrLink):
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

func validateNamespaceProbeComponent(name string) error {
	if !utf8.ValidString(name) || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:\x00") {
		return ErrInvalidPath
	}
	return nil
}

func compareInOwnedScratch(ctx context.Context, parent namespaceProbeParent, scratchName string, scratch OutputDirectory, a, b string) (equivalent bool, resultErr error) {
	cleanup, cleanupOK := scratch.(OutputCleanup)
	type probeFile struct {
		name string
		file OutputFile
		info fs.FileInfo
	}
	var owned []probeFile
	workCtx := context.WithoutCancel(ctx)
	defer func() {
		canRemoveScratch := cleanupOK
		for _, entry := range owned {
			closeErr := entry.file.Close()
			resultErr = errors.Join(resultErr, closeErr)
			if !cleanupOK || entry.info == nil || closeErr != nil {
				canRemoveScratch = false
				continue
			}
			removeErr := cleanup.RemoveOwnedRegular(workCtx, entry.name, entry.info)
			resultErr = errors.Join(resultErr, removeErr)
			if removeErr != nil {
				canRemoveScratch = false
			}
		}
		if canRemoveScratch {
			if err := removeNamespaceProbeScratch(workCtx, parent, scratchName, scratch); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("sourcefs: clean namespace probe directory: %w", err))
			}
		} else {
			resultErr = errors.Join(resultErr, scratch.Close())
		}
		if resultErr != nil {
			equivalent = false
		}
	}()
	if !cleanupOK {
		return false, ErrUnsupported
	}
	create := func(name string) (collision bool, err error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		file, err := scratch.CreateExclusive(workCtx, name)
		if err != nil {
			return errors.Is(err, fs.ErrExist), err
		}
		owned = append(owned, probeFile{name: name, file: file})
		info, err := file.Stat(workCtx)
		if err != nil {
			return false, err
		}
		if info == nil || !info.Mode().IsRegular() {
			return false, ErrNotRegular
		}
		owned[len(owned)-1].info = info
		return false, ctx.Err()
	}
	if _, err := create(a); err != nil {
		return false, err
	}
	// The second exclusive creation either succeeds or collides with the only
	// entry created so far. Never open or adopt a colliding entry. An unexpected
	// entry left in scratch prevents its removal and invalidates the result.
	collision, err := create(b)
	if collision {
		return true, ctx.Err()
	}
	return false, err
}

func removeNamespaceProbeScratch(ctx context.Context, parent namespaceProbeParent, scratchName string, scratch OutputDirectory) error {
	// Create the marker inside the original pinned scratch after probing, so
	// its own native aliases cannot affect either of the probe creates.
	markerName := ".m" + uuid.NewString()[:12]
	markerContent := uuid.New()
	expected, registerErr := registerNamespaceProbeMarker(ctx, scratch, markerName, markerContent[:])
	if err := errors.Join(registerErr, scratch.Close()); err != nil {
		return err
	}

	// Reopen the current name as a no-follow directory; an empty replacement
	// at the old name is not ours to delete.
	current, err := parent.OpenExistingDir(ctx, scratchName)
	if err != nil {
		return err
	}
	removeErr := removeNamespaceProbeMarker(ctx, current, markerName, markerContent[:], expected)
	if err := errors.Join(removeErr, current.Close()); err != nil {
		return err
	}

	// The proof is observational, not atomic with the final named unlink.
	// Cleanup is nonrecursive and relies on the managed single-writer rule;
	// it cannot exclude a swap after the last observation.
	return parent.RemoveEmptyChildDir(ctx, scratchName)
}

func registerNamespaceProbeMarker(ctx context.Context, scratch OutputDirectory, name string, content []byte) (fs.FileInfo, error) {
	if err := writeNamespaceProbeMarker(ctx, scratch, name, content); err != nil {
		return nil, err
	}
	// Observe the authorized version in the original pinned scratch after
	// closing the writable handle, when the modification time is final.
	return verifyNamespaceProbeMarker(ctx, scratch, name, content)
}

func writeNamespaceProbeMarker(ctx context.Context, scratch OutputDirectory, name string, content []byte) (resultErr error) {
	file, err := scratch.CreateExclusive(ctx, name)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	n, err := file.Write(ctx, content)
	if err != nil {
		return err
	}
	if n != len(content) {
		return io.ErrShortWrite
	}
	return nil
}

func removeNamespaceProbeMarker(ctx context.Context, current OutputDirectory, name string, content []byte, expected fs.FileInfo) error {
	cleanup, ok := current.(OutputCleanup)
	if !ok {
		return ErrUnsupported
	}
	if _, err := verifyNamespaceProbeMarker(ctx, current, name, content); err != nil {
		return err
	}
	return cleanup.RemoveOwnedRegular(ctx, name, expected)
}

func verifyNamespaceProbeMarker(ctx context.Context, current OutputDirectory, name string, content []byte) (_ fs.FileInfo, resultErr error) {
	reader, ok := current.(interface {
		OpenExistingRegular(context.Context, string) (RegularFile, error)
	})
	if !ok {
		return nil, ErrUnsupported
	}
	file, err := reader.OpenExistingRegular(ctx, name)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	info, err := file.Stat(ctx)
	if err != nil {
		return nil, err
	}
	// Register only the version authorized by the exact marker bytes. Bound
	// the read even if another writer grows the file after the stat.
	if info == nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		return nil, ErrRegisteredArtifactChanged
	}
	if err := file.Borrow(ctx, func(f *os.File) error {
		data, err := io.ReadAll(io.LimitReader(f, int64(len(content))+1))
		if err != nil {
			return err
		}
		if !bytes.Equal(data, content) {
			return ErrRegisteredArtifactChanged
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return info, nil
}
