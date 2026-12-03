package musicbrainz

import (
	"context"
	"errors"
	"strings"

	"go.uploadedlobster.com/mbtypes"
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
	if !validMBID(id) {
		return nil, errors.New("invalid musicbrainz artist id")
	}
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	artist, err := p.client.LookupArtist(ctx, mbtypes.MBID(id), mb.IncludesFilter{Includes: []string{"url-rels"}})
	if err != nil {
		return nil, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return nil, err
	}
	if !strings.EqualFold(string(artist.ID), id) || strings.TrimSpace(artist.Name) == "" {
		return nil, errors.New("invalid musicbrainz artist lookup response")
	}
	return projectURLRelations(artist.Relations), nil
}

// LookupReleaseURLRelations returns relationships on the exact edition,
// without expanding relationships on its release group.
func (p *Provider) LookupReleaseURLRelations(ctx context.Context, id string) ([]URLRelation, error) {
	if !validMBID(id) {
		return nil, errors.New("invalid musicbrainz release id")
	}
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	release, err := p.client.LookupRelease(ctx, mbtypes.MBID(id), mb.IncludesFilter{Includes: []string{"url-rels"}})
	if err != nil {
		return nil, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return nil, err
	}
	if !strings.EqualFold(string(release.ID), id) || strings.TrimSpace(release.Title) == "" {
		return nil, errors.New("invalid musicbrainz release lookup response")
	}
	return projectURLRelations(release.Relations), nil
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
