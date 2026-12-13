package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationWorkspaceCleanupError struct {
	reason string
	cause  error
}

func (err publicationWorkspaceCleanupError) Error() string {
	return "publication workspace cleanup: " + err.reason
}
func (err publicationWorkspaceCleanupError) Unwrap() error { return err.cause }

func publicationWorkspaceCleanupReason(err error) string {
	var failure publicationWorkspaceCleanupError
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.As(err, &failure):
		return failure.reason
	case errors.Is(err, sourcefs.ErrLink), errors.Is(err, sourcefs.ErrNotRegular),
		errors.Is(err, sourcefs.ErrRegisteredArtifactChanged):
		return "unknown_contents"
	default:
		return "cleanup_failed"
	}
}

// cleanRegisteredPublicationWorkspace runs only inside the repository's fenced
// callback. Journal advances must survive a failed or interrupted callback.
func cleanRegisteredPublicationWorkspace(ctx context.Context, row persistence.PublicationWorkspaceCleanupRow,
	journal persistence.PublicationWorkspaceCleanupJournal, opener sourcefs.OutputOpener,
) error {
	if err := cleanFencedPublicationWorkspace(ctx, row, journal, opener); err != nil {
		return publicationWorkspaceCleanupError{reason: publicationWorkspaceCleanupReason(err), cause: err}
	}
	return nil
}

func cleanFencedPublicationWorkspace(ctx context.Context, row persistence.PublicationWorkspaceCleanupRow,
	journal persistence.PublicationWorkspaceCleanupJournal, opener sourcefs.OutputOpener,
) (resultErr error) {
	workspace := row.Workspace
	name := path.Base(workspace.RelativePath)
	if !validPublicationWorkspaceCleanupPath(workspace, row.Kind) {
		return publicationWorkspaceCleanupError{reason: "unconfirmed"}
	}
	root, err := opener.OpenRoot(ctx, workspace.RootPath)
	if err != nil {
		return publicationWorkspaceCleanupError{reason: "root_unavailable", cause: err}
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	parent, chain, err := openExistingPublicationParent(ctx, root, workspace.RelativePath)
	if err != nil {
		return publicationWorkspaceCleanupError{reason: "root_unavailable", cause: err}
	}
	defer func() { resultErr = errors.Join(resultErr, closePublicationParentChain(chain)) }()
	verifyParent := func() error {
		if err := verifyPublicationParentChain(ctx, root, chain); err != nil {
			return publicationWorkspaceCleanupError{reason: "root_unavailable", cause: err}
		}
		return nil
	}
	if err := verifyParent(); err != nil {
		return err
	}
	dir, err := openExistingPublicationStagingDir(ctx, parent, name)
	if errors.Is(err, fs.ErrNotExist) {
		if err := syncPublicationDirectories(ctx, parent); err != nil {
			return err
		}
		return retireAbsentPublicationWorkspace(ctx, journal, parent, name, verifyParent)
	}
	if err != nil {
		return publicationWorkspaceCleanupError{reason: "unconfirmed", cause: err}
	}
	defer func() {
		if dir != nil {
			resultErr = errors.Join(resultErr, dir.Close())
		}
	}()
	parentCleanup, ok := parent.(sourcefs.OutputCleanup)
	if !ok {
		return sourcefs.ErrUnsupported
	}
	if !row.Bootstrap.DirectoryCreated || row.Bootstrap.Marker == nil || !row.Bootstrap.Marker.Valid() {
		return publicationWorkspaceCleanupError{reason: "unconfirmed"}
	}
	verifyDirectory := func() error {
		if err := verifyParent(); err != nil {
			return err
		}
		if err := parent.VerifyChild(ctx, name); err != nil {
			return publicationWorkspaceCleanupError{reason: "unconfirmed", cause: err}
		}
		return nil
	}
	if row.Kind == persistence.PublicationWorkspacePrepared {
		quota, err := acquirePublicationWorkspaceCleanupLease(ctx, parent, publicationStagingQuotaLock)
		if errors.Is(err, fs.ErrNotExist) {
			return publicationWorkspaceCleanupError{reason: "unconfirmed", cause: err}
		}
		if err != nil {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, quota.Close()) }()
	}
	if err := verifyDirectory(); err != nil {
		return err
	}
	if err := unlinkPublicationWorkspaceFiles(ctx, row, journal, dir, verifyDirectory); err != nil {
		return err
	}
	if err := verifyDirectory(); err != nil {
		return err
	}
	if err := dir.Close(); err != nil {
		return err
	}
	dir = nil
	if err := parentCleanup.RemoveEmptyChildDir(ctx, name); err != nil {
		return err
	}
	if err := syncPublicationDirectories(ctx, parent); err != nil {
		return err
	}
	return retireAbsentPublicationWorkspace(ctx, journal, parent, name, verifyParent)
}

