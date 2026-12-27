package persistence

import (
	"errors"
	"math"
	"slices"
	"testing"
)

func TestCatalogPolicyChanges(t *testing.T) {
	mb := CatalogPolicy{Code: "musicbrainz", Priority: 1, Enabled: true}
	local := CatalogPolicy{Code: "local", Priority: math.MaxInt32}
	mbOn := CatalogPreference{Code: mb.Code, Enabled: true}
	localOff := CatalogPreference{Code: local.Code}
	localOn := CatalogPreference{Code: local.Code, Enabled: true}
	initial := []CatalogPolicy{mb, local}
	swapped := []CatalogPreference{localOff, mbOn}
	reversed := []CatalogPolicy{{Code: local.Code, Priority: 1}, {Code: mb.Code, Priority: math.MaxInt32, Enabled: true}}
	for _, tc := range []struct {
		name    string
		before  []CatalogPolicy
		desired []CatalogPreference
		want    []CatalogPolicy
	}{
		{"extremes", initial, swapped, []CatalogPolicy{reversed[1], reversed[0]}},
		{"reverse", reversed, []CatalogPreference{mbOn, localOff}, []CatalogPolicy{local, mb}},
		{"minimum tie", []CatalogPolicy{mb, reversed[0]}, swapped, []CatalogPolicy{{Code: mb.Code, Priority: 2, Enabled: true}}},
		{"maximum tie", []CatalogPolicy{reversed[1], local}, swapped, []CatalogPolicy{{Code: local.Code, Priority: math.MaxInt32 - 1}}},
		{"toggle", initial, []CatalogPreference{mbOn, localOn}, []CatalogPolicy{{Code: local.Code, Priority: local.Priority, Enabled: true}}},
	} {
		got, err := catalogPolicyChanges(tc.before, tc.desired)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: changes = %+v, %v, want %+v", tc.name, got, err, tc.want)
		}
	}
	for _, desired := range [][]CatalogPreference{
		{mbOn, localOff}, {localOn, mbOn}, {mbOn, mbOn}, {{Code: mb.Code}, localOn}, {mbOn},
	} {
		if _, err := catalogPolicyChanges(initial, desired); !errors.Is(err, ErrCatalogPolicyInvalid) {
			t.Errorf("accepted invalid change %+v: %v", desired, err)
		}
	}
}
