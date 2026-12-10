package publication

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTemplateFallbackAndQuotedPipe(t *testing.T) {
	template, err := ParseTemplate(`{ALBUM_TYPE | "Type | edition"}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := template.Render(func(token string) TokenValue {
		return TokenValue{Value: "", Present: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Type - edition"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Render() = %#v, want %#v", got, want)
	}
}

func TestTemplateQuotedLiteralMayContainClosers(t *testing.T) {
	template, err := ParseTemplate(`{ALBUM_TYPE | "Edition }"}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := template.Render(func(token string) TokenValue {
		return TokenValue{Value: "", Present: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Edition }"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Render() = %#v, want %#v", got, want)
	}

	// Escaped quotes and a brace inside the literal must not end the expression
	// or split the alternatives.
	template, err = ParseTemplate(`{ALBUM_PRIMARY_ARTIST_MBID_PART | "Deluxe \"Edition\" } | x" | ALBUM_PRIMARY_ARTIST_ID}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err = template.Render(func(token string) TokenValue {
		return TokenValue{Value: "", Present: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{`Deluxe - Edition - } - x`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Render() = %#v, want %#v", got, want)
	}
}

func TestTemplateQuotedLiteralEscapedBackslashes(t *testing.T) {
	// An escaped backslash must not escape the closing quote or the closing
	// brace. Inspect the literal before rendering normalizes it.
	template, err := ParseTemplate(`{ALBUM_TYPE | "Edition } \\"}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(template.components) != 1 || len(template.components[0]) != 1 {
		t.Fatalf("components = %#v", template.components)
	}
	choices := template.components[0][0].choices
	if len(choices) != 2 || choices[0].token != "ALBUM_TYPE" || choices[1].text != `Edition } \` {
		t.Fatalf("choices = %#v", choices)
	}
}

func TestTemplateRejectsUnclosedQuotedExpression(t *testing.T) {
	for _, source := range []string{
		`{ALBUM_TYPE | "unterminated}`,
		`{ALBUM_TYPE | "unterminated`,
		`{ALBUM_TYPE | "unterminated\`,
		`{ALBUM_TYPE | "escaped \"}`,
		`{ALBUM_TYPE | "Edition }"`,
	} {
		if _, err := ParseTemplate(source); !errors.Is(err, ErrInvalidTemplate) {
			t.Errorf("ParseTemplate(%q) error = %v", source, err)
		}
	}
}

func TestTemplateUnknownAndResolverErrorsDoNotFallback(t *testing.T) {
	if _, err := ParseTemplate(`{NOT_APPROVED | "fallback"}`); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatalf("ParseTemplate error = %v", err)
	}
	template, err := ParseTemplate(`{ALBUM_PRIMARY_ARTIST | "fallback"}`)
	if err != nil {
		t.Fatal(err)
	}
	primaryErr := errors.New("primary artist is ambiguous")
	_, err = template.Render(func(string) TokenValue { return TokenValue{Err: primaryErr} })
	if !errors.Is(err, primaryErr) {
		t.Fatalf("Render error = %v, want primary error", err)
	}
}

func TestTemplateNumericFormattingAndValidation(t *testing.T) {
	template, err := ParseTemplate(`{DISC_NUMBER:02}-{TRACK_NUMBER:02}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := template.Render(func(token string) TokenValue {
		value := map[string]string{"DISC_NUMBER": "2", "TRACK_NUMBER": "12"}[token]
		return TokenValue{Value: value, Present: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"02-12"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Render() = %#v, want %#v", got, want)
	}
	if _, err := ParseTemplate(`{TRACK_NAME:02}`); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatalf("unsupported format error = %v", err)
	}
	_, err = template.Render(func(string) TokenValue { return TokenValue{Value: "x", Present: true} })
	if !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("invalid numeric error = %v", err)
	}
}

func TestTemplateRejectsMalformedPaths(t *testing.T) {
	for _, source := range []string{"", "/absolute", `a\\b`, "a/", "//x", "{TRACK_NAME", "TRACK_NAME}", `{"unterminated}`, "{TRACK_NAME | }"} {
		if _, err := ParseTemplate(source); !errors.Is(err, ErrInvalidTemplate) {
			t.Errorf("ParseTemplate(%q) error = %v", source, err)
		}
	}
}

func TestTemplateSanitizesWithoutCreatingDirectories(t *testing.T) {
	template, err := ParseTemplate(`Artist/{ALBUM_NAME}/{TRACK_NAME}.{EXT}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := template.Render(func(token string) TokenValue {
		values := map[string]string{
			"ALBUM_NAME": "Хипхопера: Орфей & Эвридика",
			"TRACK_NAME": "Чёрное/белое",
			"EXT":        "m4a",
		}
		return TokenValue{Value: values[token], Present: true}
	})
	want := []string{"Artist", "Хипхопера - Орфей & Эвридика", "Чёрное - белое.m4a"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Render() = %#v, %v; want %#v", got, err, want)
	}
	for _, tt := range []struct{ input, want string }{
		{`../escape`, ".. - escape"},
		{`a\\b`, "a - b"},
		{"A\x00B", "A - B"},
		{"LPT².m4a", "_LPT².m4a"},
		{"con .m4a", "_con .m4a"},
		{"Normal. ", "Normal"},
	} {
		if got := sanitizePublicationComponent(tt.input); got != tt.want {
			t.Errorf("sanitizePublicationComponent(%q) = %q; want %q", tt.input, got, tt.want)
		}
	}
	for _, input := range []string{"", ".", "..", "\x00", `<>:/\?*`} {
		got := sanitizePublicationComponent(input)
		if !strings.HasPrefix(got, "Untitled-") || got != sanitizePublicationComponent(input) {
			t.Errorf("unsafe-only component %q produced %q", input, got)
		}
	}
}

func TestTemplateUnicodeAndStableOutput(t *testing.T) {
	template, err := ParseTemplate(`{TRACK_NAME} - {EXT}`)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(token string) TokenValue {
		return TokenValue{Value: map[string]string{"TRACK_NAME": "東京 – Café", "EXT": "m4a"}[token], Present: true}
	}
	one, err := template.Render(resolve)
	if err != nil {
		t.Fatal(err)
	}
	two, err := template.Render(resolve)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(one, two) || !reflect.DeepEqual(one, []string{"東京 – Café - m4a"}) {
		t.Fatalf("unstable/unexpected output: %#v, %#v", one, two)
	}
}

func TestDefaultTemplateExact(t *testing.T) {
	want := `{ALBUM_ARTIST} [{ALBUM_ARTIST_MBID_PART | ALBUM_ARTIST_ID}]/{ALBUM_TYPE | "Unclassified"}/{ALBUM_YEAR | "Unknown year"} - {ALBUM_NAME} [{ALBUM_MBID_PART | ALBUM_ID}]/{DISC_NUMBER:02}-{TRACK_NUMBER:02} - {TRACK_NAME}.{EXT}`
	if DefaultTemplate != want {
		t.Fatalf("DefaultTemplate = %q, want %q", DefaultTemplate, want)
	}
	if _, err := ParseTemplate(DefaultTemplate); err != nil {
		t.Fatal(err)
	}
}

func TestRenderLongArtistCreditSafelyAndStably(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("Бьорк / 宇多田 & ", 20)
	render := func(credit string) string {
		t.Helper()
		components, err := RenderPathFromTokens("{ALBUM_ARTIST} [{ALBUM_ARTIST_ID}]", "", map[string]string{
			"ALBUM_ARTIST": credit, "ALBUM_ARTIST_ID": "11111111-2222-3333-4444-555555555555",
		})
		if err != nil {
			t.Fatal(err)
		}
		return components[0]
	}
	got := render(long)
	if len(got) > 160 || !utf8.ValidString(got) || !strings.HasPrefix(got, "Бьорк") || strings.Contains(got, "/") {
		t.Fatalf("unsafe or unexpectedly shortened path component %q (%d bytes)", got, len(got))
	}
	if render(long) != got || render(long+"different tail") == got {
		t.Fatalf("shortened path must be deterministic and distinguish different credit tails: %q", got)
	}
}