func validPublicationWorkspaceCleanupPath(workspace persistence.PublicationWorkspace, kind persistence.PublicationWorkspaceKind) bool {
	relative := workspace.RelativePath
	if workspace.ID == uuid.Nil || !filepath.IsAbs(workspace.RootPath) || filepath.Clean(workspace.RootPath) != workspace.RootPath ||
		!fs.ValidPath(relative) || strings.ContainsAny(relative, "\\:\x00") {
		return false
	}
	switch kind {
	case persistence.PublicationWorkspaceOrdinary:
		return path.Base(relative) == simplePublicationStagingPrefix+workspace.ID.String()
	case persistence.PublicationWorkspacePrepared:
		return relative == path.Join(publicationStagingTechnicalDir, publicationStagingDir, workspace.ID.String())
	default:
		return false
	}
}

func retireAbsentPublicationWorkspace(ctx context.Context, journal persistence.PublicationWorkspaceCleanupJournal,
	parent sourcefs.OutputDirectory, name string, verifyParent func() error,
) error {
	if err := verifyParent(); err != nil {
		return err
	}
	err := parent.VerifyChild(ctx, name)
	if !errors.Is(err, fs.ErrNotExist) {
		return publicationWorkspaceCleanupError{reason: "unconfirmed", cause: err}
	}
	return journal.Retire(ctx)
}

func acquirePublicationWorkspaceCleanupLease(ctx context.Context, dir sourcefs.OutputDirectory, name string) (sourcefs.RegularFile, error) {
	lease, err := tools.TryExistingPublicationStagingLease(ctx, dir, name)
	if err != nil {
		return nil, err
	}
	if lease == nil {
		return nil, publicationWorkspaceCleanupError{reason: "busy"}
	}
	return lease, nil
}

func unlinkPublicationWorkspaceFiles(ctx context.Context, row persistence.PublicationWorkspaceCleanupRow,
	journal persistence.PublicationWorkspaceCleanupJournal, dir sourcefs.OutputDirectory, verifyDirectory func() error,
) (resultErr error) {
	reader, readable := dir.(sourcefs.OutputDirectoryLimitedReader)
	cleanup, cleanable := dir.(sourcefs.OutputCleanup)
	mutation, canOpen := dir.(sourcefs.OutputMutation)
	if !readable || !cleanable || !canOpen {
		return sourcefs.ErrUnsupported
	}
	payloadName := ""
	if row.Payload != nil {
		payloadName = row.Payload.FileName
		digest, err := hex.DecodeString(row.Payload.SHA256)
		if !validSimpleStagingCandidateName(payloadName) || !row.Payload.Stamp.Valid() || err != nil || len(digest) != sha256.Size {
			return publicationWorkspaceCleanupError{reason: "unconfirmed"}
		}
	}
	phase := row.Phase
	lease, err := acquirePublicationWorkspaceCleanupLease(ctx, dir, publicationStagingWriterLock)
	if errors.Is(err, fs.ErrNotExist) {
		if phase != persistence.PublicationWorkspaceCleanupPhaseMarkerUnlink {
			return publicationWorkspaceCleanupError{reason: "unconfirmed", cause: err}
		}
		return syncEmptyPublicationWorkspace(ctx, dir, reader, verifyDirectory)
	}
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, lease.Close()) }()
	markerContents := ""
	if row.Kind == persistence.PublicationWorkspaceOrdinary {
		markerContents = row.Workspace.ID.String()
	}
	marker, err := verifyPublicationWorkspaceCleanupMarker(ctx, lease, *row.Bootstrap.Marker, markerContents)
	if err != nil {
		return err
	}
	verifyMarker := func() error {
		if err := verifyDirectory(); err != nil {
			return err
		}
		named, err := mutation.OpenExistingRegular(ctx, publicationStagingWriterLock)
		if err != nil {
			return publicationWorkspaceCleanupError{reason: "unconfirmed", cause: err}
		}
		_, err = verifyPublicationWorkspaceCleanupMarker(ctx, named, *row.Bootstrap.Marker, markerContents)
		return errors.Join(err, named.Close())
	}
	for {
		if err := verifyMarker(); err != nil {
			return err
		}
		allowedPayload := payloadName
		if phase == persistence.PublicationWorkspaceCleanupPhaseMarkerUnlink {
			allowedPayload = ""
		}
		payloadFound, err := publicationWorkspaceCleanupContents(ctx, reader, allowedPayload)
		if err != nil {
			return err
		}
		switch phase {
		case persistence.PublicationWorkspaceCleanupPhasePending:
			// A settled install may already have moved the known payload out
			// of staging. Its absence is not evidence about the public output.
			next := persistence.PublicationWorkspaceCleanupPhaseMarkerUnlink
			if payloadFound {
				if _, err := verifyPublicationWorkspaceCleanupPayload(ctx, row, dir); err != nil {
					return err
				}
				next = persistence.PublicationWorkspaceCleanupPhasePayloadUnlink
			}
			if err := journal.Advance(ctx, phase, next); err != nil {
				return err
			}
			phase = next
		case persistence.PublicationWorkspaceCleanupPhasePayloadUnlink:
			if row.Payload == nil {
				return publicationWorkspaceCleanupError{reason: "unconfirmed"}
			}
			if payloadFound {
				info, err := verifyPublicationWorkspaceCleanupPayload(ctx, row, dir)
				if err != nil {
					return err
				}
				if err := verifyMarker(); err != nil {
					return err
				}
				stillPresent, err := publicationWorkspaceCleanupContents(ctx, reader, payloadName)
				if err != nil {
					return err
				}
				if !stillPresent {
					return publicationWorkspaceCleanupError{reason: "unconfirmed"}
				}
				if err := cleanup.RemoveOwnedRegular(ctx, payloadName, info); err != nil {
					return err
				}
			}
			if err := syncPublicationDirectories(ctx, dir); err != nil {
				return err
			}
			next := persistence.PublicationWorkspaceCleanupPhaseMarkerUnlink
			if err := journal.Advance(ctx, phase, next); err != nil {
				return err
			}
			phase = next
		case persistence.PublicationWorkspaceCleanupPhaseMarkerUnlink:
			if err := verifyMarker(); err != nil {
				return err
			}
			if err := cleanup.RemoveOwnedRegular(ctx, publicationStagingWriterLock, marker); err != nil {
				return err
			}
			// Windows finalizes deletion only after the remaining handle closes.
			if err := lease.Close(); err != nil {
				return err
			}
			return syncEmptyPublicationWorkspace(ctx, dir, reader, verifyDirectory)
		default:
			return publicationWorkspaceCleanupError{reason: "unconfirmed"}
		}
	}
}

