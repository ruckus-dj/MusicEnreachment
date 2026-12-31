package librarymetadata

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestDecodeEnvelopeValidatesReleaseValuesAndPreservesEmptyFalseAndDates(t *testing.T) {
	data := `{"version":1,"scope":"release","desired":{
		"title":{"state":"value","value":"","authority":"manual","provenance":{"kind":"manual"}},
		"genre":{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}},
		"compilation":{"state":"value","value":false,"authority":"automatic","provenance":{"kind":"source_metadata","source_field":"COMPILATION"}},
		"release_date":{"state":"value","value":"2024-02-29","authority":"automatic","provenance":{"kind":"provider"}},
		"comment":{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}},
		"website":{"state":"absent","authority":"automatic","provenance":{"kind":"source_metadata"}}
	}}`
	envelope, err := DecodeEnvelope([]byte(data))
	if err != nil {
		t.Fatalf("DecodeEnvelope() error = %v", err)
	}
	if envelope.Desired["title"].Value != "" {
		t.Fatalf("empty string value was not preserved: %#v", envelope.Desired["title"])
	}
	if envelope.Desired["compilation"].Value != false {
		t.Fatalf("false boolean value was not preserved: %#v", envelope.Desired["compilation"])
	}
	if envelope.Desired["genre"].Value != nil || envelope.Desired["genre"].State != StateExplicitEmpty {
		t.Fatalf("explicit empty genre was not represented distinctly: %#v", envelope.Desired["genre"])
	}
	if envelope.Desired["release_date"].Value != "2024-02-29" {
		t.Fatalf("release date value was not preserved: %#v", envelope.Desired["release_date"])
	}
	if envelope.Desired["comment"].Value != nil || envelope.Desired["comment"].State != StateExplicitEmpty {
		t.Fatalf("explicit empty was not represented distinctly: %#v", envelope.Desired["comment"])
	}
	if envelope.Desired["website"].State != StateAbsent {
		t.Fatalf("absent state was not preserved: %#v", envelope.Desired["website"])
	}
}

func TestDecodeEnvelopeValidatesPositionValuesAndPreservesEmptyAndFalse(t *testing.T) {
	data := `{"version":1,"scope":"position","desired":{
		"title":{"state":"value","value":"","authority":"manual","provenance":{"kind":"manual"}},
		"genre":{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}},
		"bpm":{"state":"value","value":120.5,"authority":"automatic","provenance":{"kind":"provider"}},
		"track_number":{"state":"value","value":1,"authority":"manual","provenance":{"kind":"manual"}},
		"comment":{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}},
		"website":{"state":"absent","authority":"automatic","provenance":{"kind":"source_metadata"}}
	}}`
	envelope, err := DecodeEnvelope([]byte(data))
	if err != nil {
		t.Fatalf("DecodeEnvelope() error = %v", err)
	}
	if envelope.Desired["title"].Value != "" {
		t.Fatalf("empty string value was not preserved: %#v", envelope.Desired["title"])
	}
	if envelope.Desired["genre"].Value != nil || envelope.Desired["genre"].State != StateExplicitEmpty {
		t.Fatalf("explicit empty genre was not represented distinctly: %#v", envelope.Desired["genre"])
	}
	if envelope.Desired["track_number"].Value == nil {
		t.Fatal("position integer value was not preserved")
	}
	if envelope.Desired["comment"].Value != nil || envelope.Desired["comment"].State != StateExplicitEmpty {
		t.Fatalf("explicit empty was not represented distinctly: %#v", envelope.Desired["comment"])
	}
	if envelope.Desired["website"].State != StateAbsent {
		t.Fatalf("absent state was not preserved: %#v", envelope.Desired["website"])
	}
}

