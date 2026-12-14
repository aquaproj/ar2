package run

import (
	"testing"
	"time"

	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/google/go-cmp/cmp"
)

// walked is a package whose history was walked, at the given number of turns.
func walked(name string, round int) *state.Package {
	return &state.Package{RepoOwner: "o", RepoName: name, Stars: 1, Round: round, LastDeepCheck: time.Unix(1, 0)}
}

func candidateNames(cs []*Candidate) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}

func turnsOf(s *state.State) map[string]int {
	out := make(map[string]int, len(s.Packages))
	for name, pkg := range s.Packages {
		out[name] = pkg.Round
	}
	return out
}

// A package the order leaves out stops counting turns. Counted in the lap, one ignored or
// served as a template long ago kept every package out of the front, and a package the
// registry had just gained waited its lap like the rest.
func TestCandidates_freshLeavesOutWhatTheOrderDoes(t *testing.T) {
	t.Parallel()
	s := state.New()
	s.Packages["a/ignored"] = walked("ignored", 2)
	s.Packages["b/template"] = &state.Package{Template: true, Round: 3, LastDeepCheck: time.Unix(1, 0)}
	s.Packages["c/popular"] = walked("popular", 9)
	s.Packages["d/done"] = walked("done", 10)
	// Never walked, the fewest stars, and waiting for this lap's turn like c/popular.
	s.Packages["e/new"] = &state.Package{RepoOwner: "e", RepoName: "new", Round: 9}
	cfg := &g2.RegistryConfig{IgnoredPackages: []*g2.IgnoredPackage{{Name: "a/ignored"}}}
	got := candidateNames((&Controller{}).candidates(discardLogger(), &Input{State: s}, cfg))
	want := []string{"e/new", "c/popular", "d/done"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("order is wrong (-want +got):\n%s", diff)
	}
}

// A package back from the ignored list holds the lap down until it rejoins at the back,
// and the order is formed again from there, fresh packages first.
func TestCandidates_freshAfterRejoin(t *testing.T) {
	t.Parallel()
	s := state.New()
	s.Packages["a/back"] = walked("back", 2)
	s.Packages["c/popular"] = walked("popular", 9)
	s.Packages["d/done"] = walked("done", 10)
	s.Packages["e/new"] = &state.Package{RepoOwner: "e", RepoName: "new", Round: 9}
	got := candidateNames((&Controller{}).candidates(discardLogger(), &Input{State: s}, nil))
	want := []string{"e/new", "c/popular", "a/back", "d/done"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("order is wrong (-want +got):\n%s", diff)
	}
	if s.Packages["a/back"].Round != 10 {
		t.Errorf("it rejoined at %d, want 10", s.Packages["a/back"].Round)
	}
}

// A run naming packages keeps the templates among its candidates, and one whose history
// was walked still rejoins at the back rather than being left where it stopped.
func TestCandidates_namedTemplateRejoins(t *testing.T) {
	t.Parallel()
	s := state.New()
	s.Packages["a/template"] = &state.Package{Template: true, Round: 3, LastDeepCheck: time.Unix(1, 0)}
	s.Packages["c/popular"] = walked("popular", 9)
	s.Packages["d/done"] = walked("done", 10)
	s.Packages["e/new"] = &state.Package{RepoOwner: "e", RepoName: "new", Round: 9}
	(&Controller{}).candidates(discardLogger(), &Input{State: s, Packages: []string{"a/template"}}, nil)
	if s.Packages["a/template"].Round != 10 {
		t.Errorf("the template is at %d, want 10", s.Packages["a/template"].Round)
	}
}

