package musicbrainz

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	mb "go.uploadedlobster.com/musicbrainzws2"
)

// UserAgent is the application contact string shared by metadata providers.
const UserAgent = providerUserAgent

// URLRelation is an outgoing URL relationship on an exact MusicBrainz entity.
type URLRelation struct {
	Type  string
	URL   string
	Ended bool
}

// ArtistURLRelation is one URL relationship attached to a MusicBrainz artist.
type ArtistURLRelation = URLRelation

// LookupArtistURLRelations returns the URL relationships for exactly id. It
// uses the provider's configured endpoint and governed transport, so the
// request shares the same public rate limit and self-hosted throttling as every
// other provider operation.
func (p *Provider) LookupArtistURLRelations(ctx context.Context, id string) ([]ArtistURLRelation, error) {
	result, err := p.LookupArtist(ctx, id)
	if err != nil {
		return nil, err
	}
	return LookupURLRelations(result.Raw)
}

// LookupReleaseURLRelations returns relationships on the exact edition,
// without expanding relationships on its release group.
func (p *Provider) LookupReleaseURLRelations(ctx context.Context, id string) ([]URLRelation, error) {
	result, err := p.LookupRelease(ctx, id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(result.Entity.Title) == "" {
		return nil, errors.New("invalid musicbrainz release lookup response")
	}
	return LookupURLRelations(result.Raw)
}

// LookupURLRelations projects the top-level URL relationships from a lookup.
func LookupURLRelations(raw json.RawMessage) ([]URLRelation, error) {
	var response struct {
		Relations mb.RelationList `json:"relations"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, errors.New("invalid musicbrainz lookup relations")
	}
	return projectURLRelations(response.Relations), nil
}

func projectURLRelations(input mb.RelationList) []URLRelation {
	relations := make([]URLRelation, 0, len(input))
	for _, relation := range input {
		if relation.URL == nil {
			continue
		}
		resource := strings.TrimSpace(relation.URL.Resource)
		if resource == "" {
			continue
		}
		relations = append(relations, URLRelation{Type: strings.TrimSpace(relation.Type), URL: resource, Ended: relation.HasEnded})
	}
	return relations
}
