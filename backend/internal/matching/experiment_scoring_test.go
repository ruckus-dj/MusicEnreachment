package matching

import (
	"fmt"
	"math"
	"math/big"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

// The experiment runs only in matching tests until there is an approved consumer.
// Tags are the file's own values under canonical keys, before grouping or fallback.
type experimentFile struct {
	Tags     map[string][]string
	Filename string
	Duration *float64 // seconds
}

type experimentTrack struct {
	Title                                 string
	Credits                               []domain.ArtistCredit
	Duration, RecordingDuration, AcoustID *float64
	Number, Disc                          *int
}

type experimentScore struct {
	Value  float64
	Weight int // zero means no comparable data
}

type weightedMean struct {
	sum    float64
	weight int
}

func (m *weightedMean) add(value float64, weight int) {
	m.sum += value * float64(weight)
	m.weight += weight
}

func (m *weightedMean) factor(f MatchingFactor, weight int) {
	if f.State == MatchingFactorAvailable {
		m.add(f.Value, weight)
	}
}

func (m weightedMean) score() experimentScore {
	if m.weight == 0 {
		return experimentScore{}
	}
	return experimentScore{Value: max(0, m.sum/float64(m.weight)), Weight: m.weight}
}

func artistFactor(component MatchingComponent, source []string, credits []domain.ArtistCredit) (MatchingFactor, error) {
	var signature strings.Builder
	var names []string
	for _, credit := range credits {
		name := credit.DisplayName()
		if !textnorm.HasNonWhitespaceRune(name) {
			continue
		}
		signature.WriteString(name)
		signature.WriteString(credit.JoinPhrase)
		if textnorm.HasNonWhitespaceRune(credit.EmbeddedName) {
			name = credit.EmbeddedName
		}
		if credit.Artist != nil && textnorm.HasNonWhitespaceRune(credit.Artist.Name()) {
			name = credit.Artist.Name()
		}
		names = append(names, name)
	}
	original, canonical := signature.String(), strings.Join(names, "; ")
	if component == MatchingReleaseArtist && (textnorm.CanonicalText(original) == "various artists" || textnorm.CanonicalText(canonical) == "various artists") {
		values, err := ComparisonValues(source)
		if err != nil {
			return MatchingFactor{}, err
		}
		if textnorm.CanonicalText(strings.Join(values, "; ")) != "various artists" {
			return MatchingFactor{State: MatchingFactorMissing}, nil
		}
	}
	var best MatchingFactor
	for _, candidate := range []string{original, canonical} {
		f, err := TextFactor(component, MatchingTextPair{Source: source, Candidate: []string{candidate}})
		if err != nil {
			return MatchingFactor{}, err
		}
		if f.State == MatchingFactorAvailable && (best.State != MatchingFactorAvailable || f.Value > best.Value) {
			best = f
		}
	}
	return best, nil
}

// scoreTrack computes just the requested cell. Readiness is checked before scoring.
func scoreTrack(file experimentFile, track experimentTrack) (experimentScore, error) {
	tags := file.Tags
	titles := tags["TITLE"]
	if !slices.ContainsFunc(titles, textnorm.HasNonWhitespaceRune) && file.Filename != "" {
		base := filepath.Base(file.Filename)
		titles = []string{strings.TrimSuffix(base, filepath.Ext(base))}
	}
	title, err := TextFactor(MatchingRecordingTitle, MatchingTextPair{Source: titles, Candidate: []string{track.Title}})
	if err != nil {
		return experimentScore{}, err
	}
	artist, err := artistFactor(MatchingRecordingArtist, tags["ARTIST"], track.Credits)
	if err != nil {
		return experimentScore{}, err
	}
	acoustic, err := matchingProviderFactor(MatchingAcoustID, track.AcoustID, 1, "AcoustID")
	if err != nil {
		return experimentScore{}, err
	}
	duration := track.Duration
	if duration == nil {
		duration = track.RecordingDuration
	}
	number, _ := PositionAndTotal(tags["TRACKNUMBER"], nil)
	disc, _ := PositionAndTotal(tags["DISCNUMBER"], nil)
	var mean weightedMean
	mean.factor(title, 4)
	mean.factor(artist, 4)
	mean.factor(acoustic, 4)
	mean.factor(matchingDurationFactor(MatchingRecordingDuration, file.Duration, duration), 2)
	mean.factor(matchingPositionFactor(MatchingTrackNumber, number, track.Number, "track"), 2)
	mean.factor(matchingPositionFactor(MatchingDiscNumber, disc, track.Disc, "disc"), 1)
	return mean.score(), nil
}

type albumFile struct {
	File       experimentFile
	Position   *int // release-wide position; nil for unmatched files
	TrackTotal *int // candidate medium size, only when the medium is known
}

type experimentAlbum struct {
	Title           string
	Credits         []domain.ArtistCredit
	Year, DiscTotal *int
	Mean, Coverage  *float64 // supplied by the caller, no layout selection here
}

func releaseYear(dates []string) *int {
	for _, date := range dates {
		year, _, _ := strings.Cut(strings.TrimSpace(date), "-")
		if n, err := strconv.Atoi(year); err == nil && len(year) == 4 && n > 0 {
			return &n
		}
	}
	return nil
}

// Accumulate album factors exactly so repeated equal inputs cannot drift
// below the inclusive threshold. Round once per resulting mean.
type albumMean struct {
	sum    big.Rat
	weight int
}

func (m *albumMean) add(value float64, weight int) {
	var term big.Rat
	term.SetFloat64(value)
	m.sum.Add(&m.sum, term.Mul(&term, big.NewRat(int64(weight), 1)))
	m.weight += weight
}

func (m *albumMean) factor(f MatchingFactor, weight int) {
	if f.State == MatchingFactorAvailable {
		m.add(f.Value, weight)
	}
}

func (m *albumMean) score() experimentScore {
	if m.weight == 0 {
		return experimentScore{}
	}
	var mean big.Rat
	value, _ := mean.Quo(&m.sum, big.NewRat(int64(m.weight), 1)).Float64()
	return experimentScore{Value: value, Weight: m.weight}
}

type albumFactors [5]albumMean

func (a *albumFactors) collect(entry albumFile, album experimentAlbum) error {
	tags := entry.File.Tags
	title, err := TextFactor(MatchingReleaseTitle, MatchingTextPair{Source: tags["ALBUM"], Candidate: []string{album.Title}})
	if err != nil {
		return err
	}
	artist, err := artistFactor(MatchingReleaseArtist, tags["ALBUMARTIST"], album.Credits)
	if err != nil {
		return err
	}
	_, tracks := PositionAndTotal(tags["TRACKNUMBER"], tags["TRACKTOTAL"])
	_, discs := PositionAndTotal(tags["DISCNUMBER"], tags["DISCTOTAL"])
	a[0].factor(title, 1)
	a[1].factor(artist, 1)
	a[2].factor(matchingPositionFactor("year", releaseYear(tags["DATE"]), album.Year, "year"), 1)
	a[3].factor(matchingPositionFactor(MatchingTrackTotal, tracks, entry.TrackTotal, "tracks"), 1)
	a[4].factor(matchingPositionFactor(MatchingDiscTotal, discs, album.DiscTotal, "discs"), 1)
	return nil
}

// Average each tag within a position before averaging across positions.
// Preserve input order for deterministic floating-point sums.
func scoreAlbum(files []albumFile, album experimentAlbum) (experimentScore, error) {
	var groups []albumFactors
	positions := make(map[int]int)
	for _, file := range files {
		index := len(groups)
		if file.Position != nil {
			if previous, ok := positions[*file.Position]; ok {
				index = previous
			} else {
				positions[*file.Position] = index
			}
		}
		if index == len(groups) {
			groups = append(groups, albumFactors{})
		}
		if err := groups[index].collect(file, album); err != nil {
			return experimentScore{}, err
		}
	}
	var result albumMean
	for i, weight := range [...]int{4, 4, 1, 1, 1} {
		var factor albumMean
		for _, group := range groups {
			if value := group[i].score(); value.Weight > 0 {
				factor.add(value.Value, 1)
			}
		}
		if value := factor.score(); value.Weight > 0 {
			result.add(value.Value, weight)
		}
	}
	for _, input := range []struct {
		value  *float64
		weight int
	}{{album.Mean, 8}, {album.Coverage, 4}} {
		if input.value == nil {
			continue
		}
		v := *input.value
		if math.IsNaN(v) || v < 0 || v > 1 {
			return experimentScore{}, fmt.Errorf("album input outside [0, 1]")
		}
		result.add(v, input.weight)
	}
	return result.score(), nil
}
