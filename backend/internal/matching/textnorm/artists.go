package textnorm

func IsVariousArtists(value string) bool {
	return value != "" && CanonicalText(value) == "various artists"
}

// ArtistValues selects one whole field without changing the observed tags.
// Keep order and duplicates until the comparison or query handles them.
func ArtistValues(primary, fallback []string) []string {
	var values []string
	for _, field := range [][]string{primary, fallback} {
		for _, value := range field {
			if HasNonWhitespaceRune(value) && !IsVariousArtists(value) {
				values = append(values, value)
			}
		}
		if len(values) != 0 {
			break
		}
	}
	return values
}