func verifyPublicationWorkspaceCleanupMarker(ctx context.Context, marker sourcefs.RegularFile, stamp fileversion.Stamp,
	contents string,
) (fs.FileInfo, error) {
	info, err := marker.Stat(ctx)
	if err != nil {
		return nil, err
	}
	changed := publicationWorkspaceCleanupError{reason: "unknown_contents"}
	if !stamp.Matches(info) || info.Size() != int64(len(contents)) {
		return nil, changed
	}
	if contents == "" {
		return info, nil
	}
	if err := marker.Borrow(ctx, func(file *os.File) error {
		// Ordinary marker contents are one canonical workspace UUID.
		actual := make([]byte, len(contents))
		if _, err := file.ReadAt(actual, 0); err != nil {
			return publicationWorkspaceCleanupError{reason: "unknown_contents", cause: err}
		}
		if string(actual) != contents {
			return changed
		}
		return nil
	}); err != nil {
		return nil, err
	}
	after, err := marker.Stat(ctx)
	if err != nil {
		return nil, err
	}
	if !stamp.Matches(after) {
		return nil, changed
	}
	return after, nil
}

func publicationWorkspaceCleanupContents(ctx context.Context, reader sourcefs.OutputDirectoryLimitedReader, payloadName string) (bool, error) {
	allowed := 1
	if payloadName != "" {
		allowed++
	}
	entries, err := reader.ReadDirLimit(ctx, allowed+1)
	if err != nil {
		return false, err
	}
	if len(entries) > allowed {
		return false, publicationWorkspaceCleanupError{reason: "unknown_contents"}
	}
	var markerFound, payloadFound bool
	for _, entry := range entries {
		if entry.Kind == sourcefs.KindRegular {
			switch {
			case entry.Name == publicationStagingWriterLock && !markerFound:
				markerFound = true
				continue
			case payloadName != "" && entry.Name == payloadName && !payloadFound:
				payloadFound = true
				continue
			}
		}
		return false, publicationWorkspaceCleanupError{reason: "unknown_contents"}
	}
	if !markerFound {
		return false, publicationWorkspaceCleanupError{reason: "unconfirmed"}
	}
	return payloadFound, nil
}

func verifyPublicationWorkspaceCleanupPayload(ctx context.Context, row persistence.PublicationWorkspaceCleanupRow,
	dir sourcefs.OutputDirectory,
) (_ fs.FileInfo, resultErr error) {
	payload := row.Payload
	file, err := dir.(sourcefs.OutputMutation).OpenExistingRegular(ctx, payload.FileName)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	info, err := file.Stat(ctx)
	if err != nil {
		return nil, err
	}
	if !payload.Stamp.Matches(info) {
		return nil, publicationWorkspaceCleanupError{reason: "unknown_contents"}
	}
	digest, err := sourcefs.SHA256(ctx, file)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat(ctx)
	if err != nil {
		return nil, err
	}
	if !payload.Stamp.Matches(after) || !strings.EqualFold(payload.SHA256, hex.EncodeToString(digest[:])) {
		return nil, publicationWorkspaceCleanupError{reason: "unknown_contents"}
	}
	if err := verifyPublicationCandidateMeasurement(ctx, dir, payload.FileName, after); err != nil {
		return nil, publicationWorkspaceCleanupError{reason: "unknown_contents", cause: err}
	}
	return after, nil
}

func syncEmptyPublicationWorkspace(ctx context.Context, dir sourcefs.OutputDirectory, reader sourcefs.OutputDirectoryLimitedReader,
	verifyDirectory func() error,
) error {
	if err := verifyDirectory(); err != nil {
		return err
	}
	entries, err := reader.ReadDirLimit(ctx, 1)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return publicationWorkspaceCleanupError{reason: "unknown_contents"}
	}
	return syncPublicationDirectories(ctx, dir)
}
