package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"reflect"
	"strings"

	mb "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
)

type assignment struct {
	Edition, Recording string
	Medium, Ordinal    int
}

type sourceVersion struct {
	SHA256, Version, AcceptedProbe string
}

type publication struct {
	Position                       assignment
	SourceSHA256, AcceptedProbe    string
	CatalogPolicy, MetadataEdition string
	Generation, OutputSHA256       string
}

type observation struct {
	Selected       *assignment
	Stage          int
	Pass           int
	Reason         string
	Apply, Publish string
	Current        *publication
}

type cost struct {
	Requests, Milliseconds, Errors int64
}

type control struct {
	Origin, Group, Revision, Parameters string
	Mixed, Complete                     bool
	Versions                            map[string]sourceVersion
	Input                               experimentInput
	PositionCounts                      map[string]int
	A                                   map[string]observation
	Execution                           *cost
}

type identification struct {
	FileID     string
	Source     sourceVersion
	State      domain.IdentificationState
	Candidates []domain.IdentificationCandidate
}

type comparison struct {
	Control            control
	Seal, PreparedSeal string
	Identification     []identification
	Additional         []experimentRelease
	AdditionalCounts   map[string]int
	Complete           bool
	Lookup, Expansion  *cost
}

func runFreeze(input io.Reader, output io.Writer) int {
	var row comparison
	if !decodeInput(input, &row) || row.PreparedSeal != "" {
		return 1
	}
	if _, reason := row.prepare(); reason != "" || json.NewEncoder(output).Encode(row.preparedSeal()) != nil {
		return 1
	}
	return 0
}

// Seal the detached facts at capture, before acquiring experimental evidence.
// This checks continuity of the input, not the authenticity of the producer.
func runSeal(input io.Reader, output io.Writer) int {
	var c control
	if !decodeInput(input, &c) || !c.valid() || json.NewEncoder(output).Encode(digest(c)) != nil {
		return 1
	}
	return 0
}

func decodeInput(input io.Reader, target any) bool {
	d := json.NewDecoder(input)
	d.DisallowUnknownFields()
	return d.Decode(target) == nil && d.Decode(new(any)) == io.EOF
}

func (row comparison) preparedSeal() string {
	row.PreparedSeal = ""
	return digest(row)
}

