package publication

// RenderPathFromTokens renders a publication's sanitized path components using
// the supplied metadata and the container extension, without touching disk.
func RenderPathFromTokens(template, extension string, tokens map[string]string) ([]string, error) {
	parsed, err := ParseTemplate(template)
	if err != nil {
		return nil, err
	}
	return parsed.Render(func(token string) TokenValue {
		if token == "EXT" {
			return TokenValue{Value: extension, Present: extension != ""}
		}
		value := tokens[token]
		return TokenValue{Value: value, Present: value != ""}
	})
}