func TestDecodeEnvelopeValidatesIdentityContributorWorkAndMovementValues(t *testing.T) {
	data := `{"version":1,"scope":"position","desired":{
		"artist_credit":{"state":"value","value":[{"artist_id":"123e4567-e89b-12d3-a456-426614174000","artist_name":"Artist","credit_name":"A","join_phrase":" & ","role":"performer","mbid":"123e4567-e89b-12d3-a456-426614174001"},{"artist_id":"123e4567-e89b-12d3-a456-426614174000","artist_name":"Artist","credit_name":"Artist","join_phrase":""}],"authority":"automatic","provenance":{"kind":"provider"}},
		"recording_mbid":{"state":"value","value":"123e4567-e89b-12d3-a456-426614174002","authority":"automatic","provenance":{"kind":"provider"}},
		"contributors":{"state":"value","value":[{"name":"Composer","role":"composer"},{"name":"Performer","role":"vocals","artist_id":"123e4567-e89b-12d3-a456-426614174000"}],"authority":"automatic","provenance":{"kind":"source_metadata"}},
		"works":{"state":"value","value":[{"name":"Work","mbid":"123e4567-e89b-12d3-a456-426614174003"}],"authority":"automatic","provenance":{"kind":"provider"}},
		"movement":{"state":"value","value":{"name":"Allegro","number":1,"count":3},"authority":"manual","provenance":{"kind":"manual"}}
	}}`
	if _, err := DecodeEnvelope([]byte(data)); err != nil {
		t.Fatalf("DecodeEnvelope() error = %v", err)
	}
}