// A run naming a package that has had this lap's turn doesn't count another. Counting it
// put it two laps ahead of the packages still waiting, and the next run of the order moved
// all of them to the back, as if they had been out of the order.
func TestTakeTurn_namedAfterItsTurn(t *testing.T) {
	t.Parallel()
	s := state.New()
	s.Packages["a/done"] = walked("done", 5)
	s.Packages["b/done"] = walked("done2", 5)
	s.Packages["c/waiting"] = walked("waiting", 4)
	s.Packages["d/waiting"] = walked("waiting2", 4)
	work, counted := takeTurn(discardLogger(), s, &Candidate{Name: "a/done", Package: s.Packages["a/done"]}, true)
	if !work || counted {
		t.Errorf("got work %v counted %v, want work and not counted", work, counted)
	}
	if s.Packages["a/done"].Round != 5 {
		t.Errorf("a/done is at %d, want 5", s.Packages["a/done"].Round)
	}
	got := candidateNames((&Controller{}).candidates(discardLogger(), &Input{State: s}, nil))
	want := []string{"c/waiting", "d/waiting", "a/done", "b/done"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("order is wrong (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]int{"a/done": 5, "b/done": 5, "c/waiting": 4, "d/waiting": 4}, turnsOf(s)); diff != "" {
		t.Errorf("turns are wrong (-want +got):\n%s", diff)
	}
}

// A package still waiting for this lap's turn has it when it is named, as the order would
// have given it, and the lap moves on once the last of them has had it: a package named
// after that is judged against the new lap.
func TestTakeTurn_namedWhileWaiting(t *testing.T) {
	t.Parallel()
	s := state.New()
	s.Packages["a/done"] = walked("done", 5)
	s.Packages["c/waiting"] = walked("waiting", 4)
	for _, name := range []string{"c/waiting", "a/done"} {
		work, counted := takeTurn(discardLogger(), s, &Candidate{Name: name, Package: s.Packages[name]}, true)
		if !work || !counted {
			t.Errorf("%s: got work %v counted %v, want both", name, work, counted)
		}
	}
	if diff := cmp.Diff(map[string]int{"a/done": 6, "c/waiting": 5}, turnsOf(s)); diff != "" {
		t.Errorf("turns are wrong (-want +got):\n%s", diff)
	}
}

// The order counts every turn, as it did.
func TestTakeTurn_order(t *testing.T) {
	t.Parallel()
	s := state.New()
	s.Packages["a/done"] = walked("done", 5)
	s.Packages["c/waiting"] = walked("waiting", 4)
	work, counted := takeTurn(discardLogger(), s, &Candidate{Name: "a/done", Package: s.Packages["a/done"]}, false)
	if !work || !counted || s.Packages["a/done"].Round != 6 {
		t.Errorf("got work %v counted %v turns %d, want both and 6", work, counted, s.Packages["a/done"].Round)
	}
}

// A package waiting after a download took too long is passed over when named, as it was. A
// counted turn takes one off the wait; one that isn't counted leaves the wait as it was.
func TestTakeTurn_namedSlowWaiting(t *testing.T) {
	t.Parallel()
	s := state.New()
	s.Packages["a/done"] = &state.Package{RepoOwner: "o", RepoName: "done", Round: 5, WaitUntil: 7, LastDeepCheck: time.Unix(1, 0)}
	s.Packages["c/waiting"] = &state.Package{RepoOwner: "o", RepoName: "waiting", Round: 4, WaitUntil: 6, LastDeepCheck: time.Unix(1, 0)}
	for _, tt := range []struct {
		name string
		want int
	}{{"a/done", 5}, {"c/waiting", 5}} {
		name, want := tt.name, tt.want
		work, counted := takeTurn(discardLogger(), s, &Candidate{Name: name, Package: s.Packages[name]}, true)
		if work {
			t.Errorf("%s was worked on while it waits", name)
		}
		if counted != (name == "c/waiting") {
			t.Errorf("%s: counted %v", name, counted)
		}
		if s.Packages[name].Round != want {
			t.Errorf("%s is at %d, want %d", name, s.Packages[name].Round, want)
		}
	}
}

// A turn the run couldn't start is given back only if it was counted.
func TestGiveBack(t *testing.T) {
	t.Parallel()
	c := &Candidate{Name: "a/a", Package: &state.Package{Round: 6}}
	giveBack(c, true)
	if c.Package.Round != 5 {
		t.Errorf("a counted turn: got %d, want 5", c.Package.Round)
	}
	giveBack(c, false)
	if c.Package.Round != 5 {
		t.Errorf("a turn not counted: got %d, want 5", c.Package.Round)
	}
}