func digest(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func digestValid(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil && value == strings.ToLower(value)
}

func (c *cost) valid() bool {
	return c != nil && c.Requests >= 0 && c.Milliseconds >= 0 && c.Errors >= 0
}

// Counts come from the capture manifest, before projecting cards for scoring.
func validCards(releases []matching.TrialRelease, counts map[string]int) bool {
	cards := map[string]matching.TrialRelease{}
	for _, card := range releases {
		if counts[card.ID] != len(card.Positions) || !mb.ValidMBID(card.ID) || strings.ToLower(card.ID) != card.ID {
			return false
		}
		if prev, seen := cards[card.ID]; seen && !reflect.DeepEqual(prev, card) {
			return false
		}
		cards[card.ID] = card
		for _, p := range card.Positions {
			if !mb.ValidMBID(p.RecordingMBID) || strings.ToLower(p.RecordingMBID) != p.RecordingMBID || len(p.AcousticByFile) != 0 {
				return false
			}
		}
	}
	return counts != nil && len(counts) == len(cards)
}

func (c control) valid() bool {
	in := c.Input
	if (c.Origin != "synthetic" && c.Origin != "control") || !c.Complete || strings.TrimSpace(c.Group) == "" || strings.TrimSpace(c.Parameters) == "" ||
		(c.Revision != "2ebb4929" && c.Revision != "2ebb49299580cc171ca948589042d1bc3cff2ca7") ||
		!c.Execution.valid() || in.Threshold == nil || *in.Threshold < 0 || *in.Threshold > 1 ||
		in.Identification != nil || in.Additional != nil || len(c.A) != len(in.Sources) || len(c.Versions) != len(in.Sources) {
		return false
	}
	trial, ok := in.catalog()
	if !ok {
		return false
	}
	if !validCards(trial.Text, c.PositionCounts) {
		return false
	}
	stages := in.Fallback
	if in.Artist != nil {
		stages = [][]experimentRelease{in.Artist}
	}
	if len(stages) == 0 {
		return false
	}
	type choice struct {
		edition string
		stage   int
	}
	editions := map[int]choice{}
	positions := map[int]map[assignment]bool{}
	assigned := map[int]int{}
	type slot struct {
		pass     int
		position assignment
		folder   string
	}
	occupied := map[slot]string{}
	lastPass := 0
	for _, src := range in.Sources {
		v := c.Versions[src.ID]
		a := c.A[src.ID]
		lastPass = max(lastPass, a.Pass)
		if !digestValid(v.SHA256) || v.Version == "" || v.AcceptedProbe == "" || !a.valid(v, stages) {
			return false
		}
		if a.Selected != nil {
			selected := choice{a.Selected.Edition, a.Stage}
			if prev, ok := editions[a.Pass]; ok && prev != selected {
				return false
			}
			editions[a.Pass] = selected
			if positions[a.Pass] == nil {
				positions[a.Pass] = map[assignment]bool{}
			}
			positions[a.Pass][*a.Selected] = true
			assigned[a.Pass]++
			// A permits copies in disjoint folders to share a position.
			for _, folder := range src.Folders {
				key := slot{a.Pass, *a.Selected, folder}
				if id := occupied[key]; id != "" && id != src.ID {
					return false
				}
				occupied[key] = src.ID
			}
		}
	}
	// A may leave a remainder only after covering a multi-position
	// edition exactly once, including across disjoint folders.
	remaining := len(c.A)
	for pass := range len(editions) {
		remaining -= assigned[pass]
		n := c.PositionCounts[editions[pass].edition]
		if remaining > 0 && (n < 2 || assigned[pass] != n || len(positions[pass]) != n) {
			return false
		}
	}
	for _, a := range c.A {
		// The whole remainder advances together until the final pass.
		if a.Selected == nil && a.Pass != lastPass {
			return false
		}
		if a.Reason == "no_candidates" && len(trial.Text) > 0 && a.Pass == 0 {
			return false
		}
		if a.Pass < 0 || a.Pass > len(editions) || (a.Pass > 0 && editions[a.Pass-1].edition == "") {
			return false
		}
	}
	return true
}

func (a observation) valid(v sourceVersion, stages [][]experimentRelease) bool {
	if a.Apply != "none" && a.Apply != "failed" && a.Apply != "done" ||
		a.Publish != "none" && a.Publish != "failed" && a.Publish != "done" ||
		a.Publish != "none" && a.Apply != "done" {
		return false
	}
	if p := a.Current; p != nil {
		if !digestValid(p.SourceSHA256) || !digestValid(p.OutputSHA256) || p.Generation == "" ||
			p.AcceptedProbe == "" || p.CatalogPolicy == "" || p.MetadataEdition == "" ||
			!mb.ValidMBID(p.Position.Edition) || !mb.ValidMBID(p.Position.Recording) || p.Position.Medium <= 0 || p.Position.Ordinal <= 0 {
			return false
		}
	}
	if a.Selected == nil {
		return a.Stage == 0 && a.Apply == "none" && (a.Reason == "no_candidates" || a.Reason == "review" || a.Reason == "rejected")
	}
	if a.Reason != "" {
		return false
	}
	if a.Publish == "done" && (a.Current == nil || a.Current.Position != *a.Selected ||
		a.Current.SourceSHA256 != v.SHA256 || a.Current.AcceptedProbe != v.AcceptedProbe) {
		return false
	}
	if a.Stage < 1 || a.Stage > len(stages) {
		return false
	}
	for _, card := range stages[a.Stage-1] {
		if card.ID != a.Selected.Edition {
			continue
		}
		for _, pos := range card.Positions {
			if pos.Medium == a.Selected.Medium && pos.Ordinal == a.Selected.Ordinal && pos.RecordingMBID == a.Selected.Recording {
				return true
			}
		}
	}
	return false
}