func TestDecodeEnvelopeRejectsUnknownFieldsAndScopes(t *testing.T) {
	tests := []struct {
		name string
		json string
		want string
	}{
		{"unknown field", `{"version":1,"scope":"release","desired":{"invented":{"state":"absent","authority":"automatic","provenance":{"kind":"provider"}}}}`, "unknown metadata field"},
		{"unsupported scope", `{"version":1,"scope":"album","desired":{}}`, "unknown metadata scope"},
		{"field outside scope", `{"version":1,"scope":"release","desired":{"track_number":{"state":"absent","authority":"automatic","provenance":{"kind":"provider"}}}}`, "not valid for scope"},
		{"unknown envelope property", `{"version":1,"scope":"release","desired":{},"pending":{}}`, "decode local metadata"},
		{"unknown field value property", `{"version":1,"scope":"release","desired":{"title":{"state":"absent","authority":"automatic","provenance":{"kind":"provider"},"pending":true}}}`, "decode local metadata"},
		{"unknown provenance property", `{"version":1,"scope":"release","desired":{"title":{"state":"absent","authority":"automatic","provenance":{"kind":"provider","guessed":true}}}}`, "decode local metadata"},
		{"unknown nested value property", `{"version":1,"scope":"position","desired":{"artist_credit":{"state":"value","value":[{"artist_id":"123e4567-e89b-12d3-a456-426614174000","artist_name":"Name","credit_name":"Name","join_phrase":"","guessed":true}],"authority":"automatic","provenance":{"kind":"provider"}}}}`, "unknown value field"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeEnvelope([]byte(test.json))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("DecodeEnvelope() error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestFieldValueRejectsInvalidStatesAuthorityAndTypes(t *testing.T) {
	tests := []struct {
		name  string
		field string
		json  string
		want  string
	}{
		{"value without payload", "title", `{"state":"value","authority":"manual","provenance":{"kind":"manual"}}`, "requires a value"},
		{"value null payload", "title", `{"state":"value","value":null,"authority":"manual","provenance":{"kind":"manual"}}`, "requires a value"},
		{"absent with payload", "title", `{"state":"absent","value":"x","authority":"manual","provenance":{"kind":"manual"}}`, "must not include a value"},
		{"absent null payload", "title", `{"state":"absent","value":null,"authority":"manual","provenance":{"kind":"manual"}}`, "must not include a value"},
		{"explicit empty payload", "title", `{"state":"explicit_empty","value":"x","authority":"manual","provenance":{"kind":"manual"}}`, "must not include a value"},
		{"explicit empty null payload", "title", `{"state":"explicit_empty","value":null,"authority":"manual","provenance":{"kind":"manual"}}`, "must not include a value"},
		{"bad authority", "title", `{"state":"absent","authority":"maybe","provenance":{"kind":"provider"}}`, "unknown metadata authority"},
		{"unknown provenance", "title", `{"state":"absent","authority":"manual","provenance":{"kind":"unverified"}}`, "unknown metadata provenance"},
		{"bad string type", "title", `{"state":"value","value":12,"authority":"manual","provenance":{"kind":"manual"}}`, "must be a string"},
		{"bad genre list type", "genre", `{"state":"value","value":["ok"],"authority":"automatic","provenance":{"kind":"provider"}}`, "list entry"},
		{"empty genre value list", "genre", `{"state":"value","value":[],"authority":"manual","provenance":{"kind":"manual"}}`, "non-empty genre reference list"},
		{"genre missing source name", "genre", `{"state":"value","value":[{"id":"11111111-1111-4111-8111-111111111111","name":"Rock"}],"authority":"automatic","provenance":{"kind":"provider"}}`, "source_name"},
		{"genre invalid MBID", "genre", `{"state":"value","value":[{"id":"not-an-mbid","source_name":"rock","name":"Rock"}],"authority":"automatic","provenance":{"kind":"provider"}}`, "genre id"},
		{"genre damaged UUID delimiters", "genre", `{"state":"value","value":[{"id":"x12345678-1234-4234-8234-123456789abcy","source_name":"rock","name":"Rock"}],"authority":"automatic","provenance":{"kind":"provider"}}`, "genre id"},
		{"bad bpm", "bpm", `{"state":"value","value":0,"authority":"automatic","provenance":{"kind":"provider"}}`, "positive finite number"},
		{"bad integer", "track_number", `{"state":"value","value":1.5,"authority":"manual","provenance":{"kind":"manual"}}`, "positive integer"},
		{"bad UUID", "artist_credit", `{"state":"value","value":[{"artist_id":"not-a-uuid","artist_name":"A","credit_name":"A","join_phrase":""}],"authority":"automatic","provenance":{"kind":"provider"}}`, "artist_id must be a uuid"},
		{"credit damaged MBID delimiters", "artist_credit", `{"state":"value","value":[{"artist_id":"11111111-1111-4111-8111-111111111111","mbid":"x12345678-1234-4234-8234-123456789abcy","artist_name":"A","credit_name":"A","join_phrase":""}],"authority":"automatic","provenance":{"kind":"provider"}}`, "mbid must be a uuid"},
		{"bad movement count", "movement", `{"state":"value","value":{"name":"I","number":1,"count":0},"authority":"automatic","provenance":{"kind":"provider"}}`, "movement count must be a positive integer"},
		{"bad advisory", "content_advisory", `{"state":"value","value":"maybe","authority":"automatic","provenance":{"kind":"provider"}}`, "value must be explicit or clean"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var fieldValue FieldValue
			decoder := json.NewDecoder(strings.NewReader(test.json))
			if err := decoder.Decode(&fieldValue); err != nil {
				t.Fatalf("decode test value: %v", err)
			}
			definition, _ := Field(test.field)
			if err := fieldValue.validate(definition); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validate() error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestFieldValueDirectConstructionKeepsPresenceConsistent(t *testing.T) {
	tests := []struct {
		name       string
		field      string
		fieldValue FieldValue
	}{
		{"absent", "title", FieldValue{State: StateAbsent, Authority: AuthorityAutomatic, Provenance: Provenance{Kind: ProvenanceProvider}}},
		{"explicit empty", "title", FieldValue{State: StateExplicitEmpty, Authority: AuthorityManual, Provenance: Provenance{Kind: ProvenanceManual}}},
		{"false value", "compilation", FieldValue{State: StateValue, Value: false, Authority: AuthorityAutomatic, Provenance: Provenance{Kind: ProvenanceProvider}}},
		{"empty string value", "title", FieldValue{State: StateValue, Value: "", Authority: AuthorityManual, Provenance: Provenance{Kind: ProvenanceManual}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			definition, ok := Field(test.field)
			if !ok {
				t.Fatalf("Field(%q) was not found", test.field)
			}
			if err := test.fieldValue.validate(definition); err != nil {
				t.Fatalf("validate() error = %v", err)
			}
		})
	}
}

func TestPartialDatesValidateCalendar(t *testing.T) {
	for _, value := range []string{"2024", "2024-02", "2024-02-29", "2000-02-29", "2026-10-17"} {
		if !ValidPartialDate(value) {
			t.Errorf("ValidPartialDate(%q) = false", value)
		}
	}
	for _, value := range []string{"", "24", "2024-2", "2023-02-29", "2024-13", "2024-00-01", "2024-04-31", "2024-01-01T00:00:00Z"} {
		if ValidPartialDate(value) {
			t.Errorf("ValidPartialDate(%q) = true", value)
		}
	}
}

func TestFieldRegistryIsStableAndProtectsCanonicalFields(t *testing.T) {
	fields := Fields()
	if len(fields) == 0 {
		t.Fatal("Fields() returned no definitions")
	}
	for index := range fields {
		if index > 0 && fields[index-1].Name >= fields[index].Name {
			t.Fatalf("registry is not in canonical order at %q then %q", fields[index-1].Name, fields[index].Name)
		}
	}
	for _, name := range []string{"title", "artist_credit"} {
		definition, ok := Field(name)
		if !ok || !definition.Canonical {
			t.Errorf("Field(%q) = %#v, %v; want canonical field", name, definition, ok)
		}
	}
	genre, ok := Field("genre")
	if !ok || genre.Type != TypeGenreList || !containsScope(genre.Scopes, ScopeArtist) {
		t.Fatalf("genre field = %#v, %v; want typed genre references including artist scope", genre, ok)
	}
	if _, err := DecodeEnvelope([]byte(`{"version":1,"scope":"artist","desired":{"comment":{"state":"value","value":"not registered for artists","authority":"manual","provenance":{"kind":"manual"}}}}`)); err == nil {
		t.Fatal("artist scope accepted a non-genre field")
	}
	fields[0].Scopes[0] = "corrupted"
	definition, _ := Field("title")
	if !containsScope(definition.Scopes, ScopeRelease) {
		t.Fatal("registry definitions were mutated through returned slice")
	}
}

func TestScalarDateAndSubtitleRegistryScopes(t *testing.T) {
	for _, test := range []struct {
		name   string
		typeOf ValueType
		scopes []Scope
	}{
		{name: "release_date", typeOf: TypeDate, scopes: []Scope{ScopeRelease}},
		{name: "recording_date", typeOf: TypeDate, scopes: []Scope{ScopeRecording, ScopeTrack, ScopePosition}},
		{name: "release_version", typeOf: TypeString, scopes: []Scope{ScopeRelease}},
		{name: "asin", typeOf: TypeString, scopes: []Scope{ScopeRelease}},
		{name: "script", typeOf: TypeString, scopes: []Scope{ScopeRelease}},
		{name: "subtitle", typeOf: TypeString, scopes: []Scope{ScopeRecording, ScopeTrack, ScopePosition}},
		{name: "key", typeOf: TypeString, scopes: []Scope{ScopeRecording, ScopePosition}},
	} {
		definition, ok := Field(test.name)
		if !ok || definition.Type != test.typeOf || !reflect.DeepEqual(definition.Scopes, test.scopes) {
			t.Errorf("Field(%q) = %#v, %t; want type %q and scopes %v", test.name, definition, ok, test.typeOf, test.scopes)
		}
	}
	for _, field := range []string{"recording_date", "subtitle", "key"} {
		for _, scope := range []Scope{ScopeRecording, ScopeTrack, ScopePosition} {
			if field == "key" && scope == ScopeTrack {
				continue
			}
			data := `{"version":1,"scope":"` + string(scope) + `","desired":{"` + field + `":{"state":"absent","authority":"automatic","provenance":{"kind":"provider"}}}}`
			if _, err := DecodeEnvelope([]byte(data)); err != nil {
				t.Errorf("DecodeEnvelope() rejected %q in %q scope: %v", field, scope, err)
			}
		}
		if _, err := DecodeEnvelope([]byte(`{"version":1,"scope":"release","desired":{"` + field + `":{"state":"absent","authority":"automatic","provenance":{"kind":"provider"}}}}`)); err == nil {
			t.Errorf("release scope accepted %q", field)
		}
	}
}

func TestDecodeEnvelopeRejectsUntrustedMetadataClaimsAndTrailingDocuments(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{"unknown authority", `{"version":1,"scope":"release","desired":{"title":{"state":"value","value":"x","authority":"provider","provenance":{"kind":"provider"}}}}`},
		{"unknown provenance", `{"version":1,"scope":"release","desired":{"title":{"state":"value","value":"x","authority":"manual","provenance":{"kind":"unknown"}}}}`},
		{"unknown state", `{"version":1,"scope":"release","desired":{"title":{"state":"unset","authority":"automatic","provenance":{"kind":"provider"}}}}`},
		{"trailing document", `{"version":1,"scope":"release","desired":{}} {}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DecodeEnvelope([]byte(test.data)); err == nil {
				t.Fatal("DecodeEnvelope() unexpectedly accepted invalid document")
			}
		})
	}
}

func TestManualAuthorityPreservesProviderValueProvenance(t *testing.T) {
	envelope, err := DecodeEnvelope([]byte(`{"version":1,"scope":"release","desired":{"genre":{"state":"value","value":[{"id":"11111111-1111-4111-8111-111111111111","source_name":"Jazz","name":"Jazz"}],"authority":"manual","provenance":{"kind":"provider","reference":"accepted-field"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	field := envelope.Desired["genre"]
	if field.Authority != AuthorityManual || field.Provenance.Kind != ProvenanceProvider || field.Provenance.Reference != "accepted-field" {
		t.Fatalf("authority/provenance = %#v", field)
	}
}
