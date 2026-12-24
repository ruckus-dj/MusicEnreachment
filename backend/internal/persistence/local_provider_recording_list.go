package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// Hydrate each provider's rows in one batch while retaining SQL page order.
func (r *LocalProviderRepository) readListedRecordings(ctx context.Context, items []LocalProviderItem, page map[string][]catalogdb.RecordingRow) error {
	byID := make(map[uuid.UUID]*LocalProviderItem, len(items))
	for i := range items {
		byID[items[i].ID] = &items[i]
	}
	for code, rows := range page {
		reader, ok := r.readers[code]
		if !ok {
			return fmt.Errorf("no recording reader registered for provider %q", code)
		}
		records, err := reader.LoadRecordings(ctx, rows, domain.SelectIn)
		if err != nil {
			return err
		}
		if len(records) != len(rows) {
			return fmt.Errorf("incomplete recording page for %s", code)
		}
		for _, rec := range records {
			dest := byID[rec.ID()]
			if dest == nil || dest.ProviderCode != code || dest.ProviderID != rec.Key().ProviderID || dest.ProviderKey != rec.Key().Key {
				return fmt.Errorf("unexpected recording identity for %s", code)
			}
			item, err := recordingItem(rec, code, code == r.editable.Code())
			if err != nil {
				return err
			}
			*dest = item
			delete(byID, rec.ID())
		}
	}
	return nil
}

func recordingItem(rec domain.Recording, code string, editable bool) (LocalProviderItem, error) {
	credits, err := rec.ArtistCredits()
	if err != nil {
		return LocalProviderItem{}, err
	}
	metadata := rec.Metadata()
	item := LocalProviderItem{
		Kind: "recording", ID: rec.ID(), Title: rec.Title(),
		ProviderCode: code, ProviderID: rec.Key().ProviderID, ProviderKey: rec.Key().Key,
		DurationMS: metadata.DurationMS, Tags: metadata.Tags, Genres: metadata.Genres,
		Tracks: []LocalProviderTrack{},
	}
	if item.Tags == nil {
		item.Tags = []string{}
	}
	if len(item.Genres) == 0 {
		item.Genres = json.RawMessage("[]")
	}
	item.ArtistCredit, item.Credits = catalogCredits(credits, editable)
	return item, nil
}

func catalogCredits(credits []domain.ArtistCredit, editable bool) (string, []catalogdb.Credit) {
	var caption strings.Builder
	items := []catalogdb.Credit{}
	for _, credit := range credits {
		caption.WriteString(credit.DisplayName())
		caption.WriteString(credit.JoinPhrase)
		if editable {
			c := catalogdb.Credit{Name: credit.Name, JoinPhrase: credit.JoinPhrase}
			if a := credit.Artist; a != nil {
				c.ArtistID, c.ProviderID, c.ProviderCode, c.ArtistName = a.ID(), a.Key().ProviderID, a.ProviderCode(), a.Name()
			}
			items = append(items, c)
		}
	}
	return caption.String(), items
}
