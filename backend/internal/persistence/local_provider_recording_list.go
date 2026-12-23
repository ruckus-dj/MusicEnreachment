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

// Keep the SQL page order and the generic catalog projection for catalogs
// without a recording reader. Each registered reader sees only its own rows.
func (r *LocalProviderRepository) readListedRecordings(ctx context.Context, items []LocalProviderItem, page map[string][]catalogdb.RecordingRow) error {
	byID := make(map[uuid.UUID]*LocalProviderItem, len(items))
	for i := range items {
		byID[items[i].ID] = &items[i]
	}
	for code, rows := range page {
		reader := r.readers[code]
		records, err := reader.LoadRecordings(ctx, rows, domain.SelectIn)
		if err != nil {
			return err
		}
		if len(records) != len(rows) {
			return fmt.Errorf("incomplete recording page for %s", code)
		}
		for _, rec := range records {
			dest := byID[rec.ID()]
			if dest == nil || dest.ProviderID != rec.Key().ProviderID || dest.ProviderKey != rec.Key().Key {
				return fmt.Errorf("unexpected recording identity for %s", code)
			}
			item, err := recordingItem(rec, code, code == r.editable.Code())
			if err != nil {
				return err
			}
			*dest = item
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
		Credits: []LocalProviderCredit{}, Tracks: []LocalProviderTrack{},
	}
	if item.Tags == nil {
		item.Tags = []string{}
	}
	if len(item.Genres) == 0 {
		item.Genres = json.RawMessage("[]")
	}
	var caption strings.Builder
	for _, credit := range credits {
		caption.WriteString(credit.DisplayName())
		caption.WriteString(credit.JoinPhrase)
		if editable {
			c := LocalProviderCredit{Name: credit.Name, JoinPhrase: credit.JoinPhrase}
			if a := credit.Artist; a != nil {
				c.ArtistID, c.ProviderID, c.ProviderCode, c.ArtistName = a.ID(), a.Key().ProviderID, a.ProviderCode(), a.Name()
			}
			item.Credits = append(item.Credits, c)
		}
	}
	item.ArtistCredit = caption.String()
	return item, nil
}
