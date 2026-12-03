package applemusic

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	xhtml "golang.org/x/net/html"
)

const maxStructuredDepth = 256

type artworkDictionary struct {
	URL    string
	Width  int
	Height int
}

type htmlMeta struct {
	key     string
	content string
}

type htmlScript struct {
	attrs   map[string]string
	content []byte
}

type htmlDocument struct {
	metas     []htmlMeta
	canonical []string
	scripts   []htmlScript
}

// parseHTMLDocument uses the HTML5 tokenizer so only real metadata tags are
// considered. Commented-out tags, tags inside script text and other lookalikes
// are never treated as page metadata.
func parseHTMLDocument(document []byte) htmlDocument {
	var parsed htmlDocument
	tokenizer := xhtml.NewTokenizer(bytes.NewReader(document))
	var script *htmlScript
	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			if script != nil {
				parsed.scripts = append(parsed.scripts, *script)
			}
			return parsed
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			token := tokenizer.Token()
			attrs := tokenAttributes(token)
			switch token.Data {
			case "meta":
				key := attrs["property"]
				if key == "" {
					key = attrs["name"]
				}
				if key != "" && attrs["content"] != "" {
					parsed.metas = append(parsed.metas, htmlMeta{
						key:     strings.ToLower(strings.TrimSpace(key)),
						content: strings.TrimSpace(attrs["content"]),
					})
				}
			case "script":
				if script == nil {
					script = &htmlScript{attrs: attrs}
				}
			case "link":
				if hasHTMLRelation(attrs["rel"], "canonical") && attrs["href"] != "" {
					parsed.canonical = append(parsed.canonical, strings.TrimSpace(attrs["href"]))
				}
			}
		case xhtml.TextToken:
			if script != nil {
				script.content = append(script.content, tokenizer.Text()...)
			}
		case xhtml.EndTagToken:
			if script != nil && tokenizer.Token().Data == "script" {
				parsed.scripts = append(parsed.scripts, *script)
				script = nil
			}
		}
	}
}

func tokenAttributes(token xhtml.Token) map[string]string {
	attrs := make(map[string]string, len(token.Attr))
	for _, attribute := range token.Attr {
		key := strings.ToLower(attribute.Key)
		if _, exists := attrs[key]; !exists {
			attrs[key] = attribute.Val
		}
	}
	return attrs
}

// findTargetArtwork finds the structured artwork dictionary that belongs to the
// requested album or artist. Matching the content descriptor prevents using a
// recommendation, track or related-artist artwork from the same page.
func findTargetArtwork(document htmlDocument, kind, id string) (artworkDictionary, bool) {
	for _, script := range document.scripts {
		if !strings.EqualFold(script.attrs["type"], "application/json") ||
			script.attrs["id"] != "serialized-server-data" {
			continue
		}
		root, ok := decodeJSON(script.content)
		if !ok {
			continue
		}
		if artwork, ok := searchTargetArtwork(root, kind, id); ok {
			return artwork, true
		}
	}
	return artworkDictionary{}, false
}

func searchTargetArtwork(root any, kind, id string) (artworkDictionary, bool) {
	type node struct {
		value any
		depth int
	}
	stack := []node{{value: root}}
	for len(stack) != 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if current.depth > maxStructuredDepth {
			continue
		}
		switch value := current.value.(type) {
		case map[string]any:
			descriptor, hasDescriptor := value["contentDescriptor"].(map[string]any)
			if hasDescriptor && descriptorMatches(descriptor, kind, id) {
				for _, key := range []string{"artwork", "containerArtwork"} {
					if artwork, ok := artworkDictionaryFrom(value[key]); ok {
						return artwork, true
					}
				}
			}
			for _, child := range value {
				stack = append(stack, node{value: child, depth: current.depth + 1})
			}
		case []any:
			for _, child := range value {
				stack = append(stack, node{value: child, depth: current.depth + 1})
			}
		}
	}
	return artworkDictionary{}, false
}

func descriptorMatches(descriptor map[string]any, kind, id string) bool {
	descriptorKind, _ := descriptor["kind"].(string)
	if descriptorKind != kind {
		return false
	}
	identifiers, _ := descriptor["identifiers"].(map[string]any)
	return scalarString(identifiers["storeAdamID"]) == id
}

