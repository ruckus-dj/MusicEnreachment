package service

import (
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// IncomingAlbumSequenceReplay holds detached inputs for a diagnostic comparison.
// FreshBaseline ignores saved membership; Baseline and Reconciled retain it.
type IncomingAlbumSequenceReplay struct {
	Files          []IncomingFile
	Baseline       []IncomingGroup
	FreshBaseline  []IncomingGroup
	Reconciled     []IncomingGroup
	Linked         map[domain.IncomingMemberID]bool
	SkippedFolders int
}

// PrepareIncomingAlbumSequenceReplay projects a read-only grouping partition.
// A pending capture blocks its whole immediate folder, even if it is linked.
func PrepareIncomingAlbumSequenceReplay(partition persistence.IncomingGroupingPartition) (IncomingAlbumSequenceReplay, error) {
	pending := pendingIncomingFolders(partition.Captures)
	captures := make([]persistence.IncomingGroupingCapture, 0, len(partition.Captures))
	linked := make(map[domain.IncomingMemberID]bool)
	for _, capture := range partition.Captures {
		if capture.RootStale {
			continue
		}
		if capture.Linked {
			linked[capture.MemberID()] = true
		}
		folder := incomingDirectFolder(capture.RootID, capture.RelativePath)
		if !pending[folder] && !capture.NonAudioAnalysisSettled && incomingCaptureReady(capture) {
			captures = append(captures, capture)
		}
	}
	view, err := incomingGroupingCaptureView(captures, partition.Groups)
	if err != nil {
		return IncomingAlbumSequenceReplay{}, err
	}
	groups, err := reconcileIncomingGroupsWith(view, partition.Groups, func(fresh []IncomingFile) ([]IncomingGroup, error) {
		return groupIncomingFilesByEdition(fresh, nil)
	})
	if err != nil {
		return IncomingAlbumSequenceReplay{}, err
	}
	reconciled, err := reconcileIncomingGroups(view, partition.Groups)
	if err != nil {
		return IncomingAlbumSequenceReplay{}, err
	}
	freshBaseline, err := groupIncomingFilesByEdition(view.Files, nil)
	if err != nil {
		return IncomingAlbumSequenceReplay{}, err
	}
	return IncomingAlbumSequenceReplay{
		Files:          view.Files,
		FreshBaseline:  freshBaseline,
		Baseline:       visibleIncomingGroups(groups),
		Reconciled:     visibleIncomingGroups(reconciled),
		Linked:         linked,
		SkippedFolders: len(pending),
	}, nil
}
