package service

import (
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// IncomingCompilationReplay holds detached inputs for a diagnostic comparison.
// FreshBaseline ignores saved membership; Baseline and Reconciled retain it.
type IncomingCompilationReplay struct {
	Files          []IncomingFile
	Baseline       []IncomingGroup
	FreshBaseline  []IncomingGroup
	Reconciled     []IncomingGroup
	Linked         map[uuid.UUID]bool
	SkippedFolders int
}

// PrepareIncomingCompilationReplay projects a read-only grouping partition.
// A pending capture blocks its whole immediate folder, even if it is linked.
func PrepareIncomingCompilationReplay(partition persistence.IncomingGroupingPartition) (IncomingCompilationReplay, error) {
	pending := pendingIncomingFolders(partition.Captures)
	captures := make([]persistence.IncomingGroupingCapture, 0, len(partition.Captures))
	linked := make(map[uuid.UUID]bool)
	for _, capture := range partition.Captures {
		if capture.RootStale {
			continue
		}
		if capture.Linked {
			linked[capture.VariantID] = true
		}
		folder := incomingDirectFolder(capture.RootID, capture.RelativePath)
		if !pending[folder] && !capture.NonAudioAnalysisSettled && incomingCaptureReady(capture) {
			captures = append(captures, capture)
		}
	}
	view, err := incomingGroupingCaptureView(captures, partition.Groups)
	if err != nil {
		return IncomingCompilationReplay{}, err
	}
	groups, err := reconcileIncomingGroupsWith(view, partition.Groups, func(fresh []IncomingFile) ([]IncomingGroup, error) {
		return groupIncomingFilesByEdition(fresh, nil)
	})
	if err != nil {
		return IncomingCompilationReplay{}, err
	}
	reconciled, err := reconcileIncomingGroups(view, partition.Groups)
	if err != nil {
		return IncomingCompilationReplay{}, err
	}
	freshBaseline, err := groupIncomingFilesByEdition(view.Files, nil)
	if err != nil {
		return IncomingCompilationReplay{}, err
	}
	return IncomingCompilationReplay{
		Files:          view.Files,
		FreshBaseline:  freshBaseline,
		Baseline:       visibleIncomingGroups(groups),
		Reconciled:     visibleIncomingGroups(reconciled),
		Linked:         linked,
		SkippedFolders: len(pending),
	}, nil
}