func artworkDictionaryFrom(value any) (artworkDictionary, bool) {
	artwork, ok := value.(map[string]any)
	if !ok {
		return artworkDictionary{}, false
	}
	dictionary, ok := artwork["dictionary"].(map[string]any)
	if !ok {
		// A few page payloads carry the fields directly on the artwork object.
		dictionary = artwork
	}
	url, _ := dictionary["url"].(string)
	if strings.TrimSpace(url) == "" {
		return artworkDictionary{}, false
	}
	width, _ := scalarInt(dictionary["width"])
	height, _ := scalarInt(dictionary["height"])
	return artworkDictionary{URL: url, Width: width, Height: height}, true
}

func decodeJSON(raw []byte) (any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return value, true
}

func scalarString(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case json.Number:
		return value.String()
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(value), 'f', -1, 32)
	case int:
		return strconv.Itoa(value)
	case int64:
		return strconv.FormatInt(value, 10)
	case uint64:
		return strconv.FormatUint(value, 10)
	default:
		return ""
	}
}

func scalarInt(value any) (int, bool) {
	switch value := value.(type) {
	case json.Number:
		number, err := strconv.Atoi(value.String())
		return number, err == nil
	case float64:
		number := int(value)
		return number, float64(number) == value
	case float32:
		number := int(value)
		return number, float32(number) == value
	case int:
		return value, true
	case int64:
		return int(value), int64(int(value)) == value
	case uint64:
		return int(value), uint64(int(value)) == value
	default:
		return 0, false
	}
}

func hasHTMLRelation(value, relation string) bool {
	for _, item := range strings.Fields(strings.ToLower(value)) {
		if item == relation {
			return true
		}
	}
	return false
}

// pageMetadataMatchesIdentity reports whether the page's canonical link or
// og:url identifies the exact requested page. Fallback metadata images are only
// trusted for the page they describe.
func pageMetadataMatchesIdentity(document htmlDocument, page Page) bool {
	for _, raw := range document.canonical {
		if pageIdentityMatches(raw, page) {
			return true
		}
	}
	for _, raw := range metaValues(document, "og:url") {
		if pageIdentityMatches(raw, page) {
			return true
		}
	}
	return false
}

func pageIdentityMatches(raw string, page Page) bool {
	candidate, ok := ParsePageURL(raw)
	return ok && candidate.Kind == page.Kind && candidate.Storefront == page.Storefront && candidate.ID == page.ID
}

// fallbackArtworkURLs returns page-level image URLs in preference order. These
// are used only when the target structured artwork template is unavailable and
// the page metadata identity has already been verified.
func fallbackArtworkURLs(document htmlDocument, page Page) []string {
	ordered := make([]string, 0, 3)
	for _, script := range document.scripts {
		if !strings.EqualFold(script.attrs["type"], "application/ld+json") {
			continue
		}
		var schema struct {
			URL   string          `json:"url"`
			Image json.RawMessage `json:"image"`
		}
		if json.Unmarshal(script.content, &schema) != nil || !pageIdentityMatches(schema.URL, page) {
			continue
		}
		ordered = append(ordered, rawJSONStrings(schema.Image)...)
	}
	ordered = append(ordered, metaValues(document, "og:image:secure_url")...)
	ordered = append(ordered, metaValues(document, "og:image")...)
	ordered = append(ordered, metaValues(document, "twitter:image")...)
	return ordered
}

func metaValues(document htmlDocument, wanted string) []string {
	var values []string
	for _, meta := range document.metas {
		if meta.key == wanted && meta.content != "" {
			values = append(values, meta.content)
		}
	}
	return values
}

func rawJSONStrings(raw json.RawMessage) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var single string
	if json.Unmarshal(raw, &single) == nil {
		if strings.TrimSpace(single) != "" {
			return []string{single}
		}
		return nil
	}
	var multiple []string
	if json.Unmarshal(raw, &multiple) != nil {
		return nil
	}
	values := make([]string, 0, len(multiple))
	for _, value := range multiple {
		if strings.TrimSpace(value) != "" {
			values = append(values, value)
		}
	}
	return values
}
