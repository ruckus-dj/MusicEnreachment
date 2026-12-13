package service

import (
	"context"
	"errors"
	"fmt"
	"path"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// verifyPublicationTargetAtAuthorizedPath confirms what a new reader will
// find at the registered path. A check through only the pinned mutation
// parent cannot establish this after an out-of-contract namespace change.
func verifyPublicationTargetAtAuthorizedPath(ctx context.Context, outputRoot, relative string, expected persistence.PublicationFileIdentity) (resultErr error) {
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, outputRoot)
	if err != nil {
		return fmt.Errorf("reopen configured publication root: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	parent, chain, err := openExistingPublicationParent(ctx, root, relative)
	if err != nil {
		return fmt.Errorf("reopen authorized publication parent: %w", err)
	}
	defer closeOutputChain(chain)

	info, digest, err := observePublicationCandidate(ctx, parent, path.Base(relative), true)
	if err != nil {
		return fmt.Errorf("read publication at the authorized path: %w", err)
	}
	if !matchesPreparedPublicationStamp(info, expected) || digest != expected.SHA256 {
		return errors.New("publication at the authorized path does not match the saved candidate")
	}
	return verifyPublicationParentChain(ctx, root, chain)
}
