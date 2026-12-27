package persistence

import (
	"testing"

	"github.com/google/uuid"
)

func TestMetadataSourceTokenTracksDecisionInputs(t *testing.T) {
	release, edition, recording, providerTrack := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	album := metadataEditionSnapshot{MetadataEditionSettings: MetadataEditionSettings{
		Editions: []BoundMetadataEdition{{Code: "local", ProviderReleaseID: edition}},
		Selected: &edition, AlbumPin: &edition,
	}}
	policy := CatalogPolicy{Code: "local", Priority: 20, Enabled: true}
	row := metadataSourceRow{
		ID: uuid.New(), TrackID: uuid.New(), RecordingID: &recording,
		CoveredID: &edition, ProviderTrackID: &providerTrack,
	}
	token := func(a metadataEditionSnapshot, p CatalogPolicy, r metadataSourceRow) string {
		t.Helper()
		value, err := metadataSourceToken(release, a, []CatalogPolicy{p}, []metadataSourceRow{r})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	want := token(album, policy, row)
	if want == "" || token(album, policy, row) != want {
		t.Fatal("unchanged metadata source did not produce a stable token")
	}
	// Keep the selected edition and coverage identical in every case.
	type inputs struct {
		album  metadataEditionSnapshot
		policy CatalogPolicy
		row    metadataSourceRow
	}
	for name, change := range map[string]func(*inputs){
		"priority":       func(i *inputs) { i.policy.Priority++ },
		"enabled":        func(i *inputs) { i.policy.Enabled = false },
		"admitted":       func(i *inputs) { i.album.Admitted = true },
		"track owner":    func(i *inputs) { i.row.TrackID = uuid.New() },
		"recording":      func(i *inputs) { i.row.RecordingID = new(uuid.New()) },
		"provider track": func(i *inputs) { i.row.ProviderTrackID = new(uuid.New()) },
	} {
		changed := inputs{album, policy, row}
		change(&changed)
		if token(changed.album, changed.policy, changed.row) == want {
			t.Errorf("token ignored changed %s", name)
		}
	}
}
