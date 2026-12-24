package persistence

import (
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestAutomaticAudioUpgradeAssociationUsesEligibleSnapshotWinner(t *testing.T) {
	input := publicationAudioUpgradeFixture(t)
	input.Audio.AudioFacts.ChannelLayout = "stereo"
	input.Audio.AudioFacts.BitDepth = new(24)
	input.Audio.AudioFacts.SampleRate = new(44100)
	input.AudioUpgrade.Current.AudioFacts.ChannelLayout = "stereo"
	input.AudioUpgrade.Current.AudioFacts.SampleRate = input.Audio.AudioFacts.SampleRate
	selection := PublicationSourceSelection{
		RootID: input.Audio.RootID, LocationID: input.Audio.LocationID, WorkID: input.Audio.WorkID,
		MediaVariantID: input.Audio.MediaVariantID, ConfiguredPath: input.Audio.ConfiguredRootPath,
		InventoryPath: input.Audio.InventoryRootPath, RelativePath: input.Audio.RelativePath,
		SizeBytes: input.Audio.SizeBytes, MTime: input.Audio.MTime,
	}
	selected := FirstPublicationSource{
		Selection: selection, Input: *input.Audio, AssociationID: uuid.New(),
		Quality: input.Audio.AudioFacts, AudioStreamCount: 1, ChannelLayout: "stereo",
	}
	other := selected
	other.AssociationID = uuid.New()
	other.Selection.MediaVariantID = domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	other.Input.MediaVariantID = other.Selection.MediaVariantID
	other.Quality.BitDepth = new(32)
	multiStream := selected
	multiStream.AudioStreamCount = 2
	mismatchedInventory := selected
	mismatchedInventory.Input.RelativePath = "changed.flac"
	unchanged := selected
	unchanged.Quality = input.AudioUpgrade.Current.AudioFacts

	for _, tt := range []struct {
		name        string
		sources     []FirstPublicationSource
		receipt     uuid.UUID
		approved    *uuid.UUID
		frozenFacts *PersistedAudioFacts
		wantSuccess bool
	}{
		{name: "unselected winner", sources: []FirstPublicationSource{selected}, wantSuccess: true},
		{name: "better alternative", sources: []FirstPublicationSource{selected, other}},
		{name: "receipt excluded", sources: []FirstPublicationSource{selected, other}, receipt: other.AssociationID, wantSuccess: true},
		{name: "selected is receipt bound", sources: []FirstPublicationSource{selected}, receipt: selected.AssociationID},
		{name: "multiple streams", sources: []FirstPublicationSource{multiStream}},
		{name: "inventory drift", sources: []FirstPublicationSource{mismatchedInventory}},
		{name: "no improvement", sources: []FirstPublicationSource{unchanged}, frozenFacts: &unchanged.Quality},
		{name: "approved association changed", sources: []FirstPublicationSource{selected}, approved: &other.AssociationID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := input.Clone()
			request.Audio.ApprovedAssociationID = tt.approved
			if tt.frozenFacts != nil {
				request.Audio.AudioFacts = *tt.frozenFacts
			}
			receiptBound := map[uuid.UUID]struct{}{tt.receipt: {}}
			got, err := automaticAudioUpgradeAssociation(tt.sources, receiptBound, selection, request)
			if tt.wantSuccess {
				if err != nil || got != selected.AssociationID {
					t.Fatalf("association = %s, %v; want %s", got, err, selected.AssociationID)
				}
			} else if !errors.Is(err, ErrPublicationAdmissionConflict) || got != uuid.Nil {
				t.Fatalf("association = %s, %v; want conflict", got, err)
			}
		})
	}
}

func TestAudioUpgradeAdmissionTargetPreservesExactCurrentPath(t *testing.T) {
	const current = "Artist/Album/current.flac"
	target := PublicationNamespaceNode{NodeKind: "file", RelativePath: "Artist/Album/current.mka"}
	for _, tt := range []struct {
		name     string
		manifest []PublicationNamespaceNode
		want     PublicationNamespaceNode
	}{
		{name: "only extension changes", manifest: []PublicationNamespaceNode{{NodeKind: "dir", RelativePath: "Artist"}, target}, want: target},
		{name: "changed basename", manifest: []PublicationNamespaceNode{{NodeKind: "file", RelativePath: "Artist/Album/other.mka"}}},
		{name: "changed directory", manifest: []PublicationNamespaceNode{{NodeKind: "file", RelativePath: "Artist/Other/current.mka"}}},
		{name: "multiple files", manifest: []PublicationNamespaceNode{target, target}},
		{name: "missing file", manifest: []PublicationNamespaceNode{{NodeKind: "dir", RelativePath: "Artist"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := audioUpgradeAdmissionTarget(tt.manifest, current, "mka")
			if tt.want.NodeKind == "" && !errors.Is(err, ErrPublicationAdmissionConflict) ||
				tt.want.NodeKind != "" && (err != nil || got != tt.want) {
				t.Fatalf("target = %#v, %v; want %#v", got, err, tt.want)
			}
		})
	}
}
