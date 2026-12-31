package persistence

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestMusicBrainzRecordingPublicationFieldsProjectAcceptedRelationships(t *testing.T) {
	const artistID = "4200cf5e-1707-4dcc-8562-f3d6d20af822"
	const workID = "b03d7797-dcd1-45ea-8888-46b4da30df92"
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{
		"isrcs": ["GBUM71505611", "USUM71501762", "GBUM71505611"],
		"relations": [
			{"target-type":"artist","type":"instrument","target-credit":"Guitar Credit","attributes":["guitar","guest"],"attribute-credits":{"guitar":"electric guitar"},"artist":{"id":"`+artistID+`","name":"Artist"}},
			{"target-type":"artist","type":"producer","artist":{"id":"`+artistID+`","name":"Artist"}},
			{"target-type":"work","type":"performance","work":{"id":"`+workID+`","title":"A Work","relations":[
				{"target-type":"artist","type":"composer","artist":{"id":"`+artistID+`","name":"Composer"}},
				{"target-type":"artist","type":"lyricist","artist":{"name":"Lyricist"}},
				{"target-type":"artist","type":"producer","artist":{"name":"Not the recording producer"}}
			]}},
			{"target-type":"work","type":"samples material","work":{"title":"Not a performed work"}}
		]
	}`), &fields); err != nil {
		t.Fatal(err)
	}
	desired := librarymetadata.Envelope{
		Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition,
		Desired: musicBrainzRecordingPublicationFields(fields),
	}
	input := publication.TagProjectionInput{
		Release:         publication.ReleaseTags{Title: "Album", ArtistCreditTerminal: true},
		Position:        publication.PositionTags{Title: "Song", ArtistCreditTerminal: true, Desired: &desired},
		OutputContainer: publication.AudioContainerFLAC,
	}
	result, err := publication.ProjectTags(input)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string][]string{
		"ISRC":                      {"GBUM71505611", "USUM71501762"},
		"WORK":                      {"A Work"},
		"MUSICBRAINZ_WORKID":        {workID},
		"COMPOSER":                  {"Composer"},
		"MUSICBRAINZ_COMPOSERID":    {artistID},
		"LYRICIST":                  {"Lyricist"},
		"PRODUCER":                  {"Artist"},
		"PERFORMER:ELECTRIC GUITAR": {"Guitar Credit"},
	} {
		if got := result.Tags[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	const zero = "00000000-0000-0000-0000-000000000000"
	raw := strings.NewReplacer(artistID, zero, workID, zero).Replace(string(fields["relations"]))
	fields["relations"] = json.RawMessage(raw)
	desired.Desired = musicBrainzRecordingPublicationFields(fields)
	result, err = publication.ProjectTags(input)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Tags["WORK"], []string{"A Work"}) || !reflect.DeepEqual(result.Tags["COMPOSER"], []string{"Composer"}) {
		t.Fatalf("lost accepted names: %v", result.Tags)
	}
	for key, values := range result.Tags {
		if strings.HasPrefix(key, "MUSICBRAINZ_") && len(values) != 0 {
			t.Fatalf("projected zero identity: %s=%v", key, values)
		}
	}
}
