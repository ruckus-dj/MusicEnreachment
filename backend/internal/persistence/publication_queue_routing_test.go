package persistence

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPublicationUsesPreparationQueueOnlyForFirstAudio(t *testing.T) {
	t.Parallel()

	generation := uuid.New()
	for _, test := range []struct {
		name               string
		input              PublicationInputs
		expectedGeneration *uuid.UUID
		matchingMove       bool
		want               bool
	}{
		{name: "first audio", input: PublicationInputs{Audio: &PublicationAudioInput{}}, want: true},
		{name: "existing generation", input: PublicationInputs{Audio: &PublicationAudioInput{}}, expectedGeneration: &generation},
		{name: "audio upgrade remains on installer until candidate recovery is proven", input: PublicationInputs{Audio: &PublicationAudioInput{}, AudioUpgrade: &PublicationAudioUpgradeInput{}}, expectedGeneration: &generation},
		{name: "matching recheck move", input: PublicationInputs{Audio: &PublicationAudioInput{}}, matchingMove: true},
		{name: "rewrite", input: PublicationInputs{IntentKind: "rewrite"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := publicationUsesPreparationQueue(test.input, test.expectedGeneration, test.matchingMove); got != test.want {
				t.Fatalf("uses preparation queue = %t, want %t", got, test.want)
			}
		})
	}
}

func TestPublicationTrackQueueKeepsPreparedCandidateOnInstaller(t *testing.T) {
	t.Parallel()

	attempt := &TrackPublicationAttempt{}
	queue, err := publicationTrackQueue(t.Context(), nil, uuid.New(), attempt, PublicationInputs{Audio: &PublicationAudioInput{}}, true)
	if err != nil || queue != publication.Queue {
		t.Fatalf("prepared candidate queue = %q, %v; want %q", queue, err, publication.Queue)
	}
	generation := uuid.New()
	attempt.ExpectedGeneration = &generation
	queue, err = publicationTrackQueue(t.Context(), nil, uuid.New(), attempt, PublicationInputs{Audio: &PublicationAudioInput{}}, false)
	if err != nil || queue != publication.Queue {
		t.Fatalf("sequential audio queue = %q, %v; want %q", queue, err, publication.Queue)
	}
}
