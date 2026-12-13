package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type SourceEnumerationScope = persistence.SourceEnumerationScope

// enumerateSourceTree enumerates approved files and records unreadable scopes.
// Cancellation, namespace changes and visitor failures abort rather than
// yielding a partial result that could be mistaken for an authoritative
// inventory.
func enumerateSourceTree(
	ctx context.Context, opener sourcefs.Opener, rootPath string,
	onUnreadable func(SourceEnumerationScope, error), visit SourceWalkVisitor,
) ([]SourceEnumerationScope, error) {
	scopes := make([]SourceEnumerationScope, 0)
	recordUnreadable := func(relativePath, kind string, err error) {
		scope := SourceEnumerationScope{RelativePath: filepath.ToSlash(relativePath), Kind: kind}
		scopes = append(scopes, scope)
		if onUnreadable != nil {
			onUnreadable(scope, err)
		}
	}
	if !filepath.IsAbs(rootPath) {
		return nil, deliverydiagnostic.WithFacts(fmt.Errorf("enumerate source tree: root %q is not an absolute path", rootPath),
			deliverydiagnostic.Facts{Reason: "invalid_input", NextStep: deliverydiagnostic.NextCheckInputs})
	}
	rootPath = filepath.Clean(rootPath)
	if err := sourcefs.ValidateRootPathSupport(rootPath); err != nil {
		return nil, fmt.Errorf("enumerate source tree: %w", err)
	}
	root, err := opener.OpenRoot(ctx, rootPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("open source root: %w", ctx.Err())
		}
		recordUnreadable("", "root", err)
		return scopes, nil
	}
	defer func() { _ = root.Close() }()

	var observed []SourceWalkEntry
	var walk func(sourcefs.Directory, string, bool) error
	walk = func(directory sourcefs.Directory, relative string, isRoot bool) error {
		if !isRoot {
			defer func() { _ = directory.Close() }()
		}
		for {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("enumerate source tree: %w", err)
			}
			entries, readErr := directory.ReadDir(ctx, sourceWalkReadBatch)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("enumerate source tree: %w", ctxErr)
			}
			if readErr != nil && (!errors.Is(readErr, io.EOF) || len(entries) == 0) {
				if errors.Is(readErr, io.EOF) && len(entries) == 0 {
					return nil
				}
				kind := "subtree"
				if isRoot {
					kind = "root"
				}
				recordUnreadable(relative, kind, readErr)
				return nil
			}
			readFailed := readErr != nil && !errors.Is(readErr, io.EOF)
			if readFailed {
				kind := "subtree"
				if isRoot {
					kind = "root"
				}
				recordUnreadable(relative, kind, readErr)
			}
			for _, item := range entries {
				if err := ctx.Err(); err != nil {
					return fmt.Errorf("enumerate source tree: %w", err)
				}
				child := item.Name
				if relative != "" {
					child = filepath.Join(relative, item.Name)
				}
				if item.Kind == sourcefs.KindExcluded {
					continue
				}
				if item.Kind == sourcefs.KindDir || item.Kind == sourcefs.KindUnknown {
					childDir, openErr := directory.OpenDir(ctx, item.Name)
					if openErr == nil {
						if item.Kind == sourcefs.KindUnknown {
							info, statErr := childDir.Stat(ctx)
							if statErr != nil {
								_ = childDir.Close()
								if ctx.Err() != nil {
									return fmt.Errorf("enumerate source tree: %w", ctx.Err())
								}
								recordUnreadable(child, "subtree", statErr)
								continue
							}
							if !info.IsDir() {
								_ = childDir.Close()
								continue
							}
						}
						if err := walk(childDir, child, false); err != nil {
							return err
						}
						continue
					}
					if errors.Is(openErr, sourcefs.ErrLink) {
						continue
					}
					if errors.Is(openErr, sourcefs.ErrNotDirectory) || errors.Is(openErr, sourcefs.ErrNotRegular) {
						if item.Kind == sourcefs.KindDir {
							continue
						}
						// An unknown entry may be a regular file. Fall through to the
						// approved-extension/open-regular path below.
					} else {
						if ctx.Err() != nil {
							return fmt.Errorf("enumerate source tree: %w", ctx.Err())
						}
						recordUnreadable(child, "subtree", openErr)
						continue
					}
				}
				if _, approved := sourceWalkExtensions[strings.ToLower(filepath.Ext(item.Name))]; !approved {
					continue
				}
				file, openErr := directory.OpenRegular(ctx, item.Name)
				if openErr != nil {
					if errors.Is(openErr, sourcefs.ErrLink) || errors.Is(openErr, sourcefs.ErrNotRegular) {
						continue
					}
					if ctx.Err() != nil {
						return fmt.Errorf("enumerate source tree: %w", ctx.Err())
					}
					recordUnreadable(child, "file", openErr)
					continue
				}
				info, statErr := file.Stat(ctx)
				sidecar := statErr == nil && info != nil && info.Mode().IsRegular() && strings.HasPrefix(item.Name, "._") &&
					isAppleDoubleSourceFile(ctx, file)
				closeErr := file.Close()
				if ctx.Err() != nil {
					return fmt.Errorf("enumerate source tree: %w", ctx.Err())
				}
				if statErr != nil {
					recordUnreadable(child, "file", statErr)
					continue
				}
				if closeErr != nil {
					return fmt.Errorf("close source file %q: %w", child, closeErr)
				}
				if info == nil {
					recordUnreadable(child, "file", fmt.Errorf("source file information is unavailable"))
					continue
				}
				if !info.Mode().IsRegular() || sidecar {
					continue
				}
				version, ok := fileversion.Observe(info)
				if !ok {
					recordUnreadable(child, "file", fmt.Errorf("source file version is unavailable"))
					continue
				}
				entry := SourceWalkEntry{RelativePath: child, SizeBytes: version.SizeBytes, Mtime: version.MTime}
				if err := visit(entry); err != nil {
					return fmt.Errorf("visit source file %q: %w", child, err)
				}
				observed = append(observed, entry)
				if err := ctx.Err(); err != nil {
					return fmt.Errorf("enumerate source tree: %w", err)
				}
			}
			if readFailed || len(entries) < sourceWalkReadBatch {
				return nil
			}
		}
	}
	if err := walk(root, "", true); err != nil {
		return nil, err
	}
	if !sourceEnumerationCandidateUnreadable("", scopes) {
		if err := sourceScanConfirmNamespace(ctx, opener, rootPath, observed); err != nil {
			return nil, fmt.Errorf("confirm source root namespace: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("enumerate source tree: %w", err)
	}
	return scopes, nil
}

func isAppleDoubleSourceFile(ctx context.Context, file sourcefs.RegularFile) bool {
	var signature [4]byte
	err := file.Borrow(ctx, func(input *os.File) error {
		_, err := io.ReadFull(input, signature[:])
		return err
	})
	return err == nil && signature == [4]byte{0x00, 0x05, 0x16, 0x07}
}
