package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type movePublicationFile struct {
	Target   string         `json:"target"`
	Payload  *toolFileStamp `json:"payload,omitempty"`
	Original *toolFileStamp `json:"original,omitempty"`
	Linked   bool           `json:"linked,omitempty"`
	Restored bool           `json:"restored,omitempty"`
}

type movePublication struct {
	Version     int                   `json:"version"`
	OperationID uuid.UUID             `json:"operation_id"`
	NewRoot     string                `json:"new_root"`
	Files       []movePublicationFile `json:"files"`
}

func movePublicationPath(staging string) string {
	return filepath.Join(staging, "publication.json")
}

func loadMovePublication(staging string, operationID uuid.UUID, snapshot service.MoveSnapshot) (*movePublication, error) {
	path := movePublicationPath(staging)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect move publication: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, fmt.Errorf("move publication has an invalid file type or size")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read move publication: %w", err)
	}
	var publication movePublication
	if err := json.Unmarshal(raw, &publication); err != nil {
		return nil, fmt.Errorf("decode move publication: %w", err)
	}
	if publication.Version != 2 || publication.OperationID != operationID || publication.NewRoot != snapshot.NewRoot || len(publication.Files) != len(snapshot.Files) {
		return nil, fmt.Errorf("move publication identity changed")
	}
	for index, file := range snapshot.Files {
		record := publication.Files[index]
		if record.Target != filepath.Clean(file.TargetPath) ||
			(record.Payload != nil && (record.Payload.Type != 0 || record.Payload.Size != file.Size)) ||
			(record.Original != nil) != slices.Contains(snapshot.ConfirmedConflicts, record.Target) ||
			(record.Linked && record.Payload == nil) || (record.Restored && record.Original == nil) {
			return nil, fmt.Errorf("move publication executable identity changed")
		}
	}
	return &publication, nil
}

func newMovePublication(staging string, operationID uuid.UUID, snapshot service.MoveSnapshot) (*movePublication, error) {
	publication := &movePublication{
		Version:     2,
		OperationID: operationID,
		NewRoot:     snapshot.NewRoot,
		Files:       make([]movePublicationFile, len(snapshot.Files)),
	}
	for index, file := range snapshot.Files {
		target := filepath.Clean(file.TargetPath)
		record := movePublicationFile{Target: target}
		if slices.Contains(snapshot.ConfirmedConflicts, target) {
			info, err := inspectToolFile(snapshot.NewRoot, target, true)
			if err != nil {
				return nil, err
			}
			original := observeToolFile(info)
			record.Original = &original
		}
		publication.Files[index] = record
	}
	if err := saveMovePublication(staging, publication); err != nil {
		return nil, err
	}
	return publication, nil
}

func saveMovePublication(staging string, publication *movePublication) error {
	raw, err := json.Marshal(publication)
	if err != nil {
		return fmt.Errorf("encode move publication: %w", err)
	}
	file, err := os.CreateTemp(staging, ".publication-")
	if err != nil {
		return fmt.Errorf("create move publication: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		return fmt.Errorf("write move publication: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync move publication: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close move publication: %w", err)
	}
	if err := os.Rename(file.Name(), movePublicationPath(staging)); err != nil {
		return fmt.Errorf("publish move journal: %w", err)
	}
	return nil
}

func verifyPublishedMoveTargets(snapshot service.MoveSnapshot, publication *movePublication) error {
	if publication == nil {
		return fmt.Errorf("missing move publication journal")
	}
	for index, file := range snapshot.Files {
		info, err := inspectToolFile(snapshot.NewRoot, file.TargetPath, false)
		if err != nil {
			return err
		}
		record := publication.Files[index]
		if record.Payload.matches(info) && !record.Linked {
			return ambiguousToolTarget(file.TargetPath)
		}
		if !record.Payload.matches(info) {
			return fmt.Errorf("published move target changed")
		}
		if err := tools.VerifySHA256(file.TargetPath, file.SHA256); err != nil {
			return err
		}
	}
	return nil
}
