package service

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

// Hash the projections consumed by PreviewTrial, not the cache, graph
// revisions, publication generation or delivery that produced them.
func editionScoreDigest(current string, threshold float64, sources []matching.TrialSource, cards []matching.TrialRelease) (string, error) {
	hash := sha256.New()
	encode := json.NewEncoder(hash).Encode
	if err := encode([]any{current, threshold}); err != nil {
		return "", err
	}
	multi := false
	for _, card := range cards {
		for _, position := range card.Positions {
			if position.Medium != card.Positions[0].Medium {
				multi = true
			}
		}
	}
	sources = slices.Clone(sources)
	slices.SortFunc(sources, func(a, b matching.TrialSource) int { return cmp.Compare(a.ID, b.ID) })
	sourceIDs := make(map[string]bool, len(sources))
	for i, source := range sources {
		sourceIDs[source.ID] = true
		// Encode each edge exactly once, without retaining an adjacency matrix.
		for j := range i {
			if slices.ContainsFunc(source.Folders, func(folder string) bool {
				return slices.Contains(sources[j].Folders, folder)
			}) {
				if err := encode([2]int{j, i}); err != nil {
					return "", err
				}
			}
		}
		file := source.File
		tags := file.Tags
		title := tags["TITLE"]
		if !slices.ContainsFunc(title, textnorm.HasNonWhitespaceRune) && file.Filename != "" {
			base := filepath.Base(file.Filename)
			title = []string{strings.TrimSuffix(base, filepath.Ext(base))}
		}
		track, _ := matching.PositionAndTotal(tags["TRACKNUMBER"], nil)
		disc, _ := matching.PositionAndTotal(tags["DISCNUMBER"], nil)
		_, tracks := matching.PositionAndTotal(tags["TRACKNUMBER"], tags["TRACKTOTAL"])
		_, discs := matching.PositionAndTotal(tags["DISCNUMBER"], tags["DISCTOTAL"])
		var freeDisc *int
		if multi {
			freeDisc = matching.UnambiguousDisc(tags["DISCNUMBER"])
		}
		if err := encode([]any{source.ID, file.Duration, title, tags["ALBUM"],
			textnorm.ArtistValues(tags["ARTIST"], tags["ALBUMARTIST"]), textnorm.ArtistValues(tags["ALBUMARTIST"], tags["ARTIST"]),
			matching.ReleaseYear(tags["DATE"]), track, disc, tracks, discs, freeDisc}); err != nil {
			return "", err
		}
	}
	cards = slices.Clone(cards)
	slices.SortFunc(cards, func(a, b matching.TrialRelease) int { return cmp.Compare(a.ID, b.ID) })
	for _, card := range cards {
		album := card.Album
		display, canonical := matching.ArtistCandidates(album.Credits)
		if err := encode([]any{card.ID, domain.ReleaseTitle(album.Title, album.Disambiguation), display, canonical, album.Year, album.DiscTotal}); err != nil {
			return "", err
		}
		positions := slices.Clone(card.Positions)
		slices.SortFunc(positions, func(a, b matching.TrialPosition) int {
			return cmp.Or(cmp.Compare(a.Medium, b.Medium), cmp.Compare(a.Ordinal, b.Ordinal))
		})
		for _, position := range positions {
			track := position.Track
			var acoustic map[string]float64
			for id, value := range position.AcousticByFile {
				if sourceIDs[id] {
					if acoustic == nil {
						acoustic = make(map[string]float64)
					}
					acoustic[id] = value
				}
			}
			display, canonical := matching.ArtistCandidates(track.Credits)
			if err := encode([]any{position.Medium, position.Ordinal, track.Title, display, canonical,
				track.EffectiveDuration(), track.Number, track.Disc, acoustic}); err != nil {
				return "", err
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
