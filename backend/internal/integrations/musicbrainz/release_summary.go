package musicbrainz

import (
	"context"
	"encoding/json"
	"strings"
)

// ReleaseSummary resolves a single edition on the configured API endpoint.
// Only explicit selection requests the recordings and relationships.
func (p *Provider) ReleaseSummary(ctx context.Context, id string) (output SearchResult, failure error) {
	if !validMBID(id) {
		return SearchResult{}, ErrInvalidResponse
	}
	ctx, cancel, collector := p.callContext(ctx, requestReleaseLookup)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	collector.directLookup = true
	if err := p.lookup(ctx, collector, "release", id, "artist-credits labels release-groups media"); err != nil {
		return SearchResult{}, err
	}
	var release struct {
		ID    string          `json:"id"`
		Title string          `json:"title"`
		Error json.RawMessage `json:"error"`
	}
	if err := decodeCapturedResponse(collector, &release); err != nil {
		return SearchResult{}, err
	}
	if release.Error != nil || !ValidReleaseTagIDs(collector.last()) ||
		!strings.EqualFold(release.ID, id) || !validSearchLabel(release.Title) {
		return SearchResult{}, ErrInvalidResponse
	}
	raw := cloneRaw(collector.last())
	page, err := json.Marshal(struct {
		Count    int               `json:"count"`
		Offset   int               `json:"offset"`
		Releases []json.RawMessage `json:"releases"`
	}{Count: 1, Releases: []json.RawMessage{raw}})
	if err != nil {
		return SearchResult{}, err
	}
	return pickerResult(ctx, "release_search", SearchResult{
		Count: 1, Raw: page,
		Items: []Entity{{ID: release.ID, Title: release.Title, Raw: raw}},
	})
}
