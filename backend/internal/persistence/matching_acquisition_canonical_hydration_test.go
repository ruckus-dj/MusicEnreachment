package persistence

import (
	"fmt"
	"testing"
)

func TestCanonicalHydrationRanking(t *testing.T) {
	members := make(map[string]struct{})
	ranked := make([]string, 10)
	for i := 0; i < 11; i++ {
		id := fmt.Sprint(i)
		members[id] = struct{}{}
		if i < 10 {
			ranked[i] = id
		}
	}
	for _, tc := range []struct {
		name string
		ids  []string
		want bool
	}{
		{"ten of eleven", ranked, true},
		{"short", ranked[:9], false},
		{"duplicate", append(append([]string{}, ranked[:9]...), ranked[0]), false},
		{"outside", append(append([]string{}, ranked[:9]...), "outside"), false},
		{"empty", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validCanonicalHydrationRanking(tc.ids, members); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
