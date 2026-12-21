// Package compilation interprets tag evidence without deciding grouping or search policy.
package compilation

import (
	"path"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// FilenameSequence accepts only a complete 1..N sequence of leading numbers
// in audio basenames, never a disc number from a parent directory.
func FilenameSequence(paths []string) []string {
	if len(paths) < 2 {
		return nil
	}
	positions := make([]string, len(paths))
	seen := make([]bool, len(paths))
	for i, relative := range paths {
		name := path.Base(relative)
		stem := strings.TrimSuffix(name, path.Ext(name))
		end := strings.IndexAny(stem, " ._-")
		if end < 1 || end > 3 || strings.Trim(stem[end:], " ._-") == "" {
			return nil
		}
		n, err := strconv.Atoi(stem[:end])
		if err != nil || stem[0] == '+' || n < 1 || n > len(paths) || seen[n-1] {
			return nil
		}
		seen[n-1] = true
		positions[i] = strconv.Itoa(n)
	}
	return positions
}

func Normalize(value string) string {
	return cases.Fold().String(norm.NFC.String(strings.TrimSpace(value)))
}

// Credits returns the nonempty, normalized whole credits in sorted order.
func Credits(values []string) []string {
	credits := make([]string, 0, len(values))
	for _, value := range values {
		if credit := Normalize(value); credit != "" {
			credits = append(credits, credit)
		}
	}
	slices.Sort(credits)
	return slices.Compact(credits)
}

var creditJoiners = strings.NewReplacer(
	" feat. ", "\x00", " feat ", "\x00", " ft. ", "\x00", " ft ", "\x00", " featuring ", "\x00",
	" & ", "\x00", " and ", "\x00", " with ", "\x00", " x ", "\x00", " + ", "\x00", " / ", "\x00", ", ", "\x00",
)

type PerformerSet map[string]bool

// KeepShared removes performers not present in the other set.
func (set PerformerSet) KeepShared(other PerformerSet) {
	for name := range set {
		if !other[name] {
			delete(set, name)
		}
	}
}

// Performers splits normalized credits only for collaboration checks. The
// guessed components are not artist tags or identities.
func Performers(credits []string) PerformerSet {
	result := make(PerformerSet, len(credits))
	for _, credit := range credits {
		result[credit] = true
		for _, name := range strings.Split(creditJoiners.Replace(credit), "\x00") {
			if name = strings.TrimSpace(name); name != "" {
				result[name] = true
			}
		}
	}
	return result
}

// Position reads a track or disc number. A declared total is validated but
// does not define the extent of the group.
func Position(values []string) (position int, invalid, conflicting bool) {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		head, total, hasTotal := strings.Cut(value, "/")
		number, err := strconv.Atoi(strings.TrimSpace(head))
		if err != nil || number < 1 {
			invalid = true
			continue
		}
		if hasTotal {
			count, err := strconv.Atoi(strings.TrimSpace(total))
			invalid = invalid || err != nil || count < number
		}
		if position != 0 && position != number {
			return 0, invalid, true
		}
		position = number
	}
	return position, invalid, false
}

// Flags records positive, negative, and unrecognized compilation values
// separately so callers can distinguish conflicts from an absent flag.
type Flags struct {
	Marked   bool
	Unmarked bool
	Invalid  bool
}

func (flags *Flags) Add(values []string) {
	for _, value := range values {
		switch Normalize(value) {
		case "1", "true", "yes":
			flags.Marked = true
		case "0", "false", "no":
			flags.Unmarked = true
		case "":
		default:
			flags.Invalid = true
		}
	}
}
