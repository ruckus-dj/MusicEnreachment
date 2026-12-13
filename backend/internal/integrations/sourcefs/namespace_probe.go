package sourcefs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// NativeCompareComponentsIn compares names empirically in a private scratch
// directory created and cleaned only beneath technicalParent. The application
// uses a shared output root for technical and media data.
func NativeCompareComponentsIn(ctx context.Context, namespaceParent, technicalParent OutputDirectory, a, b string) (bool, error) {
	return nativeCompareComponentsIn(ctx, namespaceParent, technicalParent, a, b)
}

func nativeCompareComponentsIn(ctx context.Context, namespaceParent, technicalParent OutputDirectory, a, b string) (bool, error) {
	if err := validateNamespaceProbeComponent(a); err != nil {
		return false, err
	}
	if err := validateNamespaceProbeComponent(b); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if namespaceParent == nil || technicalParent == nil {
		return false, errors.Join(ErrUnsupported, errors.New("sourcefs: output cleanup capabilities are unavailable"))
	}
	cleanup, ok := technicalParent.(OutputCleanup)
	if !ok {
		return false, ErrUnsupported
	}

	for attempts := 0; attempts < 8; attempts++ {
		scratchName := ".namespace-probe-" + uuid.NewString()
		scratch, err := technicalParent.CreateDirExclusive(ctx, scratchName)
		if err == nil {
			return compareInOwnedScratch(ctx, cleanup, scratchName, scratch, a, b)
		}
		if !errors.Is(err, fs.ErrExist) {
			return false, err
		}
	}
	return false, fmt.Errorf("sourcefs: unable to allocate private namespace probe directory")
}

func validateNamespaceProbeComponent(name string) error {
	if !utf8.ValidString(name) || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:\x00") {
		return ErrInvalidPath
	}
	return nil
}

func compareInOwnedScratch(ctx context.Context, parentCleanup OutputCleanup, scratchName string, scratch OutputDirectory, a, b string) (equivalent bool, resultErr error) {
	cleanup, cleanupOK := scratch.(OutputCleanup)
	type probeFile struct {
		name string
		file OutputFile
		info fs.FileInfo
	}
	var owned []probeFile
	workCtx := context.WithoutCancel(ctx)
	defer func() {
		for _, entry := range owned {
			resultErr = errors.Join(resultErr, entry.file.Close())
			if cleanupOK && entry.info != nil {
				resultErr = errors.Join(resultErr, cleanup.RemoveOwnedRegular(workCtx, entry.name, entry.info))
			}
		}
		resultErr = errors.Join(resultErr, scratch.Close(), parentCleanup.RemoveEmptyChildDir(workCtx, scratchName))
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
