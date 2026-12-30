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

// Tags are the file's own values under canonical keys, before grouping or fallback.
type ExperimentFile struct {
	Tags     map[string][]string
	Filename string
	Duration *float64 // seconds
}

type ExperimentTrack struct {
	Title                                 string
	Credits                               []domain.ArtistCredit
	Duration, RecordingDuration, AcoustID *float64
	Number, Disc                          *int
}

// EffectiveDuration falls back to the recording only for an absent track
// length. Whether the chosen value is usable is up to the duration factor.
func (track ExperimentTrack) EffectiveDuration() *float64 {
	if track.Duration != nil {
		return track.Duration
	}
	return track.RecordingDuration
}

type ExperimentScore struct {
	Value  float64
	Weight int // zero means no comparable data
}

// ArtistCandidates returns the two strings actually compared against file tags.
func ArtistCandidates(credits []domain.ArtistCredit) (string, string) {
	var signature strings.Builder
	var names []string
	var join string
	for _, credit := range credits {
		display := credit.DisplayName()
		if !textnorm.HasNonWhitespaceRune(display) || IsVariousArtistsCredit(credit) {
			continue
		}
		name := display
		if textnorm.HasNonWhitespaceRune(credit.EmbeddedName) {
			name = credit.EmbeddedName
		}
		if credit.Artist != nil && textnorm.HasNonWhitespaceRune(credit.Artist.Name()) {
			name = credit.Artist.Name()
		}
		signature.WriteString(join)
		signature.WriteString(display)
		join = credit.JoinPhrase
		names = append(names, name)
	}
	return signature.String(), strings.Join(names, "; ")
}

func artistFactor(component MatchingComponent, source []string, credits []domain.ArtistCredit) (MatchingFactor, error) {
	original, canonical := ArtistCandidates(credits)
	best := MatchingFactor{Component: component, State: MatchingFactorMissing}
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

// ScoreTrack optionally collects the exact factors used for review.
func ScoreTrack(file ExperimentFile, track ExperimentTrack, factors *[]MatchingFactor) (ExperimentScore, error) {
	tags := file.Tags
	titles := tags["TITLE"]
	if !slices.ContainsFunc(titles, textnorm.HasNonWhitespaceRune) && file.Filename != "" {
		base := filepath.Base(file.Filename)
		titles = []string{strings.TrimSuffix(base, filepath.Ext(base))}
	}
	title, err := TextFactor(MatchingRecordingTitle, MatchingTextPair{Source: titles, Candidate: []string{track.Title}})
	if err != nil {
		return ExperimentScore{}, err
	}
	artist, err := artistFactor(MatchingRecordingArtist, textnorm.ArtistValues(tags["ARTIST"], tags["ALBUMARTIST"]), track.Credits)
	if err != nil {
		return ExperimentScore{}, err
	}
	acoustic, err := matchingProviderFactor(MatchingAcoustID, track.AcoustID, 1, "AcoustID")
	if err != nil {
		return ExperimentScore{}, err
	}
	number, _ := PositionAndTotal(tags["TRACKNUMBER"], nil)
	disc, _ := PositionAndTotal(tags["DISCNUMBER"], nil)
	var mean albumMean
	add := func(f MatchingFactor, weight int) {
		mean.factor(f, weight)
		if factors != nil {
			f.Weight = weight
			f.Contribution = f.Value * float64(weight)
			*factors = append(*factors, f)
		}
	}
	add(title, 4)
	add(artist, 4)
	add(acoustic, 4)
	add(matchingDurationFactor(MatchingRecordingDuration, file.Duration, track.EffectiveDuration()), 2)
	add(matchingPositionFactor(MatchingTrackNumber, number, track.Number, "track"), 2)
	add(matchingPositionFactor(MatchingDiscNumber, disc, track.Disc, "disc"), 1)
	score := mean.score()
	score.Value = max(0, score.Value)
	return score, nil
}

type albumFile struct {
	File       ExperimentFile
	Position   *int // release-wide position; nil for unmatched files
	TrackTotal *int // candidate medium size, only when the medium is known
}

type ExperimentAlbum struct {
	Disambiguation  string
	Title           string
	Credits         []domain.ArtistCredit
	Year, DiscTotal *int
	Mean, Coverage  *float64 // supplied by the caller, no layout selection here
}

func ReleaseYear(dates []string) *int {
	for _, date := range dates {
		year, _, _ := strings.Cut(strings.TrimSpace(date), "-")
		if n, err := strconv.Atoi(year); err == nil && len(year) == 4 && n > 0 {
			return &n
		}
	}
	return nil
}

// Accumulate track and album factors exactly so repeated equal inputs cannot drift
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

func (m *albumMean) score() ExperimentScore {
	if m.weight == 0 {
		return ExperimentScore{}
	}
	var mean big.Rat
	value, _ := mean.Quo(&m.sum, big.NewRat(int64(m.weight), 1)).Float64()
	return ExperimentScore{Value: value, Weight: m.weight}
}

type albumFactors [5]albumMean

func (a *albumFactors) collect(entry albumFile, album ExperimentAlbum) error {
	tags := entry.File.Tags
	title, err := TextFactor(MatchingReleaseTitle, MatchingTextPair{Source: tags["ALBUM"], Candidate: []string{domain.ReleaseTitle(album.Title, album.Disambiguation)}})
	if err != nil {
		return err
	}
	artist, err := artistFactor(MatchingReleaseArtist, textnorm.ArtistValues(tags["ALBUMARTIST"], tags["ARTIST"]), album.Credits)
	if err != nil {
		return err
	}
	_, tracks := PositionAndTotal(tags["TRACKNUMBER"], tags["TRACKTOTAL"])
	_, discs := PositionAndTotal(tags["DISCNUMBER"], tags["DISCTOTAL"])
	a[0].factor(title, 1)
	a[1].factor(artist, 1)
	a[2].factor(matchingPositionFactor("year", ReleaseYear(tags["DATE"]), album.Year, "year"), 1)
	a[3].factor(matchingPositionFactor(MatchingTrackTotal, tracks, entry.TrackTotal, "tracks"), 1)
	a[4].factor(matchingPositionFactor(MatchingDiscTotal, discs, album.DiscTotal, "discs"), 1)
	return nil
}

// Average each tag within a position before averaging across positions.
// Preserve input order for deterministic floating-point sums.
func scoreAlbum(files []albumFile, album ExperimentAlbum) (ExperimentScore, error) {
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
			return ExperimentScore{}, err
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
			return ExperimentScore{}, fmt.Errorf("album input outside [0, 1]")
		}
		result.add(v, input.weight)
	}
	return result.score(), nil
}
