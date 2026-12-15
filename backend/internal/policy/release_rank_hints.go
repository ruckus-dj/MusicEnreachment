package policy

// ReleaseRankHints returns the complete effective values for exact date and
// catalog comparisons alongside the ranker's text score.
func ReleaseRankHints(tags map[string][]string) (dates, catalogNumbers []string) {
	dates, _ = fallbackTagValues(tags, "DATE")
	catalogNumbers, _ = fallbackTagValues(tags, "CATALOGNUMBER", "CATALOG NUMBER", "CATALOG_NUMBER")
	return dates, catalogNumbers
}
