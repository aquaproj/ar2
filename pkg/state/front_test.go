package state_test

import (
	"testing"

	"github.com/aquaproj/ar2/pkg/state"
)

// A new package joins the order at the lap it is on, not at the count of a package the
// configuration has left out of it.
func TestState_Front(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		rounds []int
		want   int
	}{
		{name: "empty", want: 0},
		{name: "one lap", rounds: []int{3, 3}, want: 3},
		{name: "two laps", rounds: []int{4, 3, 4}, want: 3},
		{name: "ignored before its first turn", rounds: []int{475, 474, 0}, want: 474},
		{name: "ignored later", rounds: []int{475, 475, 468}, want: 475},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := state.New()
			for i, r := range tt.rounds {
				s.Packages[string(rune('a'+i))] = &state.Package{Round: r}
			}
			if got := s.Front(); got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}
